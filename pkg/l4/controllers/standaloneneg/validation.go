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

package standaloneneg

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/ingress-gce/pkg/composite"
	l4utils "k8s.io/ingress-gce/pkg/l4/utils"
	"k8s.io/klog/v2"
)

const (
	minPort = 1
	maxPort = 65535
)

var (
	// supportedLBSchemes is a list of supported LB schemes. Only Forwarding rules
	// with these schemes can be referenced in a L4 standalone NEG service.
	supportedLBSchemes = []string{
		string(cloud.SchemeExternal),
		"EXTERNAL_PASSTHROUGH",
	}
	// supportedFRProtocols is a list of supported protocols. Only Forwarding
	// rules with these protocols can be referenced in a L4 standalone NEG
	// service.
	supportedFRProtocols = []string{
		"TCP",
		"UDP",
		"L3_DEFAULT",
	}
)

func isSchemeSupported(lbScheme string) bool {
	return slices.Contains(supportedLBSchemes, lbScheme)
}

func isFRProtocolSupported(protocol string) bool {
	return slices.Contains(supportedFRProtocols, protocol)
}

// validateForwardingRule checks that the forwarding rule is supported and
// compatible with the service, returning its canonical VIP addresses and any
// non-blocking warnings.
func validateForwardingRule(svc *v1.Service, fr *composite.ForwardingRule, frName string) ([]string, []syncWarning, error) {
	var errs []error
	var warnings []syncWarning
	if !isSchemeSupported(fr.LoadBalancingScheme) {
		errs = append(errs, l4utils.NewUnsupportedLoadBalancingSchemeError(frName, fr.LoadBalancingScheme, supportedLBSchemes))
	}
	if !isFRProtocolSupported(fr.IPProtocol) {
		errs = append(errs, l4utils.NewUnsupportedProtocolError(frName, fr.IPProtocol, supportedFRProtocols))
	} else {
		portWarnings, portErr := validateForwardingRulePorts(svc, fr, frName)
		if portErr != nil {
			errs = append(errs, portErr)
		}
		warnings = append(warnings, portWarnings...)
	}
	if len(fr.IPAddresses) > 2 {
		errs = append(errs, fmt.Errorf("forwarding rule %s has more than 2 IP addresses", frName))
	}
	vips, frFamily, ipErr := parseForwardingRuleVIPs(fr, frName)
	if ipErr != nil {
		errs = append(errs, ipErr)
	} else if frFamily != "" && !isIPFamilyEnabled(svc, frFamily) {
		errs = append(errs, l4utils.NewIPFamilyMismatchError(frName, frFamily))
	}
	return vips, warnings, errors.Join(errs...)
}

// backendServiceKey returns the key of the backend service referenced by the
// forwarding rule.
func backendServiceKey(fr *composite.ForwardingRule) (*meta.Key, error) {
	bsURL := fr.BackendService
	if bsURL == "" {
		return nil, l4utils.NewUserError(fmt.Errorf("the service NEGs are not attached to the load balancer, forwarding rule is missing the backend service reference"))
	}
	resourceID, err := cloud.ParseResourceURL(bsURL)
	if err != nil {
		return nil, l4utils.NewUserError(fmt.Errorf("failed to parse backend service URL %s: %w", bsURL, err))
	}
	if resourceID == nil || resourceID.Key == nil || resourceID.Key.Name == "" {
		return nil, l4utils.NewUserError(fmt.Errorf("invalid backend service URL %s: missing resource key", bsURL))
	}
	return resourceID.Key, nil
}

// syncWarning is a problem of the load balancer that doesn't make it
// unusable, reported as a Warning event on the service.
type syncWarning struct {
	reason  string
	message string
}

// validateBackendServiceAttachment checks that the backend service has any of
// the service NEGs attached. A backend service that only has draining NEGs
// attached is still usable, not to disrupt the traffic while the user switches
// it to the active NEGs, but a warning is returned. Backends that can't be
// parsed are skipped.
func validateBackendServiceAttachment(bs *composite.BackendService, negs serviceNEGs, logger klog.Logger) (warnings []syncWarning, err error) {
	if negs.active.Len() == 0 && negs.draining.Len() == 0 {
		return nil, l4utils.NewUserError(fmt.Errorf("no NEGs of the service found in its ServiceNetworkEndpointGroups, check the events of the service: %w", l4utils.NewBackendNotAttachedError(bs.Name)))
	}
	var drainingNEGs []string
	for _, be := range bs.Backends {
		if be == nil || be.Group == "" {
			continue
		}
		groupID, parseErr := cloud.ParseResourceURL(be.Group)
		if parseErr != nil {
			logger.V(2).Info("Skipping backend with an invalid group URL", "backendService", bs.Name, "group", be.Group, "err", parseErr)
			continue
		}
		if groupID.Key == nil {
			logger.V(2).Info("Skipping backend with a group URL without resource key", "backendService", bs.Name, "group", be.Group)
			continue
		}
		if negs.active.Has(groupID.MapKey()) {
			return nil, nil
		}
		if negs.draining.Has(groupID.MapKey()) {
			drainingNEGs = append(drainingNEGs, groupID.Key.Zone+"/"+groupID.Key.Name)
		}
	}
	if len(drainingNEGs) > 0 {
		return []syncWarning{{
			reason: "DrainingNEGsAttached",
			message: fmt.Sprintf("Backend service %s only has NEGs attached that are no longer synced, of a previous NEG name or of a removed subnet: %s. "+
				"Attach the NEGs of the service that are not being deleted, listed in its ServiceNetworkEndpointGroups, and detach these ones.",
				bs.Name, strings.Join(drainingNEGs, ", ")),
		}}, nil
	}
	return nil, l4utils.NewUserError(l4utils.NewBackendNotAttachedError(bs.Name))
}

// frAddresses returns the addresses of the forwarding rule. The IPAddress
// field is used by regional forwarding rules, the IPAddresses field by global
// forwarding rules.
func frAddresses(fr *composite.ForwardingRule) []string {
	if len(fr.IPAddresses) > 0 {
		return fr.IPAddresses
	}
	if fr.IPAddress != "" {
		return []string{fr.IPAddress}
	}
	return nil
}

// parseForwardingRuleIPVersion parses the GCE IpVersion field of a forwarding
// rule into a Kubernetes IPFamily. An empty IpVersion returns "", nil.
func parseForwardingRuleIPVersion(ipVersion, frName string) (v1.IPFamily, error) {
	switch ipVersion {
	case "":
		return "", nil
	case "IPV4":
		return v1.IPv4Protocol, nil
	case "IPV6":
		return v1.IPv6Protocol, nil
	default:
		return "", fmt.Errorf("forwarding rule %s has unsupported IP version %q", frName, ipVersion)
	}
}

// parseFRAddress parses a forwarding rule IP address or CIDR (e.g. IPv6 /96 range)
// and returns the base IP address.
func parseFRAddress(address string) (netip.Addr, error) {
	if strings.Contains(address, "/") {
		prefix, err := netip.ParsePrefix(address)
		if err != nil {
			return netip.Addr{}, err
		}
		return prefix.Addr(), nil
	}
	return netip.ParseAddr(address)
}

// parseForwardingRuleVIPs extracts the canonical VIPs and common IP family of
// the forwarding rule. It rejects unparsable addresses, mixed IPv4/IPv6
// addresses, unsupported IpVersion values, and conflicts between fr.IpVersion
// and the parsed addresses. If the forwarding rule has no addresses, it falls
// back to fr.IpVersion when set.
func parseForwardingRuleVIPs(fr *composite.ForwardingRule, frName string) ([]string, v1.IPFamily, error) {
	declaredFamily, err := parseForwardingRuleIPVersion(fr.IpVersion, frName)
	if err != nil {
		return nil, "", err
	}

	var vips []string
	var family v1.IPFamily
	for _, address := range frAddresses(fr) {
		if address == "" {
			continue
		}
		addr, err := parseFRAddress(address)
		if err != nil {
			return nil, "", fmt.Errorf("forwarding rule %s has invalid IP address %q: %w", frName, address, err)
		}
		addrFamily := v1.IPv4Protocol
		if addr.Is6() {
			addrFamily = v1.IPv6Protocol
		}
		if family == "" {
			family = addrFamily
		} else if family != addrFamily {
			return nil, "", fmt.Errorf("forwarding rule %s has mixed IPv4 and IPv6 addresses", frName)
		}
		if declaredFamily != "" && declaredFamily != addrFamily {
			return nil, "", fmt.Errorf("forwarding rule %s has IP version %s but IP address %q is %s", frName, fr.IpVersion, address, addrFamily)
		}
		vips = append(vips, addr.String())
	}

	if family == "" {
		family = declaredFamily
	}
	return vips, family, nil
}

// isIPFamilyEnabled reports whether the given IP family is enabled on the service.
func isIPFamilyEnabled(svc *v1.Service, family v1.IPFamily) bool {
	switch family {
	case v1.IPv4Protocol:
		return l4utils.NeedsIPv4(svc)
	case v1.IPv6Protocol:
		return l4utils.NeedsIPv6(svc)
	default:
		return false
	}
}

type portRange struct {
	start int32
	end   int32
}

func (r portRange) String() string {
	if r.start == r.end {
		return strconv.Itoa(int(r.start))
	}
	return fmt.Sprintf("%d-%d", r.start, r.end)
}

// parsePortRange parses a GCE forwarding rule port specification ("80" or "8080-8082").
func parsePortRange(raw string) (portRange, error) {
	trimmed := strings.TrimSpace(raw)
	startStr, endStr, hasRange := strings.Cut(trimmed, "-")
	start, err := parsePortNumber(startStr)
	if err != nil {
		return portRange{}, fmt.Errorf("invalid port %q: %w", raw, err)
	}
	end := start
	if hasRange {
		end, err = parsePortNumber(endStr)
		if err != nil {
			return portRange{}, fmt.Errorf("invalid port range %q: %w", raw, err)
		}
		if start > end {
			return portRange{}, fmt.Errorf("invalid port range %q: start port %d > end port %d", raw, start, end)
		}
	}
	return portRange{start: start, end: end}, nil
}

func parsePortNumber(s string) (int32, error) {
	p, err := strconv.Atoi(s)
	if err != nil || p < minPort || p > maxPort {
		return 0, fmt.Errorf("port %q must be an integer between %d and %d", s, minPort, maxPort)
	}
	return int32(p), nil
}

// parseForwardingRulePorts extracts the port ranges of a forwarding rule.
// If AllPorts is set or neither Ports nor PortRange is specified, allPorts is true.
func parseForwardingRulePorts(fr *composite.ForwardingRule, frName string) (ranges []portRange, allPorts bool, err error) {
	if len(fr.Ports) > 0 {
		ranges = make([]portRange, 0, len(fr.Ports))
		for _, p := range fr.Ports {
			r, parseErr := parsePortRange(p)
			if parseErr != nil {
				return nil, false, fmt.Errorf("forwarding rule %s has %w", frName, parseErr)
			}
			ranges = append(ranges, r)
		}
		return ranges, false, nil
	}
	if fr.PortRange != "" {
		r, parseErr := parsePortRange(fr.PortRange)
		if parseErr != nil {
			return nil, false, fmt.Errorf("forwarding rule %s has %w", frName, parseErr)
		}
		return []portRange{r}, false, nil
	}
	return nil, true, nil
}

// servicePortsForFRProtocol returns the service port numbers whose protocol is
// compatible with the forwarding rule's IPProtocol (TCP, UDP, or L3_DEFAULT).
func servicePortsForFRProtocol(svc *v1.Service, frProtocol string) sets.Set[int32] {
	ports := sets.New[int32]()
	for _, sp := range svc.Spec.Ports {
		proto := sp.Protocol
		if proto == "" {
			proto = v1.ProtocolTCP
		}
		switch frProtocol {
		case "TCP":
			if proto == v1.ProtocolTCP {
				ports.Insert(sp.Port)
			}
		case "UDP":
			if proto == v1.ProtocolUDP {
				ports.Insert(sp.Port)
			}
		case "L3_DEFAULT":
			if proto == v1.ProtocolTCP || proto == v1.ProtocolUDP {
				ports.Insert(sp.Port)
			}
		}
	}
	return ports
}

// validateForwardingRulePorts verifies that the forwarding rule's ports and
// protocol match the service's exposed ports. If no port matches, an error is
// returned (making the forwarding rule unusable). If some ports match and some
// do not, a warning is returned while keeping the forwarding rule usable.
func validateForwardingRulePorts(svc *v1.Service, fr *composite.ForwardingRule, frName string) ([]syncWarning, error) {
	ranges, allPorts, err := parseForwardingRulePorts(fr, frName)
	if err != nil {
		return nil, err
	}
	svcPorts := servicePortsForFRProtocol(svc, fr.IPProtocol)
	if allPorts {
		if svcPorts.Len() == 0 {
			return nil, fmt.Errorf("forwarding rule %s (%s) does not match any port of the service", frName, fr.IPProtocol)
		}
		return nil, nil
	}

	hasValidPort := false
	var allSpecs []string
	var unmatched []string
	for _, r := range ranges {
		spec := r.String()
		allSpecs = append(allSpecs, spec)
		matchedInRange := 0
		for p := range svcPorts {
			if r.start <= p && p <= r.end {
				matchedInRange++
			}
		}
		if matchedInRange > 0 {
			hasValidPort = true
		}
		if matchedInRange < int(r.end-r.start+1) {
			unmatched = append(unmatched, spec)
		}
	}

	if !hasValidPort {
		return nil, fmt.Errorf("forwarding rule %s (%s ports %s) does not match any port of the service", frName, fr.IPProtocol, strings.Join(allSpecs, ", "))
	}
	if len(unmatched) > 0 {
		return []syncWarning{{
			reason:  "UnmatchedForwardingRulePorts",
			message: fmt.Sprintf("Forwarding rule %s (%s) forwards ports not exposed by the service: %s", frName, fr.IPProtocol, strings.Join(unmatched, ", ")),
		}}, nil
	}
	return nil, nil
}

// healthCheckKey returns the key of the health check of the backend service.
// The backend service must have a health check.
func healthCheckKey(bs *composite.BackendService) (*meta.Key, error) {
	hcURL := bs.HealthChecks[0]
	hcID, err := cloud.ParseResourceURL(hcURL)
	if err != nil || hcID.Key == nil || hcID.Resource != "healthChecks" {
		return nil, fmt.Errorf("invalid health check URL %q of backend service %s", hcURL, bs.Name)
	}
	return hcID.Key, nil
}

// httpHealthCheckPort returns the port of the HTTP health check. If the health
// check is not an HTTP health check with a fixed port, it returns the reason
// why it can't be used instead.
func httpHealthCheckPort(hc *composite.HealthCheck, hcURL string) (port int64, notUsableReason string) {
	switch {
	case hc.Type != "HTTP" || hc.HttpHealthCheck == nil:
		return 0, fmt.Sprintf("health check %s is of type %s, not HTTP", hcURL, hc.Type)
	case hc.HttpHealthCheck.Port == 0:
		return 0, fmt.Sprintf("HTTP health check %s has no fixed port (port specification %q)", hcURL, hc.HttpHealthCheck.PortSpecification)
	}
	return hc.HttpHealthCheck.Port, ""
}
