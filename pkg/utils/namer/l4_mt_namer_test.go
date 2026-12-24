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
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	providerconfig "k8s.io/ingress-gce/pkg/apis/providerconfig/v1"
	"k8s.io/ingress-gce/pkg/utils/common"
	"k8s.io/klog/v2"
)

func TestIsSupervisor(t *testing.T) {
	testCases := []struct {
		desc string
		pc   *providerconfig.ProviderConfig
		want bool
	}{
		{
			desc: "nil ProviderConfig",
			pc:   nil,
			want: false,
		},
		{
			desc: "no labels",
			pc:   &providerconfig.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: "t1-tenant"}},
			want: false,
		},
		{
			desc: "tenant access level",
			pc: &providerconfig.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "t1-tenant",
					Labels: map[string]string{AccessLevelLabel: "tenant"},
				},
			},
			want: false,
		},
		{
			desc: "supervisor access level",
			pc: &providerconfig.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "s12345",
					Labels: map[string]string{AccessLevelLabel: SupervisorAccessLevel},
				},
			},
			want: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := IsSupervisor(tc.pc); got != tc.want {
				t.Errorf("IsSupervisor() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveTenantUID(t *testing.T) {
	const clusterUID = "cluster-kube-system-uid-1234"
	testCases := []struct {
		desc          string
		pc            *providerconfig.ProviderConfig
		kubeSystemUID string
		wantUID       string
		wantErr       bool
	}{
		{
			desc:          "nil ProviderConfig returns error",
			pc:            nil,
			kubeSystemUID: clusterUID,
			wantErr:       true,
		},
		{
			desc: "tenant with PrincipalInfo.ID uses tenant ID",
			pc: &providerconfig.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "t123-tenant-a",
					Labels: map[string]string{AccessLevelLabel: "tenant"},
				},
				Spec: providerconfig.ProviderConfigSpec{
					PrincipalInfo: &providerconfig.PrincipalInfo{ID: "tenant-uid-a"},
				},
			},
			kubeSystemUID: clusterUID,
			wantUID:       "tenant-uid-a",
		},
		{
			desc: "supervisor with PrincipalInfo.ID uses explicit ID",
			pc: &providerconfig.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "s12345",
					Labels: map[string]string{AccessLevelLabel: SupervisorAccessLevel},
				},
				Spec: providerconfig.ProviderConfigSpec{
					PrincipalInfo: &providerconfig.PrincipalInfo{ID: "supervisor-cluster-hash"},
				},
			},
			kubeSystemUID: clusterUID,
			wantUID:       "supervisor-cluster-hash",
		},
		{
			desc: "supervisor with nil PrincipalInfo falls back to kubeSystemUID",
			pc: &providerconfig.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "s12345",
					Labels: map[string]string{AccessLevelLabel: SupervisorAccessLevel},
				},
			},
			kubeSystemUID: clusterUID,
			wantUID:       clusterUID,
		},
		{
			desc: "supervisor with empty PrincipalInfo.ID falls back to kubeSystemUID",
			pc: &providerconfig.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "s12345",
					Labels: map[string]string{AccessLevelLabel: SupervisorAccessLevel},
				},
				Spec: providerconfig.ProviderConfigSpec{
					PrincipalInfo: &providerconfig.PrincipalInfo{ID: ""},
				},
			},
			kubeSystemUID: clusterUID,
			wantUID:       clusterUID,
		},
		{
			desc: "supervisor with missing PrincipalInfo.ID and empty kubeSystemUID returns error",
			pc: &providerconfig.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "s12345",
					Labels: map[string]string{AccessLevelLabel: SupervisorAccessLevel},
				},
			},
			kubeSystemUID: "",
			wantErr:       true,
		},
		{
			desc: "non-supervisor with nil PrincipalInfo returns error instead of inheriting cluster UID",
			pc: &providerconfig.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "t123-malformed",
					Labels: map[string]string{AccessLevelLabel: "tenant"},
				},
			},
			kubeSystemUID: clusterUID,
			wantErr:       true,
		},
		{
			desc: "unlabeled ProviderConfig with empty PrincipalInfo.ID returns error",
			pc: &providerconfig.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "t123-unlabeled"},
				Spec: providerconfig.ProviderConfigSpec{
					PrincipalInfo: &providerconfig.PrincipalInfo{ID: ""},
				},
			},
			kubeSystemUID: clusterUID,
			wantErr:       true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			got, err := ResolveTenantUID(tc.pc, tc.kubeSystemUID)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ResolveTenantUID() = (%q, nil), want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveTenantUID() returned unexpected error: %v", err)
			}
			if got != tc.wantUID {
				t.Errorf("ResolveTenantUID() = %q, want %q", got, tc.wantUID)
			}
		})
	}
}

func TestL4MTNamer(t *testing.T) {
	const (
		tenantRawUID = "tenant-a-principal-uid-1234"
		frNum        = uint(10) // base36: "a"
	)
	hashedUID := common.ContentHash(tenantRawUID, clusterUIDLength)
	clusterNamer := NewNamer("cluster-uid", "cluster-fw", klog.TODO())
	mtNamer := NewL4MTNamer(tenantRawUID, clusterNamer, klog.TODO())

	longNS := "012345678901234567890123456789012345678901234567890123456789abc"
	longSvc := "012345678901234567890123456789012345678901234567890123456789pqr"

	type allNames struct {
		Backend       string
		NonDefaultNEG string
		Firewall      string
		FirewallV21   string
		FirewallDeny  string
		IPv6Firewall  string
		IPv6FWDeny    string
		FR            string
		NetLBFR       string
		HC            string
		HCFW          string
		IPv6FR        string
		NetLBIPv6FR   string
		IPv6HCFW      string
		IPv6HCFWLong  string
	}

	computeAll := func(ns, name, subnet, proto string, sharedHC bool, num uint) allNames {
		nonDefNEG, err := mtNamer.NonDefaultSubnetNEG(ns, name, subnet, 0)
		if err != nil {
			t.Fatalf("NonDefaultSubnetNEG() unexpected error: %v", err)
		}
		return allNames{
			Backend:       mtNamer.L4Backend(ns, name),
			NonDefaultNEG: nonDefNEG,
			Firewall:      mtNamer.L4Firewall(ns, name),
			FirewallV21:   mtNamer.L4FirewallV21(ns, name, "custom"),
			FirewallDeny:  mtNamer.L4FirewallDeny(ns, name),
			IPv6Firewall:  mtNamer.L4IPv6Firewall(ns, name),
			IPv6FWDeny:    mtNamer.L4IPv6FirewallDeny(ns, name),
			FR:            mtNamer.L4ForwardingRule(ns, name, proto),
			NetLBFR:       mtNamer.L4NetLBForwardingRule(ns, name, proto, num),
			HC:            mtNamer.L4HealthCheck(ns, name, sharedHC),
			HCFW:          mtNamer.L4HealthCheckFirewall(ns, name, sharedHC),
			IPv6FR:        mtNamer.L4IPv6ForwardingRule(ns, name, proto),
			NetLBIPv6FR:   mtNamer.L4NetLBIPv6ForwardingRule(ns, name, proto, num),
			IPv6HCFW:      mtNamer.L4IPv6HealthCheckFirewall(ns, name, sharedHC),
			IPv6HCFWLong:  mtNamer.L4IPv6HealthCheckFirewallLong(ns, name, sharedHC),
		}
	}

	shortHash := mtNamer.getServiceHash("namespace", "name")
	longHash := mtNamer.getServiceHash(longNS, longSvc)
	subHash := subnetHash("subnet")

	testCases := []struct {
		desc         string
		namespace    string
		name         string
		subnet       string
		proto        string
		sharedHC     bool
		num          uint
		expectedHash string
		want         allNames
	}{
		{
			desc:         "short names, dedicated HC, TCP",
			namespace:    "namespace",
			name:         "name",
			subnet:       "subnet",
			proto:        "TCP",
			sharedHC:     false,
			num:          frNum,
			expectedHash: shortHash,
			want: allNames{
				Backend:       fmt.Sprintf("gk3-mt1-%s-namespace-name-%s", hashedUID, shortHash),
				NonDefaultNEG: fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-%s", hashedUID, subHash, shortHash),
				Firewall:      fmt.Sprintf("gk3-mt1-%s-namespace-name-%s", hashedUID, shortHash),
				FirewallV21:   fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-custom", hashedUID, shortHash),
				FirewallDeny:  fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-deny", hashedUID, shortHash),
				IPv6Firewall:  fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-ipv6", hashedUID, shortHash),
				IPv6FWDeny:    fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-deny-ipv6", hashedUID, shortHash),
				FR:            fmt.Sprintf("gk3-mt1-%s-tcp-namespace-name-%s", hashedUID, shortHash),
				NetLBFR:       fmt.Sprintf("gk3-mt1-%s-tcp-namespace-name-%s-a", hashedUID, shortHash),
				HC:            fmt.Sprintf("gk3-mt1-%s-namespace-name-%s", hashedUID, shortHash),
				HCFW:          fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-fw", hashedUID, shortHash),
				IPv6FR:        fmt.Sprintf("gk3-mt1-%s-tcp-namespace-name-%s-ipv6", hashedUID, shortHash),
				NetLBIPv6FR:   fmt.Sprintf("gk3-mt1-%s-tcp-namespace-name-%s-a-ipv6", hashedUID, shortHash),
				IPv6HCFW:      fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-fw-ipv6", hashedUID, shortHash),
				IPv6HCFWLong:  fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-fw-ipv6", hashedUID, shortHash),
			},
		},
		{
			desc:         "short names, shared HC, L3_DEFAULT normalized to l3",
			namespace:    "namespace",
			name:         "name",
			subnet:       "subnet",
			proto:        "L3_DEFAULT",
			sharedHC:     true,
			num:          0,
			expectedHash: shortHash,
			want: allNames{
				Backend:       fmt.Sprintf("gk3-mt1-%s-namespace-name-%s", hashedUID, shortHash),
				NonDefaultNEG: fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-%s", hashedUID, subHash, shortHash),
				Firewall:      fmt.Sprintf("gk3-mt1-%s-namespace-name-%s", hashedUID, shortHash),
				FirewallV21:   fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-custom", hashedUID, shortHash),
				FirewallDeny:  fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-deny", hashedUID, shortHash),
				IPv6Firewall:  fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-ipv6", hashedUID, shortHash),
				IPv6FWDeny:    fmt.Sprintf("gk3-mt1-%s-namespace-name-%s-deny-ipv6", hashedUID, shortHash),
				FR:            fmt.Sprintf("gk3-mt1-%s-l3-namespace-name-%s", hashedUID, shortHash),
				NetLBFR:       fmt.Sprintf("gk3-mt1-%s-l3-namespace-name-%s-0", hashedUID, shortHash),
				HC:            fmt.Sprintf("gk3-mt1-%s-l4-shared-hc", hashedUID),
				HCFW:          fmt.Sprintf("gk3-mt1-%s-l4-shared-hc-fw", hashedUID),
				IPv6FR:        fmt.Sprintf("gk3-mt1-%s-l3-namespace-name-%s-ipv6", hashedUID, shortHash),
				NetLBIPv6FR:   fmt.Sprintf("gk3-mt1-%s-l3-namespace-name-%s-0-ipv6", hashedUID, shortHash),
				IPv6HCFW:      fmt.Sprintf("gk3-mt1-%s-l4-shared-hc-fw-ipv6", hashedUID),
				IPv6HCFWLong:  fmt.Sprintf("gk3-mt1-%s-l4-shared-hc-fw-ipv6", hashedUID),
			},
		},
		{
			desc:         "long names, dedicated HC, UDP - max 63 chars and full 8-char hash preserved",
			namespace:    longNS,
			name:         longSvc,
			subnet:       "subnet",
			proto:        "UDP",
			sharedHC:     false,
			num:          frNum,
			expectedHash: longHash,
			want: allNames{
				// Max ns+name budgets from Appendix I:
				// Backend/FW/HC: 36 -> 18+18
				Backend: fmt.Sprintf("gk3-mt1-%s-%s-%s-%s", hashedUID, longNS[:18], longSvc[:18], longHash),
				// NonDefaultNEG: 29 -> 15+14
				NonDefaultNEG: fmt.Sprintf("gk3-mt1-%s-%s-%s-%s-%s", hashedUID, longNS[:15], longSvc[:14], subHash, longHash),
				Firewall:      fmt.Sprintf("gk3-mt1-%s-%s-%s-%s", hashedUID, longNS[:18], longSvc[:18], longHash),
				// FirewallV21("custom", len 6): 35-6 = 29 -> 15+14
				FirewallV21: fmt.Sprintf("gk3-mt1-%s-%s-%s-%s-custom", hashedUID, longNS[:15], longSvc[:14], longHash),
				// FirewallDeny: 31 -> 16+15
				FirewallDeny: fmt.Sprintf("gk3-mt1-%s-%s-%s-%s-deny", hashedUID, longNS[:16], longSvc[:15], longHash),
				// IPv6Firewall: 31 -> 16+15
				IPv6Firewall: fmt.Sprintf("gk3-mt1-%s-%s-%s-%s-ipv6", hashedUID, longNS[:16], longSvc[:15], longHash),
				// IPv6FWDeny: 26 -> 13+13
				IPv6FWDeny: fmt.Sprintf("gk3-mt1-%s-%s-%s-%s-deny-ipv6", hashedUID, longNS[:13], longSvc[:13], longHash),
				// FR (udp, len 3): 35-3 = 32 -> 16+16
				FR: fmt.Sprintf("gk3-mt1-%s-udp-%s-%s-%s", hashedUID, longNS[:16], longSvc[:16], longHash),
				// NetLBFR (udp, "a"): 34-3-1 = 30 -> 15+15
				NetLBFR: fmt.Sprintf("gk3-mt1-%s-udp-%s-%s-%s-a", hashedUID, longNS[:15], longSvc[:15], longHash),
				HC:      fmt.Sprintf("gk3-mt1-%s-%s-%s-%s", hashedUID, longNS[:18], longSvc[:18], longHash),
				// HCFW: 33 -> 17+16
				HCFW: fmt.Sprintf("gk3-mt1-%s-%s-%s-%s-fw", hashedUID, longNS[:17], longSvc[:16], longHash),
				// IPv6FR (udp): 30-3 = 27 -> 14+13
				IPv6FR: fmt.Sprintf("gk3-mt1-%s-udp-%s-%s-%s-ipv6", hashedUID, longNS[:14], longSvc[:13], longHash),
				// NetLBIPv6FR (udp, "a-ipv6" len 6): 34-3-6 = 25 -> 13+12
				NetLBIPv6FR: fmt.Sprintf("gk3-mt1-%s-udp-%s-%s-%s-a-ipv6", hashedUID, longNS[:13], longSvc[:12], longHash),
				// IPv6HCFW (dedicated): 28 -> 14+14
				IPv6HCFW:     fmt.Sprintf("gk3-mt1-%s-%s-%s-%s-fw-ipv6", hashedUID, longNS[:14], longSvc[:14], longHash),
				IPv6HCFWLong: fmt.Sprintf("gk3-mt1-%s-%s-%s-%s-fw-ipv6", hashedUID, longNS[:14], longSvc[:14], longHash),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			got := computeAll(tc.namespace, tc.name, tc.subnet, tc.proto, tc.sharedHC, tc.num)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("L4MTNamer mismatch (-want +got):\n%s", diff)
			}

			// Verify GCE 63-char limit, regex validity, and prefix across every generated name.
			all := map[string]string{
				"L4Backend":                     got.Backend,
				"NonDefaultSubnetNEG":           got.NonDefaultNEG,
				"L4Firewall":                    got.Firewall,
				"L4FirewallV21":                 got.FirewallV21,
				"L4FirewallDeny":                got.FirewallDeny,
				"L4IPv6Firewall":                got.IPv6Firewall,
				"L4IPv6FirewallDeny":            got.IPv6FWDeny,
				"L4ForwardingRule":              got.FR,
				"L4NetLBForwardingRule":         got.NetLBFR,
				"L4HealthCheck":                 got.HC,
				"L4HealthCheckFirewall":         got.HCFW,
				"L4IPv6ForwardingRule":          got.IPv6FR,
				"L4NetLBIPv6ForwardingRule":     got.NetLBIPv6FR,
				"L4IPv6HealthCheckFirewall":     got.IPv6HCFW,
				"L4IPv6HealthCheckFirewallLong": got.IPv6HCFWLong,
			}
			for method, resName := range all {
				if len(resName) > maxResourceNameLength {
					t.Errorf("%s(%q) length = %d, exceeds max %d", method, resName, len(resName), maxResourceNameLength)
				}
				if !isValidGCEResourceName(resName) {
					t.Errorf("%s(%q) is not a valid GCE resource name", method, resName)
				}
				if !strings.HasPrefix(resName, "gk3-mt1-"+hashedUID+"-") {
					t.Errorf("%s(%q) does not start with gk3-mt1-%s-", method, resName, hashedUID)
				}
			}

			// Dedicated resources must always preserve the full 8-char hash.
			if !tc.sharedHC {
				for method, resName := range all {
					if !strings.Contains(resName, tc.expectedHash) {
						t.Errorf("%s(%q) lost 8-char hash %q", method, resName, tc.expectedHash)
					}
				}
			}
		})
	}
}

func TestL4MTNamerNonDefaultSubnetCustomNEG(t *testing.T) {
	mtNamer := NewL4MTNamer("tenant-custom", nil, klog.TODO())

	got, err := mtNamer.NonDefaultSubnetCustomNEG("my-custom-neg", "subnet-a")
	if err != nil {
		t.Fatalf("NonDefaultSubnetCustomNEG() unexpected error: %v", err)
	}
	want := fmt.Sprintf("my-custom-neg-%s", subnetHash("subnet-a"))
	if got != want {
		t.Errorf("NonDefaultSubnetCustomNEG() = %q, want %q", got, want)
	}

	tooLong := strings.Repeat("a", MaxDefaultSubnetNegNameLength+1)
	if _, err := mtNamer.NonDefaultSubnetCustomNEG(tooLong, "subnet-a"); err != ErrCustomNEGNameTooLong {
		t.Errorf("NonDefaultSubnetCustomNEG(tooLong) error = %v, want %v", err, ErrCustomNEGNameTooLong)
	}
}

func TestL4MTNamerIsNEG(t *testing.T) {
	namerA := NewL4MTNamer("tenant-a", nil, klog.TODO())
	namerB := NewL4MTNamer("tenant-b", nil, klog.TODO())
	legacyNamer := NewL4Namer("cluster-uid", NewNamer("cluster-uid", "fw", klog.TODO()))

	negA := namerA.L4Backend("default", "svc")
	negB := namerB.L4Backend("default", "svc")
	negLegacy := legacyNamer.L4Backend("default", "svc")

	if !namerA.IsNEG(negA) {
		t.Errorf("namerA.IsNEG(%q) = false, want true", negA)
	}
	if namerA.IsNEG(negB) {
		t.Errorf("namerA.IsNEG(%q) = true, want false (belongs to tenant B)", negB)
	}
	if namerA.IsNEG(negLegacy) {
		t.Errorf("namerA.IsNEG(%q) = true, want false (legacy k8s2 namer)", negLegacy)
	}
}

func TestL4MTNamerCrossTenantNoCollision(t *testing.T) {
	namerA := NewL4MTNamer("tenant-alpha-111", nil, klog.TODO())
	namerB := NewL4MTNamer("tenant-beta-222", nil, klog.TODO())

	longNS := strings.Repeat("a", 50)
	longSvc := strings.Repeat("b", 50)

	pairs := []struct {
		desc   string
		ns     string
		svc    string
		subnet string
		proto  string
	}{
		{"short", "default", "web", "sub-1", "TCP"},
		{"long", longNS, longSvc, "sub-1", "UDP"},
	}

	for _, p := range pairs {
		t.Run(p.desc, func(t *testing.T) {
			negA, _ := namerA.NonDefaultSubnetNEG(p.ns, p.svc, p.subnet, 0)
			negB, _ := namerB.NonDefaultSubnetNEG(p.ns, p.svc, p.subnet, 0)

			checks := []struct {
				method string
				a, b   string
			}{
				{"L4Backend", namerA.L4Backend(p.ns, p.svc), namerB.L4Backend(p.ns, p.svc)},
				{"NonDefaultSubnetNEG", negA, negB},
				{"L4Firewall", namerA.L4Firewall(p.ns, p.svc), namerB.L4Firewall(p.ns, p.svc)},
				{"L4FirewallDeny", namerA.L4FirewallDeny(p.ns, p.svc), namerB.L4FirewallDeny(p.ns, p.svc)},
				{"L4IPv6Firewall", namerA.L4IPv6Firewall(p.ns, p.svc), namerB.L4IPv6Firewall(p.ns, p.svc)},
				{"L4IPv6FirewallDeny", namerA.L4IPv6FirewallDeny(p.ns, p.svc), namerB.L4IPv6FirewallDeny(p.ns, p.svc)},
				{"L4ForwardingRule", namerA.L4ForwardingRule(p.ns, p.svc, p.proto), namerB.L4ForwardingRule(p.ns, p.svc, p.proto)},
				{"L4NetLBPrimaryForwardingRule", namerA.L4NetLBPrimaryForwardingRule("12345678-1234-1234-1234-1234567890ab"), namerB.L4NetLBPrimaryForwardingRule("12345678-1234-1234-1234-1234567890ab")},
				{"L4NetLBForwardingRule", namerA.L4NetLBForwardingRule(p.ns, p.svc, p.proto, 1), namerB.L4NetLBForwardingRule(p.ns, p.svc, p.proto, 1)},
				{"L4HealthCheck(shared)", namerA.L4HealthCheck(p.ns, p.svc, true), namerB.L4HealthCheck(p.ns, p.svc, true)},
				{"L4HealthCheck(dedicated)", namerA.L4HealthCheck(p.ns, p.svc, false), namerB.L4HealthCheck(p.ns, p.svc, false)},
				{"L4HealthCheckFirewall(shared)", namerA.L4HealthCheckFirewall(p.ns, p.svc, true), namerB.L4HealthCheckFirewall(p.ns, p.svc, true)},
				{"L4HealthCheckFirewall(dedicated)", namerA.L4HealthCheckFirewall(p.ns, p.svc, false), namerB.L4HealthCheckFirewall(p.ns, p.svc, false)},
				{"L4IPv6ForwardingRule", namerA.L4IPv6ForwardingRule(p.ns, p.svc, p.proto), namerB.L4IPv6ForwardingRule(p.ns, p.svc, p.proto)},
				{"L4NetLBIPv6ForwardingRule", namerA.L4NetLBIPv6ForwardingRule(p.ns, p.svc, p.proto, 1), namerB.L4NetLBIPv6ForwardingRule(p.ns, p.svc, p.proto, 1)},
				{"L4IPv6HealthCheckFirewall(shared)", namerA.L4IPv6HealthCheckFirewall(p.ns, p.svc, true), namerB.L4IPv6HealthCheckFirewall(p.ns, p.svc, true)},
				{"L4IPv6HealthCheckFirewall(dedicated)", namerA.L4IPv6HealthCheckFirewall(p.ns, p.svc, false), namerB.L4IPv6HealthCheckFirewall(p.ns, p.svc, false)},
			}

			for _, c := range checks {
				if c.a == c.b {
					t.Errorf("%s collided across tenants: both produced %q", c.method, c.a)
				}
			}
		})
	}
}

func TestL4MTNamerNoCollisionWithLongServiceNames(t *testing.T) {
	mtNamer := NewL4MTNamer("tenant-same", nil, klog.TODO())
	ns := strings.Repeat("n", 60)
	svc1 := strings.Repeat("s", 57) + "abc"
	svc2 := strings.Repeat("s", 57) + "xyz"

	checks := []struct {
		method string
		a, b   string
	}{
		{"L4Backend", mtNamer.L4Backend(ns, svc1), mtNamer.L4Backend(ns, svc2)},
		{"L4FirewallDeny", mtNamer.L4FirewallDeny(ns, svc1), mtNamer.L4FirewallDeny(ns, svc2)},
		{"L4IPv6Firewall", mtNamer.L4IPv6Firewall(ns, svc1), mtNamer.L4IPv6Firewall(ns, svc2)},
		{"L4IPv6FirewallDeny", mtNamer.L4IPv6FirewallDeny(ns, svc1), mtNamer.L4IPv6FirewallDeny(ns, svc2)},
		{"L4ForwardingRule", mtNamer.L4ForwardingRule(ns, svc1, "TCP"), mtNamer.L4ForwardingRule(ns, svc2, "TCP")},
		{"L4NetLBForwardingRule", mtNamer.L4NetLBForwardingRule(ns, svc1, "TCP", 36), mtNamer.L4NetLBForwardingRule(ns, svc2, "TCP", 36)},
		{"L4HealthCheckFirewall", mtNamer.L4HealthCheckFirewall(ns, svc1, false), mtNamer.L4HealthCheckFirewall(ns, svc2, false)},
		{"L4IPv6ForwardingRule", mtNamer.L4IPv6ForwardingRule(ns, svc1, "TCP"), mtNamer.L4IPv6ForwardingRule(ns, svc2, "TCP")},
		{"L4NetLBIPv6ForwardingRule", mtNamer.L4NetLBIPv6ForwardingRule(ns, svc1, "TCP", 36), mtNamer.L4NetLBIPv6ForwardingRule(ns, svc2, "TCP", 36)},
		{"L4IPv6HealthCheckFirewall", mtNamer.L4IPv6HealthCheckFirewall(ns, svc1, false), mtNamer.L4IPv6HealthCheckFirewall(ns, svc2, false)},
	}
	for _, c := range checks {
		if c.a == c.b {
			t.Errorf("%s collided for long service names: %q", c.method, c.a)
		}
		if len(c.a) > maxResourceNameLength || len(c.b) > maxResourceNameLength {
			t.Errorf("%s exceeded 63 chars: len(a)=%d, len(b)=%d", c.method, len(c.a), len(c.b))
		}
	}
}

func TestL4MTNamerSupervisorFallback(t *testing.T) {
	const clusterUID = "kube-system-uid-9999"
	supervisorPC := &providerconfig.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "s12345",
			Labels: map[string]string{AccessLevelLabel: SupervisorAccessLevel},
		},
	}

	uid, err := ResolveTenantUID(supervisorPC, clusterUID)
	if err != nil {
		t.Fatalf("ResolveTenantUID(supervisor) failed: %v", err)
	}
	supNamer := NewL4MTNamer(uid, nil, klog.TODO())
	wantPrefix := "gk3-mt1-" + common.ContentHash(clusterUID, clusterUIDLength) + "-"
	got := supNamer.L4Backend("kube-system", "sup-svc")
	if !strings.HasPrefix(got, wantPrefix) {
		t.Errorf("Supervisor L4Backend() = %q, want prefix %q", got, wantPrefix)
	}
}

func TestL4MTNamerNetLBPrimaryForwardingRule(t *testing.T) {
	const tenantUID = "tenant-uid-12345"
	mtNamer := NewL4MTNamer(tenantUID, nil, klog.TODO())
	hashedTenant := common.ContentHash(tenantUID, clusterUIDLength)

	testCases := []struct {
		desc    string
		svcUID  string
		want    string
		wantLen int
	}{
		{
			desc:    "standard kubernetes UUIDv4",
			svcUID:  "12345678-1234-1234-1234-1234567890ab",
			want:    fmt.Sprintf("gk3-mt1-%s-123456781234123412341234567890ab", hashedTenant),
			wantLen: 49,
		},
		{
			desc:    "uppercase UUID normalized to lowercase",
			svcUID:  "ABCDEF01-2345-6789-ABCD-EF0123456789",
			want:    fmt.Sprintf("gk3-mt1-%s-abcdef0123456789abcdef0123456789", hashedTenant),
			wantLen: 49,
		},
		{
			desc:    "empty UID produces no trailing dash",
			svcUID:  "",
			want:    fmt.Sprintf("gk3-mt1-%s", hashedTenant),
			wantLen: 16,
		},
		{
			desc:    "very long UID capped so -ipv6 suffix fits within 63 chars",
			svcUID:  strings.Repeat("a", 64),
			want:    fmt.Sprintf("gk3-mt1-%s-%s", hashedTenant, strings.Repeat("a", 41)),
			wantLen: 58,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			got := mtNamer.L4NetLBPrimaryForwardingRule(tc.svcUID)
			if got != tc.want {
				t.Errorf("L4NetLBPrimaryForwardingRule(%q) = %q, want %q", tc.svcUID, got, tc.want)
			}
			if len(got) != tc.wantLen {
				t.Errorf("len(%q) = %d, want %d", got, len(got), tc.wantLen)
			}
			ipv6Name := GetSuffixedName(got, "-"+ipv6Suffix)
			if len(ipv6Name) > maxResourceNameLength {
				t.Errorf("IPv6 suffixed name %q exceeds %d chars (len=%d)", ipv6Name, maxResourceNameLength, len(ipv6Name))
			}
			if !strings.HasPrefix(ipv6Name, got+"-") {
				t.Errorf("IPv6 suffixed name %q truncated base name %q", ipv6Name, got)
			}
		})
	}

	// Verify primary NetLB name is distinct from mixed-protocol L4ForwardingRule names.
	primary := mtNamer.L4NetLBPrimaryForwardingRule("12345678-1234-1234-1234-1234567890ab")
	for _, proto := range []string{"tcp", "udp", "l3"} {
		if mixed := mtNamer.L4ForwardingRule("default", "svc", proto); primary == mixed {
			t.Errorf("primary NetLB FR name %q collided with mixed-protocol %s FR %q", primary, proto, mixed)
		}
	}
}
