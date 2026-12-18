package namer

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	cloudprovider "k8s.io/cloud-provider"
)

// TestL4Namer verifies that all L4 resource names are of the expected length and format.
func TestL4Namer(t *testing.T) {
	longstring1 := "012345678901234567890123456789012345678901234567890123456789abc"
	longstring2 := "012345678901234567890123456789012345678901234567890123456789pqr"
	type names struct {
		FRName            string
		NetLbFRName       string
		IPv6FRName        string
		NetLbIPv6FRName   string
		NEGName           string
		NonDefaultNEGName string
		FWName            string
		FWDenyName        string
		IPv6FWName        string
		IPv6FWDenyName    string
		HcFwName          string
		IPv6HcFName       string
		IPv6HcFNameLong   string
		HcName            string
	}

	testCases := []struct {
		desc       string
		namespace  string
		name       string
		subnetName string
		proto      string
		sharedHC   bool
		want       names
	}{
		{
			desc:       "simple case",
			namespace:  "namespace",
			name:       "name",
			subnetName: "subnet",
			proto:      "TCP",
			sharedHC:   false,
			want: names{
				FRName:            "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x",
				NetLbFRName:       "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x-a",
				IPv6FRName:        "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x-ipv6",
				NetLbIPv6FRName:   "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x-a-ipv6",
				NEGName:           "k8s2-7kpbhpki-namespace-name-956p2p7x",
				NonDefaultNEGName: "k8s2-7kpbhpki-namespace-name-185075-956p2p7x",
				FWName:            "k8s2-7kpbhpki-namespace-name-956p2p7x",
				FWDenyName:        "k8s2-7kpbhpki-namespace-name-956p2p7x-deny",
				IPv6FWName:        "k8s2-7kpbhpki-namespace-name-956p2p7x-ipv6",
				IPv6FWDenyName:    "k8s2-7kpbhpki-namespace-name-956p2p7x-deny-ipv6",
				HcFwName:          "k8s2-7kpbhpki-namespace-name-956p2p7x-fw",
				IPv6HcFName:       "k8s2-7kpbhpki-namespace-name-956p2p7x-fw-ipv6",
				IPv6HcFNameLong:   "k8s2-7kpbhpki-namespace-name-956p2p7x-fw-ipv6",
				HcName:            "k8s2-7kpbhpki-namespace-name-956p2p7x",
			},
		},
		{
			desc:       "simple case, shared healthcheck",
			namespace:  "namespace",
			name:       "name",
			subnetName: "subnet",
			proto:      "TCP",
			sharedHC:   true,
			want: names{
				FRName:            "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x",
				NetLbFRName:       "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x-a",
				IPv6FRName:        "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x-ipv6",
				NetLbIPv6FRName:   "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x-a-ipv6",
				NEGName:           "k8s2-7kpbhpki-namespace-name-956p2p7x",
				NonDefaultNEGName: "k8s2-7kpbhpki-namespace-name-185075-956p2p7x",
				FWName:            "k8s2-7kpbhpki-namespace-name-956p2p7x",
				FWDenyName:        "k8s2-7kpbhpki-namespace-name-956p2p7x-deny",
				IPv6FWName:        "k8s2-7kpbhpki-namespace-name-956p2p7x-ipv6",
				IPv6FWDenyName:    "k8s2-7kpbhpki-namespace-name-956p2p7x-deny-ipv6",
				HcFwName:          "k8s2-7kpbhpki-l4-shared-hc-fw",
				IPv6HcFName:       "k8s2-7kpbhpki-l4-shared-hc-fw-ipv6",
				IPv6HcFNameLong:   "k8s2-7kpbhpki-l4-shared-hc-fw-ipv6",
				HcName:            "k8s2-7kpbhpki-l4-shared-hc",
			},
		},
		{
			desc:       "long svc and namespace name",
			namespace:  longstring1,
			name:       longstring2,
			subnetName: "subnet",
			proto:      "UDP",
			sharedHC:   false,
			want: names{
				FRName:            "k8s2-udp-7kpbhpki-012345678901234567-01234567890123456-hwm400mg",
				NetLbFRName:       "k8s2-udp-7kpbhpki-012345678901234567-01234567890123456-hwm400-a",
				IPv6FRName:        "k8s2-udp-7kpbhpki-012345678901234567-01234567890123456-hwm-ipv6",
				NetLbIPv6FRName:   "k8s2-udp-7kpbhpki-012345678901234567-01234567890123456-h-a-ipv6",
				NEGName:           "k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm400mg",
				NonDefaultNEGName: "k8s2-7kpbhpki-0123456789012345-0123456789012345-185075-hwm400mg",
				FWName:            "k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm400mg",
				FWDenyName:        "k8s2-7kpbhpki-01234567890123456-01234567890123456-hwm400mg-deny",
				IPv6FWName:        "k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm-ipv6",
				IPv6FWDenyName:    "k8s2-7kpbhpki-012345678901234-01234567890123-hwm400mg-deny-ipv6",
				HcFwName:          "k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm40-fw",
				IPv6HcFName:       "k8s2-7kpbhpki-01234567890123456789-0123456789012345678--fw-ipv6",
				IPv6HcFNameLong:   "k8s2-7kpbhpki-0123456789012345-012345678901234-hwm400mg-fw-ipv6",
				HcName:            "k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm400mg",
			},
		},
		{
			desc:       "long svc and namespace name, shared healthcheck",
			namespace:  longstring1,
			name:       longstring2,
			subnetName: "subnet",
			proto:      "UDP",
			sharedHC:   true,
			want: names{
				FRName:            "k8s2-udp-7kpbhpki-012345678901234567-01234567890123456-hwm400mg",
				NetLbFRName:       "k8s2-udp-7kpbhpki-012345678901234567-01234567890123456-hwm400-a",
				IPv6FRName:        "k8s2-udp-7kpbhpki-012345678901234567-01234567890123456-hwm-ipv6",
				NetLbIPv6FRName:   "k8s2-udp-7kpbhpki-012345678901234567-01234567890123456-h-a-ipv6",
				NEGName:           "k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm400mg",
				NonDefaultNEGName: "k8s2-7kpbhpki-0123456789012345-0123456789012345-185075-hwm400mg",
				FWName:            "k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm400mg",
				FWDenyName:        "k8s2-7kpbhpki-01234567890123456-01234567890123456-hwm400mg-deny",
				IPv6FWName:        "k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm-ipv6",
				IPv6FWDenyName:    "k8s2-7kpbhpki-012345678901234-01234567890123-hwm400mg-deny-ipv6",
				HcFwName:          "k8s2-7kpbhpki-l4-shared-hc-fw",
				IPv6HcFName:       "k8s2-7kpbhpki-l4-shared-hc-fw-ipv6",
				IPv6HcFNameLong:   "k8s2-7kpbhpki-l4-shared-hc-fw-ipv6",
				HcName:            "k8s2-7kpbhpki-l4-shared-hc",
			},
		},
		{
			desc:       "long subnet name",
			namespace:  "namespace",
			name:       "name",
			subnetName: longstring1,
			proto:      "TCP",
			sharedHC:   false,
			want: names{
				FRName:            "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x",
				NetLbFRName:       "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x-a",
				IPv6FRName:        "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x-ipv6",
				NetLbIPv6FRName:   "k8s2-tcp-7kpbhpki-namespace-name-956p2p7x-a-ipv6",
				NEGName:           "k8s2-7kpbhpki-namespace-name-956p2p7x",
				NonDefaultNEGName: "k8s2-7kpbhpki-namespace-name-1fd834-956p2p7x",
				FWName:            "k8s2-7kpbhpki-namespace-name-956p2p7x",
				FWDenyName:        "k8s2-7kpbhpki-namespace-name-956p2p7x-deny",
				IPv6FWName:        "k8s2-7kpbhpki-namespace-name-956p2p7x-ipv6",
				IPv6FWDenyName:    "k8s2-7kpbhpki-namespace-name-956p2p7x-deny-ipv6",
				HcFwName:          "k8s2-7kpbhpki-namespace-name-956p2p7x-fw",
				IPv6HcFName:       "k8s2-7kpbhpki-namespace-name-956p2p7x-fw-ipv6",
				IPv6HcFNameLong:   "k8s2-7kpbhpki-namespace-name-956p2p7x-fw-ipv6",
				HcName:            "k8s2-7kpbhpki-namespace-name-956p2p7x",
			},
		},
		{
			desc:       "l3 protocol",
			namespace:  "namespace",
			name:       "name",
			subnetName: longstring1,
			proto:      "L3_DEFAULT",
			sharedHC:   false,
			want: names{
				FRName:            "k8s2-l3-7kpbhpki-namespace-name-956p2p7x",
				NetLbFRName:       "k8s2-l3-7kpbhpki-namespace-name-956p2p7x-a",
				IPv6FRName:        "k8s2-l3-7kpbhpki-namespace-name-956p2p7x-ipv6",
				NetLbIPv6FRName:   "k8s2-l3-7kpbhpki-namespace-name-956p2p7x-a-ipv6",
				NEGName:           "k8s2-7kpbhpki-namespace-name-956p2p7x",
				NonDefaultNEGName: "k8s2-7kpbhpki-namespace-name-1fd834-956p2p7x",
				FWName:            "k8s2-7kpbhpki-namespace-name-956p2p7x",
				FWDenyName:        "k8s2-7kpbhpki-namespace-name-956p2p7x-deny",
				IPv6FWName:        "k8s2-7kpbhpki-namespace-name-956p2p7x-ipv6",
				IPv6FWDenyName:    "k8s2-7kpbhpki-namespace-name-956p2p7x-deny-ipv6",
				HcFwName:          "k8s2-7kpbhpki-namespace-name-956p2p7x-fw",
				IPv6HcFName:       "k8s2-7kpbhpki-namespace-name-956p2p7x-fw-ipv6",
				IPv6HcFNameLong:   "k8s2-7kpbhpki-namespace-name-956p2p7x-fw-ipv6",
				HcName:            "k8s2-7kpbhpki-namespace-name-956p2p7x",
			},
		},
		{
			desc:       "l3 protocol with long svc and namespace name",
			namespace:  longstring1,
			name:       longstring2,
			subnetName: "subnet",
			proto:      "L3_DEFAULT",
			sharedHC:   true,
			want: names{
				FRName:            "k8s2-l3-7kpbhpki-012345678901234567-012345678901234567-hwm400mg",
				NetLbFRName:       "k8s2-l3-7kpbhpki-012345678901234567-012345678901234567-hwm400-a",
				IPv6FRName:        "k8s2-l3-7kpbhpki-012345678901234567-012345678901234567-hwm-ipv6",
				NetLbIPv6FRName:   "k8s2-l3-7kpbhpki-012345678901234567-012345678901234567-h-a-ipv6",
				NEGName:           "k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm400mg",
				NonDefaultNEGName: "k8s2-7kpbhpki-0123456789012345-0123456789012345-185075-hwm400mg",
				FWName:            "k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm400mg",
				FWDenyName:        "k8s2-7kpbhpki-01234567890123456-01234567890123456-hwm400mg-deny",
				IPv6FWName:        "k8s2-7kpbhpki-01234567890123456789-0123456789012345678-hwm-ipv6",
				IPv6FWDenyName:    "k8s2-7kpbhpki-012345678901234-01234567890123-hwm400mg-deny-ipv6",
				HcFwName:          "k8s2-7kpbhpki-l4-shared-hc-fw",
				IPv6HcFName:       "k8s2-7kpbhpki-l4-shared-hc-fw-ipv6",
				IPv6HcFNameLong:   "k8s2-7kpbhpki-l4-shared-hc-fw-ipv6",
				HcName:            "k8s2-7kpbhpki-l4-shared-hc",
			},
		},
	}

	namer := NewL4Namer(kubeSystemUID, nil)
	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			const frNumber = uint(10)

			nonDefaultNEGName, err := namer.NonDefaultSubnetNEG(tc.namespace, tc.name, tc.subnetName, 0)
			if err != nil {
				t.Fatalf("NonDefaultSubnetNEG: unexpected error: %v", err)
			}
			// Act
			got := names{
				FRName:            namer.L4ForwardingRule(tc.namespace, tc.name, strings.ToLower(tc.proto)),
				NetLbFRName:       namer.L4NetLBForwardingRule(tc.namespace, tc.name, strings.ToLower(tc.proto), frNumber),
				IPv6FRName:        namer.L4IPv6ForwardingRule(tc.namespace, tc.name, strings.ToLower(tc.proto)),
				NetLbIPv6FRName:   namer.L4NetLBIPv6ForwardingRule(tc.namespace, tc.name, strings.ToLower(tc.proto), frNumber),
				NEGName:           namer.L4Backend(tc.namespace, tc.name),
				NonDefaultNEGName: nonDefaultNEGName,
				FWName:            namer.L4Firewall(tc.namespace, tc.name),
				FWDenyName:        namer.L4FirewallDeny(tc.namespace, tc.name),
				IPv6FWName:        namer.L4IPv6Firewall(tc.namespace, tc.name),
				IPv6FWDenyName:    namer.L4IPv6FirewallDeny(tc.namespace, tc.name),
				HcName:            namer.L4HealthCheck(tc.namespace, tc.name, tc.sharedHC),
				HcFwName:          namer.L4HealthCheckFirewall(tc.namespace, tc.name, tc.sharedHC),
				IPv6HcFName:       namer.L4IPv6HealthCheckFirewall(tc.namespace, tc.name, tc.sharedHC),
				IPv6HcFNameLong:   namer.L4IPv6HealthCheckFirewallLong(tc.namespace, tc.name, tc.sharedHC),
			}

			// Assert
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("got != want, (-want, +got):\n%s", diff)
			}

			// Extra check for naming length
			v := reflect.ValueOf(got)
			for i := 0; i < v.NumField(); i++ {
				field := v.Field(i)
				if field.Kind() == reflect.String {
					fieldName := v.Type().Field(i).Name
					if len(field.String()) > maxResourceNameLength {
						t.Errorf("%s: got len(%s) == %v, want <= %d", tc.desc, fieldName, len(field.String()), maxResourceNameLength)
					}
				}
			}
		})
	}
}

func TestNonDefaultSubnetCustomNEG(t *testing.T) {
	testCases := []struct {
		desc          string
		customNEGName string
		subnetName    string
		wantNEGName   string
		wantErr       bool
	}{
		{
			desc:          "simple case",
			customNEGName: "custom-neg-name",
			subnetName:    "subnet",
			wantNEGName:   "custom-neg-name-185075",
			wantErr:       false,
		},
		{
			desc:          "another simple case",
			customNEGName: "another-custom-neg-name",
			subnetName:    "another-subnet",
			wantNEGName:   "another-custom-neg-name-9247c5",
			wantErr:       false,
		},
		{
			desc:          "max default subnet neg name too long",
			customNEGName: "very-long-custom-neg-name-over-max-default-subnet-neg-name-length",
			subnetName:    "subnet",
			wantNEGName:   "",
			wantErr:       true,
		},
	}

	namer := NewL4Namer(kubeSystemUID, nil)
	for _, tc := range testCases {
		tc := tc
		t.Run(fmt.Sprint(tc.desc), func(t *testing.T) {
			t.Parallel()

			got, err := namer.NonDefaultSubnetCustomNEG(tc.customNEGName, tc.subnetName)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Errorf("NonDefaultSubnetCustomNEG() = %v; gotErr = %t, wantErr = %t", err, gotErr, tc.wantErr)
			}

			if diff := cmp.Diff(tc.wantNEGName, got); diff != "" {
				t.Errorf("want != got, (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestL4NamerForwardingRulesNumbers verifies the conversion of the FR number for some edge cases
// Other behavior is tested in TestL4Namer
func TestL4NamerForwardingRulesNumbers(t *testing.T) {
	const namespace, name, protocol = "default", "netlb-service", "TCP"
	type netLbNames struct {
		IPv4 string
		IPv6 string
	}

	testCases := []struct {
		frNumber uint
		want     netLbNames
	}{
		{
			frNumber: 0,
			want: netLbNames{
				IPv4: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-0",
				IPv6: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-0-ipv6",
			},
		},
		{
			frNumber: 9,
			want: netLbNames{
				IPv4: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-9",
				IPv6: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-9-ipv6",
			},
		},
		{
			frNumber: 10,
			want: netLbNames{
				IPv4: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-a",
				IPv6: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-a-ipv6",
			},
		},
		{
			frNumber: 35,
			want: netLbNames{
				IPv4: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-z",
				IPv6: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-z-ipv6",
			},
		},
		{
			frNumber: 36,
			want: netLbNames{
				IPv4: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-10",
				IPv6: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-10-ipv6",
			},
		},
		{
			frNumber: 1000,
			want: netLbNames{
				IPv4: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-rs",
				IPv6: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-rs-ipv6",
			},
		},
		{
			frNumber: 13108,
			want: netLbNames{
				IPv4: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-a44",
				IPv6: "k8s2-tcp-7kpbhpki-default-netlb-service-y6efeqo7-a44-ipv6",
			},
		},
	}

	namer := NewL4Namer(kubeSystemUID, nil)
	for _, tC := range testCases {
		tC := tC
		t.Run(fmt.Sprint(tC.frNumber), func(t *testing.T) {
			t.Parallel()

			// Act
			got := netLbNames{
				IPv4: namer.L4NetLBForwardingRule(namespace, name, protocol, tC.frNumber),
				IPv6: namer.L4NetLBIPv6ForwardingRule(namespace, name, protocol, tC.frNumber),
			}

			// Assert
			if diff := cmp.Diff(tC.want, got); diff != "" {
				t.Errorf("want != got, (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestIPv6HcFirewallCollisions verifies that long IPv6 health check firewall names do not
// collide for long service names/namespaces that have a common prefix with different endings.
// The truncated name appends "-fw-ipv6" by trimming the end of the L4Backend name, which for
// long names erases the whole 8 character hash, so such services share one firewall rule. The
// long name always keeps the hash and the suffix.
func TestIPv6HcFirewallCollisions(t *testing.T) {
	t.Parallel()
	type names struct {
		Firewall     string
		FirewallIPv6 string
		FirewallHc   string
		// The most problematic: the truncated name loses the hash for long names.
		FirewallHcIPv6 string
		// Always keeps the hash, never collides.
		FirewallHcIPv6Long string
		// Without an issue, as they always keep the hash (L4FirewallV21)
		FirewallDeny     string
		FirewallDenyIPv6 string
	}

	commonPrefixedName := "k8s2-7kpbhpki-defa-extremely-long-name-that-has-a-diff-" // defa is taken from namespace "default"
	collidedFirewallIPv6HcName := commonPrefixedName + "-fw-ipv6"

	testCases := []struct {
		name string
		want names
	}{
		{
			name: "extremely-long-name-that-has-a-different-ending-that-gets-truncated",
			want: names{
				Firewall:           commonPrefixedName + "rhlqlhck",
				FirewallIPv6:       commonPrefixedName + "rhl-ipv6",
				FirewallHc:         commonPrefixedName + "rhlql-fw",
				FirewallHcIPv6:     collidedFirewallIPv6HcName, // the truncated name is shared between services
				FirewallHcIPv6Long: "k8s2-7kpbhpki-def-extremely-long-name-that-has-rhlqlhck-fw-ipv6",
				FirewallDeny:       "k8s2-7kpbhpki-defa-extremely-long-name-that-has-a-rhlqlhck-deny",
				FirewallDenyIPv6:   "k8s2-7kpbhpki-def-extremely-long-name-that-h-rhlqlhck-deny-ipv6",
			},
		},
		{
			name: "extremely-long-name-that-has-a-different-ending-that-gets-shortened",
			want: names{
				// hash is different from above
				Firewall:           commonPrefixedName + "eq7vnxfg",
				FirewallIPv6:       commonPrefixedName + "eq7-ipv6",
				FirewallHc:         commonPrefixedName + "eq7vn-fw",
				FirewallHcIPv6:     collidedFirewallIPv6HcName, // the truncated name is shared between services
				FirewallHcIPv6Long: "k8s2-7kpbhpki-def-extremely-long-name-that-has-eq7vnxfg-fw-ipv6",
				FirewallDeny:       "k8s2-7kpbhpki-defa-extremely-long-name-that-has-a-eq7vnxfg-deny",
				FirewallDenyIPv6:   "k8s2-7kpbhpki-def-extremely-long-name-that-h-eq7vnxfg-deny-ipv6",
			},
		},
		{
			name: "extremely-long-name-that-has-a-different-ending-that-gets-shortened-but-given-the-length-difference-it-doesnt-collide",
			want: names{
				// Compared to above, the namespace is cut to be shorter, so instead of "defa" we have "def"
				Firewall:           "k8s2-7kpbhpki-def-extremely-long-name-that-has-a-diffe-l0u4pfl8",
				FirewallIPv6:       "k8s2-7kpbhpki-def-extremely-long-name-that-has-a-diffe-l0u-ipv6",
				FirewallHc:         "k8s2-7kpbhpki-def-extremely-long-name-that-has-a-diffe-l0u4p-fw",
				FirewallHcIPv6:     "k8s2-7kpbhpki-def-extremely-long-name-that-has-a-diffe--fw-ipv6",
				FirewallHcIPv6Long: "k8s2-7kpbhpki-de-extremely-long-name-that-has--l0u4pfl8-fw-ipv6",
				FirewallDeny:       "k8s2-7kpbhpki-de-extremely-long-name-that-has-a-d-l0u4pfl8-deny",
				FirewallDenyIPv6:   "k8s2-7kpbhpki-de-extremely-long-name-that-ha-l0u4pfl8-deny-ipv6",
			},
		},
	}

	namespace := "default"
	namer := NewL4Namer(kubeSystemUID, nil)

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := names{
				Firewall:           namer.L4Firewall(namespace, tc.name),
				FirewallIPv6:       namer.L4IPv6Firewall(namespace, tc.name),
				FirewallHc:         namer.L4HealthCheckFirewall(namespace, tc.name, false),
				FirewallHcIPv6:     namer.L4IPv6HealthCheckFirewall(namespace, tc.name, false),
				FirewallHcIPv6Long: namer.L4IPv6HealthCheckFirewallLong(namespace, tc.name, false),
				FirewallDeny:       namer.L4FirewallDeny(namespace, tc.name),
				FirewallDenyIPv6:   namer.L4IPv6FirewallDeny(namespace, tc.name),
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("want != got, (-want, +got):\n%s", diff)
			}
		})
	}
}

// TestIPv6HcFirewallLongNameEqualsTruncatedBelow32Chars verifies that the long IPv6
// health check firewall name equals the truncated one exactly when
// len(namespace)+len(name) < 32, so Services with shorter names need no migration.
func TestIPv6HcFirewallLongNameEqualsTruncatedBelow32Chars(t *testing.T) {
	t.Parallel()
	namer := NewL4Namer(kubeSystemUID, nil)

	for _, tc := range []struct {
		desc            string
		namespace, name string
		wantEqual       bool
	}{
		{desc: "short name", namespace: "default", name: "svc", wantEqual: true},
		{desc: "31 characters", namespace: "kube-system", name: "a-twenty-char-name-x", wantEqual: true},
		{desc: "31 characters, longer namespace part", namespace: "0123456789", name: "012345678901234567890", wantEqual: true},
		{desc: "32 characters", namespace: "kube-system", name: "a-twenty-one-char-nam", wantEqual: false},
		{desc: "32 characters, longer namespace part", namespace: "0123456789", name: "0123456789012345678901", wantEqual: false},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			long := namer.L4IPv6HealthCheckFirewallLong(tc.namespace, tc.name, false)
			truncated := namer.L4IPv6HealthCheckFirewall(tc.namespace, tc.name, false)
			if gotEqual := long == truncated; gotEqual != tc.wantEqual {
				t.Errorf("L4IPv6HealthCheckFirewallLong(%q, %q) = %q, L4IPv6HealthCheckFirewall() = %q: equal = %t, want %t", tc.namespace, tc.name, long, truncated, gotEqual, tc.wantEqual)
			}
		})
	}
}

func TestL4NamerNetLBPrimaryForwardingRuleMatchesLegacy(t *testing.T) {
	t.Parallel()
	namer := NewL4Namer(kubeSystemUID, nil)

	for _, uid := range []string{
		"12345678-1234-1234-1234-1234567890ab",
		"short-uid",
		"",
		strings.Repeat("x", 64),
	} {
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid)}}
		want := cloudprovider.DefaultLoadBalancerName(svc)
		got := namer.L4NetLBPrimaryForwardingRule(uid)
		if got != want {
			t.Errorf("L4NetLBPrimaryForwardingRule(%q) = %q, want %q", uid, got, want)
		}
	}
}
