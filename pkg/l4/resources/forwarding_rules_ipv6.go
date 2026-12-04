/*
Copyright 2022 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package resources

import (
	"fmt"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/ingress-gce/pkg/composite"
	"k8s.io/ingress-gce/pkg/events"
	"k8s.io/ingress-gce/pkg/flags"
	"k8s.io/ingress-gce/pkg/l4/address"
	"k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/l4/forwardingrules"
	"k8s.io/ingress-gce/pkg/utils"

	"k8s.io/cloud-provider-gcp/providers/gce"
	l4utils "k8s.io/ingress-gce/pkg/l4/utils"
)

const (
	IPVersionIPv6 = "IPV6"
	prefix96range = "/96"
)

// ensureIPv6ForwardingRule creates the IPv6 forwarding rule of the ILB Service, if it does
// not exist, and re-creates it if it changed. holder holds ipv6AddressToUse before the rule
// is created or re-created.
func (l4 *L4) ensureIPv6ForwardingRule(bsLink string, options gce.ILBOptions, existingIPv6FwdRule *composite.ForwardingRule, subnetworkURL, ipv6AddressToUse string, holder *address.Holder) (*composite.ForwardingRule, l4utils.ResourceSyncStatus, error) {
	start := time.Now()

	build := func(ip string) (*composite.ForwardingRule, error) {
		fr, err := l4.buildExpectedIPv6ForwardingRule(bsLink, options, subnetworkURL, ip)
		if err != nil {
			return nil, fmt.Errorf("l4.buildExpectedIPv6ForwardingRule(%s, %v, %s, %s) returned error %w, want nil", bsLink, options, subnetworkURL, ip, err)
		}
		return fr, nil
	}
	frLogger := l4.svcLogger.WithValues("forwardingRuleName", l4.getIPv6FRName())
	frLogger.V(2).Info("Ensuring internal ipv6 forwarding rule for L4 ILB Service", "backendServiceLink", bsLink)
	defer func() {
		frLogger.V(2).Info("Finished ensuring internal ipv6 forwarding rule for L4 ILB Service", "timeTaken", time.Since(start))
	}()

	if existingIPv6FwdRule != nil {
		expectedBeforeHold, err := build(ipv6AddressToUse)
		if err != nil {
			return nil, l4utils.ResourceResync, err
		}
		equal, err := forwardingrules.EqualIPv6(existingIPv6FwdRule, expectedBeforeHold)
		if err != nil {
			return existingIPv6FwdRule, l4utils.ResourceResync, err
		}
		if equal {
			frLogger.V(2).Info("ensureIPv6ForwardingRule: Skipping update of unchanged ipv6 forwarding rule")
			return existingIPv6FwdRule, l4utils.ResourceResync, nil
		}
	}

	// The forwarding rule is created, or deleted and re-created: hold its IP first, and
	// build the rule with the held IP (the reservation picks it when ipv6AddressToUse is empty).
	held, err := holder.Hold()
	if err != nil {
		return nil, l4utils.ResourceResync, err
	}
	expectedIPv6FwdRule, err := build(held.IP)
	if err != nil {
		return nil, l4utils.ResourceResync, err
	}
	if existingIPv6FwdRule != nil {
		if err := l4.deleteChangedIPv6ForwardingRule(existingIPv6FwdRule, expectedIPv6FwdRule); err != nil {
			return nil, l4utils.ResourceUpdate, err
		}
	}

	frLogger.V(2).Info("ensureIPv6ForwardingRule: Creating/Recreating forwarding rule")
	err = l4.forwardingRules.Create(expectedIPv6FwdRule)
	if err != nil {
		return nil, l4utils.ResourceUpdate, err
	}

	createdFr, err := l4.forwardingRules.Get(expectedIPv6FwdRule.Name)
	return createdFr, l4utils.ResourceUpdate, err
}

func (l4 *L4) buildExpectedIPv6ForwardingRule(bsLink string, options gce.ILBOptions, subnetworkURL, ipv6AddressToUse string) (*composite.ForwardingRule, error) {
	frName := l4.getIPv6FRName()

	frDesc, err := utils.MakeL4IPv6ForwardingRuleDescription(l4.Service)
	if err != nil {
		return nil, fmt.Errorf("failed to compute description for forwarding rule %s, err: %w", frName, err)
	}

	svcPorts := l4.Service.Spec.Ports
	ports := utils.GetPorts(svcPorts)
	protocol := string(utils.GetProtocol(svcPorts))
	allPorts := false
	if l4.enableMixedProtocol {
		protocol = forwardingrules.GetProtocol(svcPorts)
		if protocol == forwardingrules.ProtocolL3 {
			allPorts = true
			ports = nil
		}
	}
	if len(ports) > maxForwardedPorts {
		ports = nil
		allPorts = true
	}

	fr := &composite.ForwardingRule{
		Name:                frName,
		Description:         frDesc,
		IPAddress:           ipv6AddressToUse,
		IPProtocol:          protocol,
		AllPorts:            allPorts,
		Ports:               ports,
		LoadBalancingScheme: string(cloud.SchemeInternal),
		BackendService:      bsLink,
		IpVersion:           IPVersionIPv6,
		Network:             l4.network.NetworkURL,
		Subnetwork:          subnetworkURL,
		AllowGlobalAccess:   options.AllowGlobalAccess,
		NetworkTier:         cloud.NetworkTierPremium.ToGCEValue(),
	}

	return fr, nil
}

func (l4 *L4) deleteChangedIPv6ForwardingRule(existingFwdRule *composite.ForwardingRule, expectedFwdRule *composite.ForwardingRule) error {
	frDiff := cmp.Diff(existingFwdRule, expectedFwdRule, cmpopts.IgnoreFields(composite.ForwardingRule{}, "IPAddress"))
	l4.svcLogger.V(2).Info("IPv6 forwarding rule changed. Deleting existing ipv6 forwarding rule.",
		"existingForwardingRule", fmt.Sprintf("%+v", existingFwdRule), "newForwardingRule", fmt.Sprintf("%+v", expectedFwdRule), "diff", frDiff)

	err := l4.forwardingRules.Delete(existingFwdRule.Name)
	if err != nil {
		return err
	}
	l4.recorder.Eventf(l4.Service, corev1.EventTypeNormal, events.SyncIngress, "ForwardingRule %q deleted", existingFwdRule.Name)
	return nil
}

// ensureIPv6ForwardingRule creates the IPv6 forwarding rule of the NetLB Service if it
// doesn't exist, re-creates it if it changed, and deletes the rule with the alternate
// single/mixed protocol name. The address is only reserved before a rule is created or
// re-created, or before the alternate rule is deleted when its IP may be reused, and it
// is released when the function returns.
func (l4netlb *L4NetLB) ensureIPv6ForwardingRule(bsLink string) (*composite.ForwardingRule, l4utils.ResourceSyncStatus, error) {
	start := time.Now()

	// Single and mixed protocol use different names for ipv6 forwarding rules. We need to handle the transition between the two.
	// The expected name is the one that should be used for the current state of the service, and the toDelete name is the one that should be deleted if it exists.
	expectedIPv6FrName := l4netlb.ipv6FRName()
	toDeleteIPv6FrName := l4netlb.l3FRName()

	if l4netlb.mixedProtocolUsingL3() {
		protocol := forwardingrules.GetProtocol(l4netlb.Service.Spec.Ports)
		if protocol == forwardingrules.ProtocolL3 {
			expectedIPv6FrName = l4netlb.l3FRName()
			toDeleteIPv6FrName = l4netlb.ipv6FRName()
		}
	}

	frLogger := l4netlb.svcLogger.WithValues("forwardingRuleName", expectedIPv6FrName)
	frLogger.V(2).Info("Ensuring external ipv6 forwarding rule for L4 NetLB Service", "backendServiceLink", bsLink)
	defer func() {
		frLogger.V(2).Info("Finished ensuring external ipv6 forwarding rule for L4 NetLB Service", "timeTaken", time.Since(start))
	}()

	existingIPv6FwdRule, err := l4netlb.forwardingRules.Get(expectedIPv6FrName)
	if err != nil {
		frLogger.Error(err, "l4netlb.forwardingRules.Get returned error")
		return nil, l4utils.ResourceResync, err
	}

	toDeleteIPv6FwdRule, err := l4netlb.forwardingRules.Get(toDeleteIPv6FrName)
	if err != nil {
		frLogger.Error(err, "l4netlb.forwardingRules.Get returned error for alt FR")
		return nil, l4utils.ResourceResync, err
	}

	fwdRuleToDetermineIP := existingIPv6FwdRule
	if fwdRuleToDetermineIP == nil {
		fwdRuleToDetermineIP = toDeleteIPv6FwdRule
	}

	subnetworkURL, err := l4netlb.ipv6SubnetURL()
	if err != nil {
		return nil, l4utils.ResourceResync, fmt.Errorf("error getting ipv6 forwarding rule subnet: %w", err)
	}

	ipCollection, err := l4netlb.ipv6IPCollection()
	if err != nil {
		return nil, l4utils.ResourceResync, fmt.Errorf("error getting ipv6 forwarding rule ip collection: %w", err)
	}
	if ipCollection != "" {
		// BYOIPv6 forwarding rules take the IP from the IP collection and must not specify a subnet.
		// A networking.gke.io/load-balancer-subnet annotation is only rejected together with
		// ip-collection-v6 (see EnsureFrontend); with a static BYOIP address it is accepted and
		// ignored, so Services created with the pre-fix workaround keep working after upgrade.
		if subnetworkURL != "" {
			frLogger.V(2).Info("Ignoring subnet for BYOIPv6 forwarding rule", "ignoredSubnetworkURL", subnetworkURL, "ipCollection", ipCollection)
		}
		subnetworkURL = ""
	}
	frLogger.V(2).Info("subnetworkURL for service", "subnetworkURL", subnetworkURL)

	// Determine IP which will be used for this LB. If no forwarding rule has been established
	// or specified in the Service spec, then requestedIP = "".
	ipv6AddrToUse, ipv6AddressName, err := address.IPv6ToUse(l4netlb.cloud, l4netlb.Service, fwdRuleToDetermineIP, subnetworkURL, frLogger)
	if err != nil {
		frLogger.Error(err, "address.IPv6ToUse for service returned error")
		return nil, l4utils.ResourceResync, err
	}

	// If the IP collection changed, we cannot reuse the old forwarding rule's IP.
	// A static address from the Service annotation (ipv6AddressName != "") is always kept.
	if ipv6AddressName == "" && fwdRuleToDetermineIP != nil && !forwardingrules.EqualIPCollections(fwdRuleToDetermineIP.IpCollection, ipCollection) {
		frLogger.V(2).Info("ipv6AddressToUse: reset IPv6 Address due to changed IP collection", "existingIPCollection", fwdRuleToDetermineIP.IpCollection, "expectedIPCollection", ipCollection)
		ipv6AddrToUse = ""
	}

	frLogger.V(2).Info("ipv6AddressToUse for service", "ipv6AddressToUse", ipv6AddrToUse)

	netTier, isFromAnnotation := annotations.NetworkTier(l4netlb.Service)
	frLogger.V(2).Info("network tier for service", "networkTier", netTier, "isFromAnnotation", isFromAnnotation)

	// IPv6 address is not supported for External Regional Network Load Balancing with Standard network tier.
	if netTier == cloud.NetworkTierStandard {
		resourceErr := "IPv6 External Load Balancer"
		return nil, l4utils.ResourceResync, l4utils.NewUnsupportedNetworkTierErr(resourceErr, string(cloud.NetworkTierStandard))
	}

	// Addresses can't be reserved in legacy networks; there Hold returns the IP unchanged.
	// The network tier is Premium here: Standard returned above.
	canReserve := !l4netlb.cloud.IsLegacyNetwork()
	holder := address.NewHolder(func() (address.HoldResult, error) {
		if !canReserve {
			return address.HoldResult{IP: ipv6AddrToUse}, nil
		}
		nm := types.NamespacedName{Namespace: l4netlb.Service.Namespace, Name: l4netlb.Service.Name}.String()
		addrMgr := address.NewManager(l4netlb.cloud, nm, l4netlb.cloud.Region(), subnetworkURL, expectedIPv6FrName, ipv6AddressName, ipv6AddrToUse, cloud.SchemeExternal, netTier, address.IPv6Version, frLogger)
		addrMgr.SetIPCollection(ipCollection)

		// If network tier annotation in Service Spec is present
		// check if it matches network tiers from forwarding rule and external ip Address.
		// If they do not match, tear down the existing resources with the wrong tier.
		if isFromAnnotation {
			if err := l4netlb.tearDownResourcesWithWrongNetworkTier(fwdRuleToDetermineIP, netTier, addrMgr, frLogger); err != nil {
				return address.HoldResult{}, err
			}
		}

		heldIP, _, err := addrMgr.HoldAddress()
		if err != nil {
			return address.HoldResult{}, err
		}
		frLogger.V(2).Info("ensureIPv6ForwardingRule: reserved IP for the forwarding rule", "ip", heldIP)
		return address.HoldResult{IP: heldIP, Release: addrMgr.ReleaseAddress}, nil
	})
	defer func() {
		// Release the address if it was reserved: the forwarding rule keeps the IP once
		// created, and if it wasn't created the address must not leak.
		if err := holder.Release(); err != nil {
			frLogger.Error(err, "ensureIPv6ForwardingRule: failed to release address reservation, possibly causing an orphan")
		}
	}()

	if canReserve {
		// We delete the alt Forwarding Rule as it is not needed when switching from single to mixed and vice versa
		if toDeleteIPv6FwdRule != nil {
			// Without a rule under the expected name, a rule is created below, possibly with
			// the alternate rule's IP: hold it before the alternate rule is deleted.
			if existingIPv6FwdRule == nil {
				if _, err := holder.Hold(); err != nil {
					return nil, l4utils.ResourceResync, err
				}
			}
			err = l4netlb.forwardingRules.Delete(toDeleteIPv6FwdRule.Name)
			if err != nil {
				frLogger.Error(err, "l4netlb.forwardingRules.Delete returned error for alt FR")
				return nil, l4utils.ResourceUpdate, err
			}
			l4netlb.recorder.Eventf(l4netlb.Service, corev1.EventTypeNormal, events.SyncIngress, "External ForwardingRule %q deleted", toDeleteIPv6FwdRule.Name)
			toDeleteIPv6FwdRule = nil
		}
	} else if existingIPv6FwdRule != nil && existingIPv6FwdRule.NetworkTier != netTier.ToGCEValue() {
		frLogger.V(2).Info("deleting forwarding rule for service due to network tier mismatch", "existingTier", existingIPv6FwdRule.NetworkTier, "expectedTier", netTier)
		err := l4netlb.forwardingRules.Delete(existingIPv6FwdRule.Name)
		if err != nil {
			frLogger.Error(err, "l4netlb.forwardingRules.Delete returned error, want nil")
		}
	}

	build := func(ip string) (*composite.ForwardingRule, error) {
		fr, err := l4netlb.buildExpectedIPv6ForwardingRule(bsLink, ip, subnetworkURL, ipCollection, netTier)
		if err != nil {
			return nil, fmt.Errorf("l4netlb.buildExpectedIPv6ForwardingRule(%s, %s, %s, %s, %v) returned error %w, want nil", bsLink, ip, subnetworkURL, ipCollection, netTier, err)
		}
		return fr, nil
	}
	if existingIPv6FwdRule != nil {
		expectedBeforeHold, err := build(ipv6AddrToUse)
		if err != nil {
			return nil, l4utils.ResourceResync, err
		}
		equal, err := forwardingrules.EqualIPv6(existingIPv6FwdRule, expectedBeforeHold)
		if err != nil {
			return existingIPv6FwdRule, l4utils.ResourceResync, err
		}
		if equal {
			frLogger.V(2).Info("ensureIPv6ForwardingRule: Skipping update of unchanged ipv6 forwarding rule")
			return existingIPv6FwdRule, l4utils.ResourceResync, nil
		}
	}

	// The forwarding rule is created, or deleted and re-created: hold its IP first, and
	// build the rule with the held IP (the reservation picks it when ipv6AddrToUse is
	// empty). With a network tier annotation, the reservation also tears down a rule with
	// another network tier, which must happen before the mismatch is reported below:
	// otherwise the rule in the old tier would never be deleted, and every sync would report
	// the mismatch again.
	held, err := holder.Hold()
	if err != nil {
		return nil, l4utils.ResourceResync, err
	}
	expectedIPv6FwdRule, err := build(held.IP)
	if err != nil {
		return nil, l4utils.ResourceResync, err
	}

	if existingIPv6FwdRule != nil {
		if existingIPv6FwdRule.NetworkTier != expectedIPv6FwdRule.NetworkTier {
			resource := fmt.Sprintf("Forwarding rule (%v)", existingIPv6FwdRule.Name)
			networkTierMismatchError := l4utils.NewNetworkTierErr(resource, existingIPv6FwdRule.NetworkTier, expectedIPv6FwdRule.NetworkTier)
			return nil, l4utils.ResourceResync, networkTierMismatchError
		}
		err = l4netlb.deleteChangedIPv6ForwardingRule(existingIPv6FwdRule, expectedIPv6FwdRule)
		if err != nil {
			return nil, l4utils.ResourceUpdate, err
		}
	}
	frLogger.V(2).Info("ensureIPv6ForwardingRule: Creating/Recreating forwarding rule", "expectedIPv6FwdRule", expectedIPv6FwdRule)
	err = l4netlb.forwardingRules.Create(expectedIPv6FwdRule)
	if err != nil {
		return nil, l4utils.ResourceUpdate, err
	}

	createdFr, err := l4netlb.forwardingRules.Get(expectedIPv6FwdRule.Name)
	return createdFr, l4utils.ResourceUpdate, err
}

func (l4netlb *L4NetLB) buildExpectedIPv6ForwardingRule(bsLink, ipv6AddressToUse, subnetworkURL, ipCollection string, netTier cloud.NetworkTier) (*composite.ForwardingRule, error) {
	frName := l4netlb.ipv6FRName()

	if l4netlb.mixedProtocolUsingL3() {
		protocol := forwardingrules.GetProtocol(l4netlb.Service.Spec.Ports)
		if protocol == forwardingrules.ProtocolL3 {
			frName = l4netlb.l3FRName()
		}
	}

	frDesc, err := utils.MakeL4IPv6ForwardingRuleDescription(l4netlb.Service)
	if err != nil {
		return nil, fmt.Errorf("failed to compute description for forwarding rule %s, err: %w", frName, err)
	}

	// ipv6AddressToUse will be returned from address manager without /96 prefix.
	// for creating external IPv6 forwarding rule, address has to be specified with /96 prefix, or API will return error.
	// This applies only to IPv6 External Forwarding rules,
	// there is no such requirement for internal IPv6 forwarding rules.
	if ipv6AddressToUse != "" && !strings.HasSuffix(ipv6AddressToUse, prefix96range) {
		ipv6AddressToUse += prefix96range
	}

	svcPorts := l4netlb.Service.Spec.Ports
	ports := utils.GetPorts(svcPorts)
	portRange := utils.MinMaxPortRange(svcPorts)
	allPorts := false

	if len(ports) <= maxForwardedPorts && flags.F.EnableDiscretePortForwarding {
		portRange = ""
	} else {
		ports = nil
	}

	protocol := string(utils.GetProtocol(svcPorts))
	if l4netlb.mixedProtocolUsingL3() {
		protocol = forwardingrules.GetProtocol(svcPorts)
		if protocol == forwardingrules.ProtocolL3 {
			portRange, ports = "", nil
			allPorts = true
		}
	}

	fr := &composite.ForwardingRule{
		Name:                frName,
		Description:         frDesc,
		IPAddress:           ipv6AddressToUse,
		IPProtocol:          string(protocol),
		PortRange:           portRange,
		LoadBalancingScheme: string(cloud.SchemeExternal),
		BackendService:      bsLink,
		IpVersion:           IPVersionIPv6,
		NetworkTier:         netTier.ToGCEValue(),
		Subnetwork:          subnetworkURL,
		AllPorts:            allPorts,
		Ports:               ports,
		IpCollection:        ipCollection,
	}

	return fr, nil
}

func (l4netlb *L4NetLB) deleteChangedIPv6ForwardingRule(existingFwdRule *composite.ForwardingRule, expectedFwdRule *composite.ForwardingRule) error {
	frDiff := cmp.Diff(existingFwdRule, expectedFwdRule, cmpopts.IgnoreFields(composite.ForwardingRule{}, "IPAddress"))
	l4netlb.svcLogger.V(2).Info("IPv6 External forwarding rule changed. Deleting existing ipv6 forwarding rule.",
		"existingForwardingRule", fmt.Sprintf("%+v", existingFwdRule), "newForwardingRule", fmt.Sprintf("%+v", expectedFwdRule), "diff", frDiff)

	err := l4netlb.forwardingRules.Delete(existingFwdRule.Name)
	if err != nil {
		return err
	}
	l4netlb.recorder.Eventf(l4netlb.Service, corev1.EventTypeNormal, events.SyncIngress, "External ForwardingRule %q deleted", existingFwdRule.Name)
	return nil
}
