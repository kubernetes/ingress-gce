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
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/google/go-cmp/cmp"
	v1 "k8s.io/api/core/v1"
	"k8s.io/ingress-gce/pkg/composite"
	"k8s.io/ingress-gce/pkg/l4/resources"
	l4utils "k8s.io/ingress-gce/pkg/l4/utils"
	"k8s.io/klog/v2"
)

func TestValidateForwardingRule(t *testing.T) {
	// Include both TCP and UDP ports because the test cases below exercise
	// TCP, UDP, and L3_DEFAULT forwarding rules without explicit ports (AllPorts).
	defaultPorts := []v1.ServicePort{tcpPort(80), udpPort(53)}
	ipv4Svc := &v1.Service{Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv4Protocol}, Ports: defaultPorts}}
	ipv6Svc := &v1.Service{Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv6Protocol}, Ports: defaultPorts}}
	dualStackSvc := &v1.Service{Spec: v1.ServiceSpec{IPFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}, Ports: defaultPorts}}
	defaultSvc := &v1.Service{Spec: v1.ServiceSpec{Ports: defaultPorts}}

	testCases := []struct {
		desc                   string
		svc                    *v1.Service
		fr                     *composite.ForwardingRule
		frName                 string
		expectError            bool
		expectErrorMsg         string
		expectIPFamilyMismatch bool
	}{
		{
			desc: "Valid TCP rule",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "TCP",
			},
			frName:      "valid-tcp",
			expectError: false,
		},
		{
			desc: "Valid UDP rule",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "UDP",
			},
			frName:      "valid-udp",
			expectError: false,
		},
		{
			desc: "Valid two IPv4 addresses",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL_PASSTHROUGH",
				IPProtocol:          "TCP",
				IPAddresses:         []string{"10.0.0.100", "10.0.1.101"},
			},
			frName:      "valid-two-ipv4",
			expectError: false,
		},
		{
			desc: "Valid two IPv6 addresses",
			svc:  ipv6Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL_PASSTHROUGH",
				IPProtocol:          "TCP",
				IPAddresses:         []string{"2600:1234::1234/96", "2600:1235::123/96"},
			},
			frName:      "valid-two-ipv6",
			expectError: false,
		},
		{
			desc: "Valid IPv4 rule on dual-stack service",
			svc:  dualStackSvc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "TCP",
				IPAddress:           "10.0.0.100",
			},
			frName:      "valid-ipv4-dual-stack",
			expectError: false,
		},
		{
			desc: "Valid IPv6 rule on dual-stack service",
			svc:  dualStackSvc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "TCP",
				IPAddress:           "2600:1234::1234/96",
			},
			frName:      "valid-ipv6-dual-stack",
			expectError: false,
		},
		{
			desc: "Valid L3_DEFAULT rule",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "L3_DEFAULT",
			},
			frName:      "valid-l3-default",
			expectError: false,
		},
		{
			desc: "Internal scheme not supported",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "INTERNAL",
				IPProtocol:          "TCP",
			},
			frName:         "internal-scheme",
			expectError:    true,
			expectErrorMsg: "forwarding rule internal-scheme has unsupported load balancing scheme: INTERNAL, supported schemes are: EXTERNAL, EXTERNAL_PASSTHROUGH",
		},
		{
			desc: "Valid EXTERNAL_PASSTHROUGH rule",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL_PASSTHROUGH",
				IPProtocol:          "TCP",
			},
			frName:      "valid-ext-passthrough",
			expectError: false,
		},
		{
			desc: "Unsupported scheme",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "INTERNAL_SELF_MANAGED",
				IPProtocol:          "TCP",
			},
			frName:         "invalid-scheme",
			expectError:    true,
			expectErrorMsg: "forwarding rule invalid-scheme has unsupported load balancing scheme: INTERNAL_SELF_MANAGED, supported schemes are: EXTERNAL, EXTERNAL_PASSTHROUGH",
		},
		{
			desc: "Unsupported protocol",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "ESP",
			},
			frName:         "invalid-protocol",
			expectError:    true,
			expectErrorMsg: "forwarding rule invalid-protocol has unsupported protocol: ESP, supported protocols are: TCP, UDP, L3_DEFAULT",
		},
		{
			desc: "More than two IP addresses in IPAddresses array",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL_PASSTHROUGH",
				IPProtocol:          "TCP",
				IPAddresses:         []string{"10.0.0.100", "10.0.0.101", "10.0.0.102"},
			},
			frName:         "too-many-ips",
			expectError:    true,
			expectErrorMsg: "forwarding rule too-many-ips has more than 2 IP addresses",
		},
		{
			desc: "IPv6 forwarding rule on single-stack IPv4 service",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "TCP",
				IPAddress:           "2600:1234::1234/96",
			},
			frName:                 "ipv6-on-ipv4-svc",
			expectError:            true,
			expectErrorMsg:         "forwarding rule ipv6-on-ipv4-svc has IP family IPv6, which is not enabled on the service",
			expectIPFamilyMismatch: true,
		},
		{
			desc: "IPv6 forwarding rule on service with empty IPFamilies defaults to IPv4",
			svc:  defaultSvc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "TCP",
				IPAddress:           "2600:1234::1234/96",
			},
			frName:                 "ipv6-on-default-svc",
			expectError:            true,
			expectErrorMsg:         "forwarding rule ipv6-on-default-svc has IP family IPv6, which is not enabled on the service",
			expectIPFamilyMismatch: true,
		},
		{
			desc: "IPv4 forwarding rule on single-stack IPv6 service",
			svc:  ipv6Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "TCP",
				IPAddress:           "10.0.0.100",
			},
			frName:                 "ipv4-on-ipv6-svc",
			expectError:            true,
			expectErrorMsg:         "forwarding rule ipv4-on-ipv6-svc has IP family IPv4, which is not enabled on the service",
			expectIPFamilyMismatch: true,
		},
		{
			desc: "IpVersion IPV6 without IP address on IPv4 service",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "TCP",
				IpVersion:           "IPV6",
			},
			frName:                 "ipv6-version-only",
			expectError:            true,
			expectErrorMsg:         "forwarding rule ipv6-version-only has IP family IPv6, which is not enabled on the service",
			expectIPFamilyMismatch: true,
		},
		{
			desc: "Conflicting IpVersion and IP address",
			svc:  dualStackSvc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "TCP",
				IpVersion:           "IPV6",
				IPAddress:           "10.0.0.100",
			},
			frName:         "conflicting-ip-version",
			expectError:    true,
			expectErrorMsg: `forwarding rule conflicting-ip-version has IP version IPV6 but IP address "10.0.0.100" is IPv4`,
		},
		{
			desc: "Mixed IPv4 and IPv6 addresses in IPAddresses",
			svc:  dualStackSvc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL_PASSTHROUGH",
				IPProtocol:          "TCP",
				IPAddresses:         []string{"10.0.0.100", "2600:1234::1/96"},
			},
			frName:         "mixed-ips",
			expectError:    true,
			expectErrorMsg: "forwarding rule mixed-ips has mixed IPv4 and IPv6 addresses",
		},
		{
			desc: "Invalid IP address",
			svc:  ipv4Svc,
			fr: &composite.ForwardingRule{
				LoadBalancingScheme: "EXTERNAL",
				IPProtocol:          "TCP",
				IPAddress:           "not-an-ip",
			},
			frName:      "invalid-ip",
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			_, _, err := validateForwardingRule(tc.svc, tc.fr, tc.frName)
			if (err != nil) != tc.expectError {
				t.Errorf("validateForwardingRule() error = %v, expectError = %v", err, tc.expectError)
			}
			if err != nil && tc.expectErrorMsg != "" && err.Error() != tc.expectErrorMsg {
				t.Errorf("validateForwardingRule() error message = %q, expected = %q", err.Error(), tc.expectErrorMsg)
			}
			if got := l4utils.IsIPFamilyMismatchError(err); got != tc.expectIPFamilyMismatch {
				t.Errorf("IsIPFamilyMismatchError(%v) = %v, want %v", err, got, tc.expectIPFamilyMismatch)
			}
		})
	}
}

func TestBackendServiceKey(t *testing.T) {
	testCases := []struct {
		desc      string
		bsURL     string
		wantKey   *meta.Key
		wantError bool
	}{
		{
			desc:    "regional backend service",
			bsURL:   "https://www.googleapis.com/compute/v1/projects/p/regions/us-central1/backendServices/bs",
			wantKey: meta.RegionalKey("bs", "us-central1"),
		},
		{
			desc:    "global backend service",
			bsURL:   "https://www.googleapis.com/compute/v1/projects/p/global/backendServices/bs",
			wantKey: meta.GlobalKey("bs"),
		},
		{
			desc:      "missing backend service",
			bsURL:     "",
			wantError: true,
		},
		{
			desc:      "invalid backend service URL",
			bsURL:     "not/a/url",
			wantError: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			key, err := backendServiceKey(&composite.ForwardingRule{BackendService: tc.bsURL})
			if tc.wantError {
				if err == nil || !resources.IsUserError(err) {
					t.Errorf("backendServiceKey() error = %v, want a user error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("backendServiceKey() error = %v", err)
			}
			if *key != *tc.wantKey {
				t.Errorf("backendServiceKey() = %v, want %v", key, tc.wantKey)
			}
		})
	}
}

func TestValidateBackendServiceAttachment(t *testing.T) {
	activeNEG := negSelfLink(snegTestProject, snegTestZone, snegTestNEG)
	drainingNEG := negSelfLink(snegTestProject, snegTestZone, "old-neg")
	otherNEG := negSelfLink(snegTestProject, snegTestZone, "other-neg")
	negs := serviceNEGs{active: negKeys(t, activeNEG), draining: negKeys(t, drainingNEG)}
	noNEGs := serviceNEGs{active: negKeys(t), draining: negKeys(t)}

	testCases := []struct {
		desc     string
		backends []*composite.Backend
		negs     serviceNEGs
		// wantWarning is a substring of the expected DrainingNEGsAttached warning message, if any.
		wantWarning string
		// wantError is a substring of the expected backend not attached user error, if any.
		wantError string
	}{
		{
			desc:     "active NEG attached",
			backends: []*composite.Backend{{Group: otherNEG}, {Group: activeNEG}},
			negs:     negs,
		},
		{
			desc:     "active and draining NEGs attached",
			backends: []*composite.Backend{{Group: drainingNEG}, {Group: activeNEG}},
			negs:     negs,
		},
		{
			desc:        "only draining NEG attached",
			backends:    []*composite.Backend{{Group: otherNEG}, {Group: drainingNEG}},
			negs:        negs,
			wantWarning: "Backend service bs only has NEGs attached that are no longer synced, of a previous NEG name or of a removed subnet: us-central1-a/old-neg.",
		},
		{
			desc:      "service NEG not attached",
			backends:  []*composite.Backend{{Group: otherNEG}},
			negs:      negs,
			wantError: "the service NEGs are not attached",
		},
		{
			desc:      "invalid backends are skipped",
			backends:  []*composite.Backend{nil, {Group: ""}, {Group: "invalid"}},
			negs:      negs,
			wantError: "the service NEGs are not attached",
		},
		{
			desc:      "no service NEGs",
			backends:  []*composite.Backend{{Group: otherNEG}},
			negs:      noNEGs,
			wantError: "no NEGs of the service found in its ServiceNetworkEndpointGroups",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			warnings, err := validateBackendServiceAttachment(&composite.BackendService{Name: "bs", Backends: tc.backends}, tc.negs, klog.TODO())
			if tc.wantError == "" && err != nil {
				t.Errorf("validateBackendServiceAttachment() error = %v, want nil", err)
			}
			if tc.wantError != "" && (!l4utils.IsBackendNotAttachedError(err) || !resources.IsUserError(err) || !strings.Contains(err.Error(), tc.wantError)) {
				t.Errorf("validateBackendServiceAttachment() error = %v, want a backend not attached user error containing %q", err, tc.wantError)
			}
			switch {
			case tc.wantWarning == "" && len(warnings) != 0:
				t.Errorf("validateBackendServiceAttachment() warnings = %v, want none", warnings)
			case tc.wantWarning != "" && (len(warnings) != 1 || warnings[0].reason != "DrainingNEGsAttached" || !strings.Contains(warnings[0].message, tc.wantWarning)):
				t.Errorf("validateBackendServiceAttachment() warnings = %v, want one DrainingNEGsAttached warning containing %q", warnings, tc.wantWarning)
			}
		})
	}
}

func TestParseForwardingRuleVIPs(t *testing.T) {
	testCases := []struct {
		desc       string
		fr         *composite.ForwardingRule
		wantVIPs   []string
		wantFamily v1.IPFamily
		wantErr    bool
	}{
		{
			desc:       "regional IPv4 forwarding rule",
			fr:         &composite.ForwardingRule{IPAddress: "10.0.0.1"},
			wantVIPs:   []string{"10.0.0.1"},
			wantFamily: v1.IPv4Protocol,
		},
		{
			desc:       "regional IPv4 forwarding rule with matching IpVersion",
			fr:         &composite.ForwardingRule{IPAddress: "10.0.0.1", IpVersion: "IPV4"},
			wantVIPs:   []string{"10.0.0.1"},
			wantFamily: v1.IPv4Protocol,
		},
		{
			desc:       "global IPv4 forwarding rule",
			fr:         &composite.ForwardingRule{IPAddresses: []string{"10.0.0.1", "10.0.0.2"}},
			wantVIPs:   []string{"10.0.0.1", "10.0.0.2"},
			wantFamily: v1.IPv4Protocol,
		},
		{
			desc:       "global IPv6 forwarding rule",
			fr:         &composite.ForwardingRule{IPAddresses: []string{"2001:db8::1/96", "2001:db8::2/96"}, IpVersion: "IPV6"},
			wantVIPs:   []string{"2001:db8::1", "2001:db8::2"},
			wantFamily: v1.IPv6Protocol,
		},
		{
			desc:       "IPv6 address is made canonical",
			fr:         &composite.ForwardingRule{IPAddress: "2001:0db8:0000:0000:0000:0000:0000:0001/96"},
			wantVIPs:   []string{"2001:db8::1"},
			wantFamily: v1.IPv6Protocol,
		},
		{
			desc:       "empty addresses are skipped",
			fr:         &composite.ForwardingRule{IPAddresses: []string{""}},
			wantVIPs:   nil,
			wantFamily: "",
		},
		{
			desc:       "no address falls back to IpVersion",
			fr:         &composite.ForwardingRule{IpVersion: "IPV6"},
			wantVIPs:   nil,
			wantFamily: v1.IPv6Protocol,
		},
		{
			desc:       "no address and no IpVersion",
			fr:         &composite.ForwardingRule{},
			wantVIPs:   nil,
			wantFamily: "",
		},
		{
			desc:    "mixed IPv4 and IPv6 addresses rejected",
			fr:      &composite.ForwardingRule{IPAddresses: []string{"10.0.0.1", "2001:db8::1/96"}},
			wantErr: true,
		},
		{
			desc:    "unparsable address rejected",
			fr:      &composite.ForwardingRule{IPAddress: "not-an-ip"},
			wantErr: true,
		},
		{
			desc:    "invalid CIDR prefix rejected",
			fr:      &composite.ForwardingRule{IPAddress: "2001:db8::1/999"},
			wantErr: true,
		},
		{
			desc:    "conflicting IpVersion IPV4 with IPv6 address rejected",
			fr:      &composite.ForwardingRule{IPAddress: "2001:db8::1/96", IpVersion: "IPV4"},
			wantErr: true,
		},
		{
			desc:    "conflicting IpVersion IPV6 with IPv4 address rejected",
			fr:      &composite.ForwardingRule{IPAddress: "10.0.0.1", IpVersion: "IPV6"},
			wantErr: true,
		},
		{
			desc:    "unsupported IpVersion rejected",
			fr:      &composite.ForwardingRule{IPAddress: "10.0.0.1", IpVersion: "IPV5"},
			wantErr: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			vips, family, err := parseForwardingRuleVIPs(tc.fr, "test-fr")
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseForwardingRuleVIPs() error = %v, wantErr = %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if diff := cmp.Diff(tc.wantVIPs, vips); diff != "" {
				t.Errorf("parseForwardingRuleVIPs() vips mismatch (-want +got):\n%s", diff)
			}
			if family != tc.wantFamily {
				t.Errorf("parseForwardingRuleVIPs() family = %q, want %q", family, tc.wantFamily)
			}
		})
	}
}

func TestHealthCheckKey(t *testing.T) {
	testCases := []struct {
		desc      string
		hcURL     string
		wantKey   *meta.Key
		wantError bool
	}{
		{
			desc:    "regional health check",
			hcURL:   "https://www.googleapis.com/compute/v1/projects/p/regions/us-central1/healthChecks/hc",
			wantKey: meta.RegionalKey("hc", "us-central1"),
		},
		{
			desc:    "global health check",
			hcURL:   "https://www.googleapis.com/compute/v1/projects/p/global/healthChecks/hc",
			wantKey: meta.GlobalKey("hc"),
		},
		{
			desc:      "not a health check",
			hcURL:     "https://www.googleapis.com/compute/v1/projects/p/global/backendServices/bs",
			wantError: true,
		},
		{
			desc:      "invalid URL",
			hcURL:     "invalid",
			wantError: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			key, err := healthCheckKey(&composite.BackendService{Name: "bs", HealthChecks: []string{tc.hcURL}})
			if tc.wantError {
				if err == nil {
					t.Errorf("healthCheckKey() error = nil, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("healthCheckKey() error = %v", err)
			}
			if *key != *tc.wantKey {
				t.Errorf("healthCheckKey() = %v, want %v", key, tc.wantKey)
			}
		})
	}
}

func TestHTTPHealthCheckPort(t *testing.T) {
	testCases := []struct {
		desc          string
		hc            *composite.HealthCheck
		wantPort      int64
		wantNotUsable bool
	}{
		{
			desc:     "HTTP health check with a fixed port",
			hc:       httpHC("hc", 12345),
			wantPort: 12345,
		},
		{
			desc:          "HTTP health check using the serving port",
			hc:            httpHCWithServingPort("hc"),
			wantNotUsable: true,
		},
		{
			desc:          "TCP health check",
			hc:            tcpHC("hc", 12345),
			wantNotUsable: true,
		},
		{
			desc:          "HTTP health check without HTTP settings",
			hc:            &composite.HealthCheck{Name: "hc", Type: "HTTP"},
			wantNotUsable: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			port, notUsableReason := httpHealthCheckPort(tc.hc, "hc-url")
			if port != tc.wantPort {
				t.Errorf("httpHealthCheckPort() port = %d, want %d", port, tc.wantPort)
			}
			if gotNotUsable := notUsableReason != ""; gotNotUsable != tc.wantNotUsable {
				t.Errorf("httpHealthCheckPort() notUsableReason = %q, want not usable = %v", notUsableReason, tc.wantNotUsable)
			}
		})
	}
}

func TestValidateForwardingRulePorts(t *testing.T) {
	svcTCP := &v1.Service{Spec: v1.ServiceSpec{Ports: []v1.ServicePort{tcpPort(80), tcpPort(8081)}}}
	svcDefaultProto := &v1.Service{Spec: v1.ServiceSpec{Ports: []v1.ServicePort{{Port: 80}}}}
	svcTCPAndUDP := &v1.Service{Spec: v1.ServiceSpec{Ports: []v1.ServicePort{tcpPort(80), udpPort(53)}}}
	svcRangeFull := &v1.Service{Spec: v1.ServiceSpec{Ports: []v1.ServicePort{tcpPort(8080), tcpPort(8081), tcpPort(8082)}}}

	testCases := []struct {
		desc        string
		svc         *v1.Service
		fr          *composite.ForwardingRule
		wantWarning string
		wantError   string
	}{
		{
			desc: "exact single port match",
			svc:  svcTCP,
			fr:   &composite.ForwardingRule{IPProtocol: "TCP", Ports: []string{"80"}},
		},
		{
			desc: "empty service protocol defaults to TCP",
			svc:  svcDefaultProto,
			fr:   &composite.ForwardingRule{IPProtocol: "TCP", Ports: []string{"80"}},
		},
		{
			desc: "single-port PortRange exact match",
			svc:  svcTCP,
			fr:   &composite.ForwardingRule{IPProtocol: "TCP", PortRange: "80-80"},
		},
		{
			desc: "all ports in FR Ports list match",
			svc:  svcTCP,
			fr:   &composite.ForwardingRule{IPProtocol: "TCP", Ports: []string{"80", "8081"}},
		},
		{
			desc: "full PortRange covered by service ports has no warning",
			svc:  svcRangeFull,
			fr:   &composite.ForwardingRule{IPProtocol: "TCP", PortRange: "8080-8082"},
		},
		{
			desc:        "partial match in Ports emits warning",
			svc:         svcTCP,
			fr:          &composite.ForwardingRule{IPProtocol: "TCP", Ports: []string{"8081", "8082"}},
			wantWarning: "Forwarding rule test-fr (TCP) forwards ports not exposed by the service: 8082",
		},
		{
			desc:        "partial match in PortRange emits warning with raw range",
			svc:         svcTCP,
			fr:          &composite.ForwardingRule{IPProtocol: "TCP", PortRange: "8080-8082"},
			wantWarning: "Forwarding rule test-fr (TCP) forwards ports not exposed by the service: 8080-8082",
		},
		{
			desc:      "no matching ports returns error",
			svc:       svcTCP,
			fr:        &composite.ForwardingRule{IPProtocol: "TCP", Ports: []string{"12345"}},
			wantError: "forwarding rule test-fr (TCP ports 12345) does not match any port of the service",
		},
		{
			desc:      "single-port PortRange mismatch formats as single port",
			svc:       svcTCP,
			fr:        &composite.ForwardingRule{IPProtocol: "TCP", PortRange: "12345-12345"},
			wantError: "forwarding rule test-fr (TCP ports 12345) does not match any port of the service",
		},
		{
			desc:      "protocol mismatch on same port returns error",
			svc:       svcTCP,
			fr:        &composite.ForwardingRule{IPProtocol: "UDP", Ports: []string{"80"}},
			wantError: "forwarding rule test-fr (UDP ports 80) does not match any port of the service",
		},
		{
			desc: "UDP forwarding rule matches UDP service port",
			svc:  svcTCPAndUDP,
			fr:   &composite.ForwardingRule{IPProtocol: "UDP", Ports: []string{"53"}},
		},
		{
			desc: "L3_DEFAULT AllPorts matches TCP and UDP service",
			svc:  svcTCPAndUDP,
			fr:   &composite.ForwardingRule{IPProtocol: "L3_DEFAULT", AllPorts: true},
		},
		{
			desc: "TCP AllPorts succeeds when service has TCP ports",
			svc:  svcTCP,
			fr:   &composite.ForwardingRule{IPProtocol: "TCP", AllPorts: true},
		},
		{
			desc:      "UDP AllPorts fails when service has only TCP ports",
			svc:       svcTCP,
			fr:        &composite.ForwardingRule{IPProtocol: "UDP", AllPorts: true},
			wantError: "forwarding rule test-fr (UDP) does not match any port of the service",
		},
		{
			desc: "empty Ports/PortRange/AllPorts treated as AllPorts",
			svc:  svcTCP,
			fr:   &composite.ForwardingRule{IPProtocol: "TCP"},
		},
		{
			desc:      "empty Ports/PortRange/AllPorts fails if no matching protocol ports",
			svc:       svcTCP,
			fr:        &composite.ForwardingRule{IPProtocol: "UDP"},
			wantError: "forwarding rule test-fr (UDP) does not match any port of the service",
		},
		{
			desc:      "invalid port string returns error",
			svc:       svcTCP,
			fr:        &composite.ForwardingRule{IPProtocol: "TCP", Ports: []string{"abc"}},
			wantError: `forwarding rule test-fr has invalid port "abc"`,
		},
		{
			desc:      "port out of range returns error",
			svc:       svcTCP,
			fr:        &composite.ForwardingRule{IPProtocol: "TCP", Ports: []string{"70000"}},
			wantError: `forwarding rule test-fr has invalid port "70000"`,
		},
		{
			desc:      "reversed port range returns error",
			svc:       svcTCP,
			fr:        &composite.ForwardingRule{IPProtocol: "TCP", PortRange: "8082-8080"},
			wantError: `forwarding rule test-fr has invalid port range "8082-8080"`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			warnings, err := validateForwardingRulePorts(tc.svc, tc.fr, "test-fr")
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Errorf("validateForwardingRulePorts() error = %v, want substring %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateForwardingRulePorts() unexpected error = %v", err)
			}
			switch {
			case tc.wantWarning == "" && len(warnings) != 0:
				t.Errorf("validateForwardingRulePorts() warnings = %v, want none", warnings)
			case tc.wantWarning != "" && (len(warnings) != 1 || warnings[0].reason != "UnmatchedForwardingRulePorts" || warnings[0].message != tc.wantWarning):
				t.Errorf("validateForwardingRulePorts() warnings = %v, want UnmatchedForwardingRulePorts %q", warnings, tc.wantWarning)
			}
		})
	}
}
