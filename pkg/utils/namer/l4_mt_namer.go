/*
Copyright 2026 The Kubernetes Authors.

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

package namer

import (
	"fmt"
	"strconv"
	"strings"

	providerconfig "k8s.io/ingress-gce/pkg/apis/providerconfig/v1"
	"k8s.io/ingress-gce/pkg/utils/common"
	"k8s.io/klog/v2"
)

const (
	// mtL4Prefix is the 7-character prefix for multi-tenant L4 GCE resources:
	// "gk3-mt" (mtNamerPrefix) + "1" (mtSchemaVersionV1).
	mtL4Prefix = mtNamerPrefix + mtSchemaVersionV1

	// maximumMTL4CombinedLength is the maximum combined length of namespace and
	// name portions in an MT L4 resource name:
	//   gk3-mt1-{tenantUID}-{ns}-{name}-{nsNameHash}
	// Computed as: 63 - 7 (prefix) - 8 (tenantUID) - 8 (nsNameHash) - 4 (dashes) = 36.
	maximumMTL4CombinedLength = 36

	// AccessLevelLabel identifies the privilege level of a ProviderConfig principal.
	AccessLevelLabel = "tenancy.gke.io/access-level"
	// SupervisorAccessLevel is the AccessLevelLabel value for the cluster Supervisor ProviderConfig.
	SupervisorAccessLevel = "supervisor"

	firewallHcSuffixNoDash = "fw"
)

// Compile-time check that L4MTNamer satisfies L4ResourcesNamer.
var _ L4ResourcesNamer = (*L4MTNamer)(nil)

// L4MTNamer implements the multi-tenant naming scheme for L4 LoadBalancer resources.
//
// Format examples (max 63 characters, always preserving the 8-char service hash):
//   - Backend / Firewall / Dedicated HC: gk3-mt1-{tenantUID}-{ns}-{name}-{nsNameHash}
//   - Forwarding Rule:                   gk3-mt1-{tenantUID}-{protocol}-{ns}-{name}-{nsNameHash}
//   - Primary NetLB FR / Static IP:      gk3-mt1-{tenantUID}-{svcUID}
//   - Shared HC:                         gk3-mt1-{tenantUID}-l4-shared-hc
type L4MTNamer struct {
	// Namer wraps the tenant's MTNamer to satisfy BackendNamer methods.
	*Namer
	// mtPrefix is "gk3-mt1".
	mtPrefix string
	// tenantUID is the 8-character content hash of the tenant principal ID
	// (or cluster kube-system UID for Supervisor fallback).
	tenantUID string
}

// IsSupervisor returns true if the ProviderConfig represents the cluster Supervisor.
func IsSupervisor(pc *providerconfig.ProviderConfig) bool {
	if pc == nil {
		return false
	}
	return pc.Labels[AccessLevelLabel] == SupervisorAccessLevel
}

// ResolveTenantUID resolves the naming seed UID for a ProviderConfig.
// It uses pc.Spec.PrincipalInfo.ID when populated, and falls back to kubeSystemUID
// only when IsSupervisor(pc) is true. A non-supervisor ProviderConfig with a missing
// PrincipalInfo.ID returns an error rather than inheriting the cluster UID.
func ResolveTenantUID(pc *providerconfig.ProviderConfig, kubeSystemUID string) (string, error) {
	if pc == nil {
		return "", fmt.Errorf("providerConfig cannot be nil")
	}
	if pc.Spec.PrincipalInfo != nil && pc.Spec.PrincipalInfo.ID != "" {
		return pc.Spec.PrincipalInfo.ID, nil
	}
	if IsSupervisor(pc) {
		if kubeSystemUID == "" {
			return "", fmt.Errorf("supervisor ProviderConfig %q has empty spec.principalInfo.id and empty kubeSystemUID", pc.Name)
		}
		return kubeSystemUID, nil
	}
	return "", fmt.Errorf("non-supervisor ProviderConfig %q has empty spec.principalInfo.id", pc.Name)
}

// NewL4MTNamer creates an L4MTNamer scoped to tenantUID, wrapping a tenant MTNamer.
// tenantUID is hashed to an 8-character content hash matching L4Namer's UID format.
func NewL4MTNamer(tenantUID string, clusterNamer *Namer, logger klog.Logger) *L4MTNamer {
	firewallName := ""
	if clusterNamer != nil {
		firewallName = clusterNamer.Firewall()
	}
	hashedUID := common.ContentHash(tenantUID, clusterUIDLength)
	return &L4MTNamer{
		Namer:     NewMTNamer(tenantUID, firewallName, logger),
		mtPrefix:  mtL4Prefix,
		tenantUID: hashedUID,
	}
}

// L4Backend returns the GCE L4 backend / VM-IP NEG name for the service:
//
//	gk3-mt1-{tenantUID}-{ns}-{name}-{nsNameHash}
func (n *L4MTNamer) L4Backend(namespace, name string) string {
	return n.L4FirewallV21(namespace, name, "")
}

// NonDefaultSubnetNEG returns the GCE NEG name for L4 NEGs in a non-default subnet:
//
//	gk3-mt1-{tenantUID}-{ns}-{name}-{subnetHash}-{nsNameHash}
//
// Max ns+name budget is 29 characters (36 - 6 subnetHash - 1 dash).
func (n *L4MTNamer) NonDefaultSubnetNEG(namespace, name, subnetName string, _ int32) (string, error) {
	return strings.Join([]string{
		n.mtPrefix,
		n.tenantUID,
		getTrimmedNamespacedName(namespace, name, maximumMTL4CombinedLength-subnetHashLength-1),
		subnetHash(subnetName),
		n.getServiceHash(namespace, name),
	}, "-"), nil
}

// NonDefaultSubnetCustomNEG returns the GCE NEG name in a non-default subnet
// when the NEG name is a custom one.
func (n *L4MTNamer) NonDefaultSubnetCustomNEG(customNEGName, subnetName string) (string, error) {
	if len(customNEGName) > MaxDefaultSubnetNegNameLength {
		return "", ErrCustomNEGNameTooLong
	}
	return fmt.Sprintf("%s-%s", customNEGName, subnetHash(subnetName)), nil
}

// L4Firewall returns the GCE firewall name for the service (identical to L4Backend):
//
//	gk3-mt1-{tenantUID}-{ns}-{name}-{nsNameHash}
func (n *L4MTNamer) L4Firewall(namespace, name string) string {
	return n.L4Backend(namespace, name)
}

// L4FirewallV21 returns a GCE resource name with an optional trailing suffix,
// dynamically truncating namespace and name while always preserving the 8-character hash:
//
//	gk3-mt1-{tenantUID}-{ns}-{name}-{nsNameHash}[-{suffix}]
func (n *L4MTNamer) L4FirewallV21(namespace, name, suffix string) string {
	nameHash := n.getServiceHash(namespace, name)
	lengthUsed := len(n.mtPrefix) + 1 +
		len(n.tenantUID) + 1 +
		len(nameHash) + 1 +
		1 // dash between namespace and name
	if suffix != "" {
		lengthUsed += len(suffix) + 1
	}
	lengthForHumanReadableName := maxResourceNameLength - lengthUsed

	parts := []string{
		n.mtPrefix,
		n.tenantUID,
		getTrimmedNamespacedName(namespace, name, lengthForHumanReadableName),
		nameHash,
	}
	if suffix != "" {
		parts = append(parts, suffix)
	}
	return strings.Join(parts, "-")
}

// L4FirewallDeny returns the GCE firewall name for the deny rule:
//
//	gk3-mt1-{tenantUID}-{ns}-{name}-{nsNameHash}-deny
func (n *L4MTNamer) L4FirewallDeny(namespace, name string) string {
	return n.L4FirewallV21(namespace, name, "deny")
}

// L4IPv6Firewall returns the GCE IPv6 firewall name for the service:
//
//	gk3-mt1-{tenantUID}-{ns}-{name}-{nsNameHash}-ipv6
func (n *L4MTNamer) L4IPv6Firewall(namespace, name string) string {
	return n.L4FirewallV21(namespace, name, ipv6Suffix)
}

// L4IPv6FirewallDeny returns the GCE IPv6 firewall name for the deny rule:
//
//	gk3-mt1-{tenantUID}-{ns}-{name}-{nsNameHash}-deny-ipv6
func (n *L4MTNamer) L4IPv6FirewallDeny(namespace, name string) string {
	return n.L4FirewallV21(namespace, name, "deny-ipv6")
}

// L4ForwardingRule returns the L4 forwarding rule name for the service and protocol:
//
//	gk3-mt1-{tenantUID}-{protocol}-{ns}-{name}-{nsNameHash}
func (n *L4MTNamer) L4ForwardingRule(namespace, name, protocol string) string {
	return n.l4ForwardingRuleWithSuffix(namespace, name, protocol, "")
}

// L4NetLBPrimaryForwardingRule returns the primary single-protocol NetLB
// forwarding rule (and controller-managed static IP address) name for a service:
//
//	gk3-mt1-{tenantUID}-{svcUID}
//
// Hyphens are stripped from serviceUID and the result is capped so that both
// the IPv4 name and the "-ipv6" suffixed IPv6 name stay within 63 characters.
// For standard 32-char Kubernetes UUIDs the output is 49 characters (54 with "-ipv6"),
// distinct from mixed-protocol gk3-mt1-{tenantUID}-{protocol}-... rules.
func (n *L4MTNamer) L4NetLBPrimaryForwardingRule(serviceUID string) string {
	cleanUID := strings.ReplaceAll(strings.ToLower(serviceUID), "-", "")
	if cleanUID == "" {
		return strings.Join([]string{n.mtPrefix, n.tenantUID}, "-")
	}
	maxUIDLen := maxResourceNameLength - len(n.mtPrefix) - 1 - len(n.tenantUID) - 1 - len("-"+ipv6Suffix)
	if len(cleanUID) > maxUIDLen {
		cleanUID = cleanUID[:maxUIDLen]
	}
	return strings.Join([]string{n.mtPrefix, n.tenantUID, cleanUID}, "-")
}

// L4NetLBForwardingRule returns the L4 NetLB forwarding rule name with a base36 index:
//
//	gk3-mt1-{tenantUID}-{protocol}-{ns}-{name}-{nsNameHash}-{num}
func (n *L4MTNamer) L4NetLBForwardingRule(namespace, name, protocol string, num uint) string {
	encodedNum := strconv.FormatUint(uint64(num), base36)
	return n.l4ForwardingRuleWithSuffix(namespace, name, protocol, encodedNum)
}

// L4HealthCheck returns the L4 health check name (shared or dedicated).
func (n *L4MTNamer) L4HealthCheck(namespace, name string, shared bool) string {
	if shared {
		return strings.Join([]string{n.mtPrefix, n.tenantUID, sharedHcSuffix}, "-")
	}
	return n.L4Backend(namespace, name)
}

// L4HealthCheckFirewall returns the L4 health check firewall name (shared or dedicated):
//   - Shared:    gk3-mt1-{tenantUID}-l4-shared-hc-fw
//   - Dedicated: gk3-mt1-{tenantUID}-{ns}-{name}-{nsNameHash}-fw
func (n *L4MTNamer) L4HealthCheckFirewall(namespace, name string, shared bool) string {
	if shared {
		return strings.Join([]string{n.mtPrefix, n.tenantUID, sharedFirewallHcSuffix}, "-")
	}
	return n.L4FirewallV21(namespace, name, firewallHcSuffixNoDash)
}

// L4IPv6ForwardingRule returns the IPv6 L4 forwarding rule name:
//
//	gk3-mt1-{tenantUID}-{protocol}-{ns}-{name}-{nsNameHash}-ipv6
func (n *L4MTNamer) L4IPv6ForwardingRule(namespace, name, protocol string) string {
	return n.l4ForwardingRuleWithSuffix(namespace, name, protocol, ipv6Suffix)
}

// L4NetLBIPv6ForwardingRule returns the IPv6 L4 NetLB forwarding rule name with a base36 index:
//
//	gk3-mt1-{tenantUID}-{protocol}-{ns}-{name}-{nsNameHash}-{num}-ipv6
func (n *L4MTNamer) L4NetLBIPv6ForwardingRule(namespace, name, protocol string, num uint) string {
	encodedNum := strconv.FormatUint(uint64(num), base36)
	return n.l4ForwardingRuleWithSuffix(namespace, name, protocol, encodedNum+"-"+ipv6Suffix)
}

// L4IPv6HealthCheckFirewall returns the IPv6 L4 health check firewall name (shared or dedicated):
//   - Shared:    gk3-mt1-{tenantUID}-l4-shared-hc-fw-ipv6
//   - Dedicated: gk3-mt1-{tenantUID}-{ns}-{name}-{nsNameHash}-fw-ipv6
func (n *L4MTNamer) L4IPv6HealthCheckFirewall(namespace, name string, shared bool) string {
	if shared {
		return strings.Join([]string{n.mtPrefix, n.tenantUID, sharedFirewallHcSuffix, ipv6Suffix}, "-")
	}
	return n.L4FirewallV21(namespace, name, firewallHcIPv6SuffixLong)
}

// L4IPv6HealthCheckFirewallLong returns the IPv6 L4 health check firewall name.
// Because L4MTNamer always preserves the 8-character hash, this is identical to
// L4IPv6HealthCheckFirewall.
func (n *L4MTNamer) L4IPv6HealthCheckFirewallLong(namespace, name string, shared bool) string {
	return n.L4IPv6HealthCheckFirewall(namespace, name, shared)
}

// IsNEG indicates if the given name is a NEG following this tenant's L4 MT naming convention.
func (n *L4MTNamer) IsNEG(name string) bool {
	return strings.HasPrefix(name, n.mtPrefix+"-"+n.tenantUID)
}

func (n *L4MTNamer) l4ForwardingRuleWithSuffix(namespace, name, protocol, suffix string) string {
	protocol = strings.ToLower(protocol)
	if protocol == "l3_default" {
		protocol = l3ProtocolWithoutUnderscore
	}

	nameHash := n.getServiceHash(namespace, name)
	lengthUsed := len(n.mtPrefix) + 1 +
		len(protocol) + 1 +
		len(n.tenantUID) + 1 +
		len(nameHash) + 1 +
		1 // dash between namespace and name
	if suffix != "" {
		lengthUsed += len(suffix) + 1
	}
	lengthForHumanReadableName := maxResourceNameLength - lengthUsed

	parts := []string{
		n.mtPrefix,
		n.tenantUID,
		protocol,
		getTrimmedNamespacedName(namespace, name, lengthForHumanReadableName),
		nameHash,
	}
	if suffix != "" {
		parts = append(parts, suffix)
	}
	return strings.Join(parts, "-")
}

func (n *L4MTNamer) getServiceHash(namespace, name string) string {
	lbString := strings.Join([]string{n.tenantUID, namespace, name}, ";")
	return common.ContentHash(lbString, 8)
}
