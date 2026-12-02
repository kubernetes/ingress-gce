package resources

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/mock"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/compute/v1"
	api_v1 "k8s.io/api/core/v1"
	meta_v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/ingress-gce/pkg/flags"
	"k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/l4/healthchecks"
	"k8s.io/ingress-gce/pkg/l4/resources/mixedprotocoltest"
	"k8s.io/ingress-gce/pkg/l4/resources/mixedprotocoltest/mixedprotocolnetlbtest"
	"k8s.io/ingress-gce/pkg/network"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/klog/v2"
)

// TestEnsureMixedNetLB tests transitions between mixed and single protocol ILBs
// Steps:
//  1. Arrange:
//     a) Create existing GCE resources with fakeGCE based on starting state.
//     b) Create L4 struct with mixed protocol feature flag enabled
//  2. Act:
//     a) Run l4.Ensure(service)
//  3. Assert:
//     a) Verify result
//     b) Verify resources from fakeGCE with resources in the end state
//     c) Verify resources from starting state not used in end state are cleaned up
func TestEnsureMixedNetLB(t *testing.T) {
	startState := []struct {
		desc string
		// have
		resources   mixedprotocoltest.GCEResources
		annotations map[string]string
		ingress     []api_v1.LoadBalancerIngress
	}{
		{
			desc: "nothing",
		},
		{
			desc:        "ipv4 tcp",
			resources:   mixedprotocolnetlbtest.TCPResources(),
			annotations: mixedprotocolnetlbtest.AnnotationsTCP(),
			ingress:     mixedprotocolnetlbtest.IPv4Ingress(),
		},
		{
			desc:        "ipv4 udp",
			resources:   mixedprotocolnetlbtest.UDPResources(),
			annotations: mixedprotocolnetlbtest.AnnotationsTCP(),
			ingress:     mixedprotocolnetlbtest.IPv4Ingress(),
		},
		{
			desc:        "ipv4 mixed",
			resources:   mixedprotocolnetlbtest.MixedResourcesSplit(),
			annotations: mixedprotocolnetlbtest.AnnotationsMixedSplit(),
			ingress:     mixedprotocolnetlbtest.IPv4Ingress(),
		},
		{
			desc:        "ipv4 mixed l3",
			resources:   mixedprotocolnetlbtest.MixedResources(),
			annotations: mixedprotocolnetlbtest.AnnotationsMixedSplit(),
			ingress:     mixedprotocolnetlbtest.IPv4Ingress(),
		},
		{
			desc:        "ipv6 tcp",
			resources:   mixedprotocolnetlbtest.IPv6TCPResources(),
			annotations: mixedprotocolnetlbtest.AnnotationsTCPIPv6(),
			ingress:     mixedprotocolnetlbtest.IPv6Ingress(),
		},
		{
			desc:        "ipv6 udp",
			resources:   mixedprotocolnetlbtest.IPv6UDPResources(),
			annotations: mixedprotocolnetlbtest.AnnotationsUDPIPv6(),
			ingress:     mixedprotocolnetlbtest.IPv6Ingress(),
		},
		{
			desc:        "ipv6 mixed",
			resources:   mixedprotocolnetlbtest.IPv6MixedResources(),
			annotations: mixedprotocolnetlbtest.AnnotationsMixedIPv6(),
			ingress:     mixedprotocolnetlbtest.IPv6Ingress(),
		},
		{
			desc:        "dual stack tcp",
			resources:   mixedprotocolnetlbtest.TCPResourcesDualStack(),
			annotations: mixedprotocolnetlbtest.AnnotationsTCPDualStack(),
			ingress:     mixedprotocolnetlbtest.DualStackIngress(),
		},
		{
			desc:        "dual stack udp",
			resources:   mixedprotocolnetlbtest.UDPResourcesDualStack(),
			annotations: mixedprotocolnetlbtest.AnnotationsUDPDualStack(),
			ingress:     mixedprotocolnetlbtest.DualStackIngress(),
		},
		{
			desc:        "dual stack mixed",
			resources:   mixedprotocolnetlbtest.MixedResourcesDualStack(),
			annotations: mixedprotocolnetlbtest.AnnotationsMixedDualStack(),
			ingress:     mixedprotocolnetlbtest.DualStackIngress(),
		},
	}

	endState := []struct {
		desc string
		// have
		spec  api_v1.ServiceSpec
		useL3 bool
		// want
		resources   mixedprotocoltest.GCEResources
		annotations map[string]string
	}{
		{
			desc:        "ipv4 tcp",
			spec:        mixedprotocoltest.SpecIPv4([]int32{80, 443}, nil),
			annotations: mixedprotocolnetlbtest.AnnotationsTCP(),
			resources:   mixedprotocolnetlbtest.TCPResources(),
		},
		{
			desc:        "ipv4 udp",
			spec:        mixedprotocoltest.SpecIPv4(nil, []int32{53}),
			annotations: mixedprotocolnetlbtest.AnnotationsUDP(),
			resources:   mixedprotocolnetlbtest.UDPResources(),
		},
		{
			desc:        "ipv4 mixed",
			spec:        mixedprotocoltest.SpecIPv4([]int32{80, 443}, []int32{53}),
			annotations: mixedprotocolnetlbtest.AnnotationsMixedSplit(),
			resources:   mixedprotocolnetlbtest.MixedResourcesSplit(),
		},
		// Test cases below have L3 flag enabled
		{
			desc:        "ipv4 tcp l3",
			spec:        mixedprotocoltest.SpecIPv4([]int32{80, 443}, nil),
			annotations: mixedprotocolnetlbtest.AnnotationsTCP(),
			resources:   mixedprotocolnetlbtest.TCPResources(),
			useL3:       true,
		},
		{
			desc:        "ipv4 udp l3",
			spec:        mixedprotocoltest.SpecIPv4(nil, []int32{53}),
			annotations: mixedprotocolnetlbtest.AnnotationsUDP(),
			resources:   mixedprotocolnetlbtest.UDPResources(),
			useL3:       true,
		},
		{
			desc:        "ipv4 mixed l3",
			spec:        mixedprotocoltest.SpecIPv4([]int32{80, 443}, []int32{53}),
			annotations: mixedprotocolnetlbtest.AnnotationsMixed(),
			resources:   mixedprotocolnetlbtest.MixedResources(),
			useL3:       true,
		},
		{
			desc:        "ipv6 tcp",
			spec:        mixedprotocoltest.SpecIPv6([]int32{80, 443}, nil),
			annotations: mixedprotocolnetlbtest.AnnotationsTCPIPv6(),
			resources:   mixedprotocolnetlbtest.IPv6TCPResources(),
			useL3:       true,
		},
		{
			desc:        "ipv6 udp",
			spec:        mixedprotocoltest.SpecIPv6(nil, []int32{53}),
			resources:   mixedprotocolnetlbtest.IPv6UDPResources(),
			annotations: mixedprotocolnetlbtest.AnnotationsUDPIPv6(),
			useL3:       true,
		},
		{
			desc:        "ipv6 mixed",
			spec:        mixedprotocoltest.SpecIPv6([]int32{80, 443}, []int32{53}),
			annotations: mixedprotocolnetlbtest.AnnotationsMixedIPv6(),
			resources:   mixedprotocolnetlbtest.IPv6MixedResources(),
			useL3:       true,
		},
		{
			desc:        "dual stack tcp",
			spec:        mixedprotocoltest.SpecDualStack([]int32{80, 443}, nil),
			annotations: mixedprotocolnetlbtest.AnnotationsTCPDualStack(),
			resources:   mixedprotocolnetlbtest.TCPResourcesDualStack(),
			useL3:       true,
		},
		{
			desc:        "dual stack udp",
			spec:        mixedprotocoltest.SpecDualStack(nil, []int32{53}),
			annotations: mixedprotocolnetlbtest.AnnotationsUDPDualStack(),
			resources:   mixedprotocolnetlbtest.UDPResourcesDualStack(),
			useL3:       true,
		},
		{
			desc:        "dual stack mixed",
			spec:        mixedprotocoltest.SpecDualStack([]int32{80, 443}, []int32{53}),
			annotations: mixedprotocolnetlbtest.AnnotationsMixedDualStack(),
			resources:   mixedprotocolnetlbtest.MixedResourcesDualStack(),
			useL3:       true,
		},
	}

	// this flag is for single protocol only, mixed protocol use DiscretePortForwarding by default
	flags.F.EnableDiscretePortForwarding = true
	for _, s := range startState {
		for _, e := range endState {
			desc := s.desc + " -> " + e.desc
			s, e := s, e
			t.Run(desc, func(t *testing.T) {
				t.Parallel()
				svc := &api_v1.Service{
					ObjectMeta: meta_v1.ObjectMeta{
						UID:         mixedprotocoltest.TestUID,
						Name:        mixedprotocoltest.TestName,
						Namespace:   mixedprotocoltest.TestNamespace,
						Annotations: s.annotations,
					},
					Spec: e.spec,
					Status: api_v1.ServiceStatus{
						LoadBalancer: api_v1.LoadBalancerStatus{
							Ingress: s.ingress,
						},
					},
				}
				l4netlb, fakeGCE := arrangeNetLB(t, s.resources, svc, e.useL3)

				result := l4netlb.EnsureFrontend([]string{mixedprotocoltest.TestNode}, svc, time.Now())

				wantResult := &L4NetLBSyncResult{
					Annotations: e.annotations,
					SyncType:    "create",
				}
				if s.resources.BackendService != nil {
					wantResult.SyncType = "update"
				}

				assertNetLBResult(t, result, wantResult)
				assertResources(t, fakeGCE, e.resources, s.resources)
			})
		}
	}
}

func assertNetLBResult(t *testing.T, got, want *L4NetLBSyncResult) {
	t.Helper()

	if got.Error != want.Error {
		t.Errorf("got.Error != want.Error: got %v, want %v", got.Error, want.Error)
	}
	if got.SyncType != want.SyncType {
		t.Errorf("got.SyncType != want.SyncType: got %v, want %v", got.SyncType, want.SyncType)
	}

	if diff := cmp.Diff(got.Annotations, want.Annotations); diff != "" {
		t.Errorf("got.Annotations != want.Annotations: (-got +want):\n%s", diff)
	}
}

func arrangeNetLB(t *testing.T, existing mixedprotocoltest.GCEResources, svc *api_v1.Service, useL3 bool) (*L4NetLB, *gce.Cloud) {
	t.Helper()
	vals := gce.DefaultTestClusterValues()
	fakeGCE := gce.NewFakeGCECloud(vals)

	// Update hooks to be able to perform updates
	mockGCE := fakeGCE.Compute().(*cloud.MockGCE)
	mockGCE.MockRegionBackendServices.UpdateHook = mock.UpdateRegionBackendServiceHook
	mockGCE.MockRegionBackendServices.PatchHook = mock.UpdateRegionBackendServiceHook
	mockGCE.MockFirewalls.UpdateHook = mock.UpdateFirewallHook
	mockGCE.MockFirewalls.PatchHook = mock.UpdateFirewallHook

	namer := namer.NewL4Namer(kubeSystemUID, nil)
	params := &L4NetLBParams{
		Service:                      svc,
		Cloud:                        fakeGCE,
		Namer:                        namer,
		Recorder:                     &record.FakeRecorder{},
		NetworkResolver:              network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
		EnableMixedProtocol:          true,
		UseL3DefaultForMixedProtocol: useL3,
		DualStackEnabled:             true,
	}
	l4NetLB := NewL4NetLB(params, klog.TODO())
	l4NetLB.healthChecks = healthchecks.Fake(fakeGCE, params.Recorder)

	if err := fakeGCE.InsertInstance(vals.ProjectID, vals.ZoneName, &compute.Instance{
		Name: mixedprotocoltest.TestNode,
		Tags: &compute.Tags{Items: []string{mixedprotocoltest.TestNode}},
	}); err != nil {
		t.Errorf("fakeGCE.InsertInstance() returned error %v", err)
	}

	dualStackSubnetwork := &compute.Subnetwork{
		StackType:      "IPV4_IPV6",
		Ipv6AccessType: "EXTERNAL",
	}
	if err := fakeGCE.Compute().Subnetworks().Insert(context.TODO(), meta.RegionalKey("", vals.Region), dualStackSubnetwork); err != nil {
		t.Errorf("fakeGCE.Compute().Subnetworks().Insert() returned error %v", err)
	}

	if err := existing.Create(fakeGCE); err != nil {
		t.Errorf("existing.Create() returned error %v", err)
	}

	return l4NetLB, fakeGCE
}

func TestDeleteMixedNetLB(t *testing.T) {
	testCases := []struct {
		desc        string
		resources   mixedprotocoltest.GCEResources
		spec        api_v1.ServiceSpec
		useL3       bool
		annotations map[string]string
		ingress     []api_v1.LoadBalancerIngress
	}{
		{
			desc:        "ipv4 tcp",
			resources:   mixedprotocolnetlbtest.TCPResources(),
			spec:        mixedprotocoltest.SpecIPv4([]int32{80, 443}, nil),
			annotations: mixedprotocolnetlbtest.AnnotationsTCP(),
			ingress:     mixedprotocolnetlbtest.IPv4Ingress(),
		},
		{
			desc:        "ipv4 udp",
			resources:   mixedprotocolnetlbtest.UDPResources(),
			spec:        mixedprotocoltest.SpecIPv4(nil, []int32{53}),
			annotations: mixedprotocolnetlbtest.AnnotationsTCP(),
			ingress:     mixedprotocolnetlbtest.IPv4Ingress(),
		},
		{
			desc:        "ipv4 mixed",
			resources:   mixedprotocolnetlbtest.MixedResourcesSplit(),
			spec:        mixedprotocoltest.SpecIPv4([]int32{80, 443}, []int32{53}),
			annotations: mixedprotocolnetlbtest.AnnotationsMixedSplit(),
			ingress:     mixedprotocolnetlbtest.IPv4Ingress(),
		},
		{
			desc:        "ipv4 tcp l3 enabled",
			resources:   mixedprotocolnetlbtest.TCPResources(),
			spec:        mixedprotocoltest.SpecIPv4([]int32{80, 443}, nil),
			annotations: mixedprotocolnetlbtest.AnnotationsTCP(),
			ingress:     mixedprotocolnetlbtest.IPv4Ingress(),
			useL3:       true,
		},
		{
			desc:        "ipv4 udp l3 enabled",
			resources:   mixedprotocolnetlbtest.UDPResources(),
			spec:        mixedprotocoltest.SpecIPv4(nil, []int32{53}),
			annotations: mixedprotocolnetlbtest.AnnotationsTCP(),
			ingress:     mixedprotocolnetlbtest.IPv4Ingress(),
			useL3:       true,
		},
		{
			desc:        "ipv4 mixed l3 enabled",
			resources:   mixedprotocolnetlbtest.MixedResources(),
			spec:        mixedprotocoltest.SpecIPv4([]int32{80, 443}, []int32{53}),
			annotations: mixedprotocolnetlbtest.AnnotationsMixed(),
			ingress:     mixedprotocolnetlbtest.IPv4Ingress(),
			useL3:       true,
		},
		{
			desc:        "ipv6 tcp",
			spec:        mixedprotocoltest.SpecIPv6([]int32{80, 443}, nil),
			useL3:       true,
			annotations: mixedprotocolnetlbtest.AnnotationsTCPIPv6(),
			resources:   mixedprotocolnetlbtest.IPv6TCPResources(),
		},
		{
			desc:        "ipv6 udp",
			spec:        mixedprotocoltest.SpecIPv6(nil, []int32{53}),
			useL3:       true,
			resources:   mixedprotocolnetlbtest.IPv6UDPResources(),
			annotations: mixedprotocolnetlbtest.AnnotationsUDPIPv6(),
		},
		{
			desc:        "ipv6 mixed",
			spec:        mixedprotocoltest.SpecIPv6([]int32{80, 443}, []int32{53}),
			useL3:       true,
			annotations: mixedprotocolnetlbtest.AnnotationsMixedIPv6(),
			resources:   mixedprotocolnetlbtest.IPv6MixedResources(),
		},
		{
			desc:        "dual stack tcp",
			spec:        mixedprotocoltest.SpecDualStack([]int32{80, 443}, nil),
			useL3:       true,
			annotations: mixedprotocolnetlbtest.AnnotationsTCPDualStack(),
			resources:   mixedprotocolnetlbtest.TCPResourcesDualStack(),
			ingress:     mixedprotocolnetlbtest.DualStackIngress(),
		},
		{
			desc:        "dual stack udp",
			spec:        mixedprotocoltest.SpecDualStack(nil, []int32{53}),
			useL3:       true,
			annotations: mixedprotocolnetlbtest.AnnotationsUDPDualStack(),
			resources:   mixedprotocolnetlbtest.UDPResourcesDualStack(),
			ingress:     mixedprotocolnetlbtest.DualStackIngress(),
		},
		{
			desc:        "dual stack mixed",
			spec:        mixedprotocoltest.SpecDualStack([]int32{80, 443}, []int32{53}),
			useL3:       true,
			annotations: mixedprotocolnetlbtest.AnnotationsMixedDualStack(),
			resources:   mixedprotocolnetlbtest.MixedResourcesDualStack(),
			ingress:     mixedprotocolnetlbtest.DualStackIngress(),
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			svc := &api_v1.Service{
				ObjectMeta: meta_v1.ObjectMeta{
					UID:         mixedprotocoltest.TestUID,
					Name:        mixedprotocoltest.TestName,
					Namespace:   mixedprotocoltest.TestNamespace,
					Annotations: tc.annotations,
				},
				Spec: tc.spec,
				Status: api_v1.ServiceStatus{
					LoadBalancer: api_v1.LoadBalancerStatus{
						Ingress: tc.ingress,
					},
				},
			}
			l4NetLB, fakeGCE := arrangeNetLB(t, tc.resources, svc, tc.useL3)

			result := l4NetLB.EnsureLoadBalancerDeleted(svc)

			wantResult := &L4NetLBSyncResult{
				Annotations: map[string]string{},
				SyncType:    "delete",
			}
			assertNetLBResult(t, result, wantResult)
			mixedprotocoltest.VerifyResourcesCleanedUp(t, fakeGCE, tc.resources, mixedprotocoltest.GCEResources{})
		})
	}
}

// TestMixedFlagsTriggerCorrectCodePaths tests that flags trigger correct code paths.
// Without mixed flag there should not be two Forwarding Rules created for mixed proto.
// Without L3 there should not be L3 forwarding rule created for mixed proto.
func TestMixedFlagsTriggerCorrectCodePaths(t *testing.T) {
	commonMeta := meta_v1.ObjectMeta{
		Name:      mixedprotocoltest.TestName,
		Namespace: mixedprotocoltest.TestNamespace,
		UID:       mixedprotocoltest.TestUID,
	}

	testCases := []struct {
		desc                             string
		svc                              api_v1.Service
		mixedProtocolFlag                bool
		useL3Flag                        bool
		wantForwardingRuleAnnotationKeys []string
	}{
		{
			// Without mixed protocol we preserve legacy behavior and
			// just create one forwarding rule depending on the first defined protocol.
			desc: "off_ipv4",
			svc: api_v1.Service{
				ObjectMeta: commonMeta,
				Spec:       mixedprotocoltest.SpecIPv4([]int32{80, 443}, []int32{53}),
			},
			wantForwardingRuleAnnotationKeys: []string{annotations.TCPForwardingRuleKey},
		},
		{
			// Without mixed protocol we preserve legacy behavior and
			// just create one forwarding rule depending on the first defined protocol.
			desc: "off_ipv6",
			svc: api_v1.Service{
				ObjectMeta: commonMeta,
				Spec:       mixedprotocoltest.SpecIPv6([]int32{80, 443}, []int32{53}),
			},
			wantForwardingRuleAnnotationKeys: []string{annotations.TCPForwardingRuleIPv6Key},
		},
		{
			// Two Forwarding Rules for IPv4 with mixed protocol enabled
			desc: "on_ipv4",
			svc: api_v1.Service{
				ObjectMeta: commonMeta,
				Spec:       mixedprotocoltest.SpecIPv4([]int32{80, 443}, []int32{53}),
			},
			mixedProtocolFlag:                true,
			wantForwardingRuleAnnotationKeys: []string{annotations.TCPForwardingRuleKey, annotations.UDPForwardingRuleKey},
		},
		{
			// EnableMixedProtocol flag doesn't work without L3 support on IPv6
			desc: "on_ipv6",
			svc: api_v1.Service{
				ObjectMeta: commonMeta,
				Spec:       mixedprotocoltest.SpecIPv6([]int32{80, 443}, []int32{53}),
			},
			mixedProtocolFlag:                true,
			wantForwardingRuleAnnotationKeys: []string{annotations.TCPForwardingRuleIPv6Key},
		},
		{
			// With both flags enabled we should have single L3 forwarding rules
			desc: "on_ipv4_l3",
			svc: api_v1.Service{
				ObjectMeta: commonMeta,
				Spec:       mixedprotocoltest.SpecIPv4([]int32{80, 443}, []int32{53}),
			},
			mixedProtocolFlag:                true,
			useL3Flag:                        true,
			wantForwardingRuleAnnotationKeys: []string{annotations.L3ForwardingRuleKey},
		},
		{
			// With both flags enabled we should have single L3 forwarding rules
			desc: "on_ipv6_l3",
			svc: api_v1.Service{
				ObjectMeta: commonMeta,
				Spec:       mixedprotocoltest.SpecIPv6([]int32{80, 443}, []int32{53}),
			},
			mixedProtocolFlag:                true,
			useL3Flag:                        true,
			wantForwardingRuleAnnotationKeys: []string{annotations.L3ForwardingRuleIPv6Key},
		},
		{
			// With both flags enabled we should have single L3 forwarding rules on both stacks
			desc: "on_dualstack_l3",
			svc: api_v1.Service{
				ObjectMeta: commonMeta,
				Spec:       mixedprotocoltest.SpecDualStack([]int32{80, 443}, []int32{53}),
			},
			mixedProtocolFlag:                true,
			useL3Flag:                        true,
			wantForwardingRuleAnnotationKeys: []string{annotations.L3ForwardingRuleKey, annotations.L3ForwardingRuleIPv6Key},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			vals := gce.DefaultTestClusterValues()
			fakeGCE := gce.NewFakeGCECloud(vals)
			if err := fakeGCE.InsertInstance(vals.ProjectID, vals.ZoneName, &compute.Instance{
				Name: mixedprotocoltest.TestNode,
				Tags: &compute.Tags{Items: []string{mixedprotocoltest.TestNode}},
			}); err != nil {
				t.Fatalf("fakeGCE.InsertInstance() returned error %v", err)
			}

			dualStackSubnetwork := &compute.Subnetwork{
				StackType:      "IPV4_IPV6",
				Ipv6AccessType: "EXTERNAL",
			}
			if err := fakeGCE.Compute().Subnetworks().Insert(context.TODO(), meta.RegionalKey("", vals.Region), dualStackSubnetwork); err != nil {
				t.Fatalf("fakeGCE.Compute().Subnetworks().Insert() returned error %v", err)
			}

			namer := namer.NewL4Namer(kubeSystemUID, nil)
			params := &L4NetLBParams{
				Service:                      &tc.svc,
				Cloud:                        fakeGCE,
				Namer:                        namer,
				Recorder:                     &record.FakeRecorder{},
				NetworkResolver:              network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
				EnableMixedProtocol:          tc.mixedProtocolFlag,
				UseL3DefaultForMixedProtocol: tc.useL3Flag,
				DualStackEnabled:             true,
			}
			l4NetLB := NewL4NetLB(params, klog.TODO())
			l4NetLB.healthChecks = healthchecks.Fake(fakeGCE, params.Recorder)

			result := l4NetLB.EnsureFrontend([]string{mixedprotocoltest.TestNode}, &tc.svc, time.Now())

			if result.Error != nil {
				t.Fatalf("EnsureFrontend() returned error %v", result.Error)
			}

			allFwdRuleKeys := []string{
				annotations.TCPForwardingRuleKey,
				annotations.UDPForwardingRuleKey,
				annotations.L3ForwardingRuleKey,
				annotations.TCPForwardingRuleIPv6Key,
				annotations.UDPForwardingRuleIPv6Key,
				annotations.L3ForwardingRuleIPv6Key,
			}

			wantKeysMap := make(map[string]bool)
			for _, k := range tc.wantForwardingRuleAnnotationKeys {
				wantKeysMap[k] = true
			}

			for _, k := range allFwdRuleKeys {
				_, got := result.Annotations[k]
				want := wantKeysMap[k]
				if got != want {
					t.Errorf("For key %s: got %v, want %v", k, got, want)
				}
			}
		})
	}
}

// TestIPv6MixedAndSingleMigrationNoCoexistence verifies that when updating
// IPv6 only LB from mixed to single and vice versa, there is no point in time
// where both forwarding rules coexist at the same time.
func TestIPv6MixedAndSingleMigrationNoCoexistence(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		desc     string
		startRes mixedprotocoltest.GCEResources
		startAnn map[string]string
		startIng []api_v1.LoadBalancerIngress

		spec api_v1.ServiceSpec
	}{
		{
			desc:     "single to mixed",
			startRes: mixedprotocolnetlbtest.IPv6TCPResources(),
			startAnn: mixedprotocolnetlbtest.AnnotationsTCPIPv6(),
			startIng: mixedprotocolnetlbtest.IPv6Ingress(),
			spec:     mixedprotocoltest.SpecIPv6([]int32{80, 443}, []int32{53}),
		},
		{
			desc:     "mixed to single",
			startRes: mixedprotocolnetlbtest.IPv6MixedResources(),
			startAnn: mixedprotocolnetlbtest.AnnotationsMixedIPv6(),
			startIng: mixedprotocolnetlbtest.IPv6Ingress(),
			spec:     mixedprotocoltest.SpecIPv6([]int32{80, 443}, nil),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := &api_v1.Service{
				ObjectMeta: meta_v1.ObjectMeta{
					UID:         mixedprotocoltest.TestUID,
					Name:        mixedprotocoltest.TestName,
					Namespace:   mixedprotocoltest.TestNamespace,
					Annotations: tc.startAnn,
				},
				Spec:   tc.spec,
				Status: api_v1.ServiceStatus{LoadBalancer: api_v1.LoadBalancerStatus{Ingress: tc.startIng}},
			}

			l4netlb, fakeGCE := arrangeNetLB(t, tc.startRes, svc, true)

			mockGCE := fakeGCE.Compute().(*cloud.MockGCE)
			mockGCE.MockForwardingRules.InsertHook = func(ctx context.Context, key *meta.Key, obj *compute.ForwardingRule, m *cloud.MockForwardingRules, options ...cloud.Option) (bool, error) {
				if len(m.Objects) > 0 {
					return true, fmt.Errorf("when adding %s forwarding rule found more than one rule %v", key.Name, m.Objects)
				}
				return false, nil
			}

			result := l4netlb.EnsureFrontend([]string{mixedprotocoltest.TestNode}, svc, time.Now())
			if result.Error != nil {
				t.Fatalf("EnsureFrontend() returned error %v", result.Error)
			}
		})
	}
}

func TestEnsureIPv4MixedNetworkTierMetric(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		desc             string
		annotations      map[string]string
		useL3            bool
		forceTCPStandard bool
		wantPremiumTier  bool
	}{
		{
			desc:            "split mixed protocol defaults to premium tier",
			useL3:           false,
			wantPremiumTier: true,
		},
		{
			desc:             "split mixed protocol checks UDP rule tier independently of TCP rule tier",
			useL3:            false,
			forceTCPStandard: true,
			wantPremiumTier:  true,
		},
		{
			desc: "split mixed protocol with standard tier annotation",
			annotations: map[string]string{
				annotations.NetworkTierAnnotationKey: string(cloud.NetworkTierStandard),
			},
			useL3:           false,
			wantPremiumTier: false,
		},
		{
			desc:            "L3 mixed protocol defaults to premium tier",
			useL3:           true,
			wantPremiumTier: true,
		},
		{
			desc: "L3 mixed protocol with standard tier annotation",
			annotations: map[string]string{
				annotations.NetworkTierAnnotationKey: string(cloud.NetworkTierStandard),
			},
			useL3:           true,
			wantPremiumTier: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := &api_v1.Service{
				ObjectMeta: meta_v1.ObjectMeta{
					UID:         mixedprotocoltest.TestUID,
					Name:        mixedprotocoltest.TestName,
					Namespace:   mixedprotocoltest.TestNamespace,
					Annotations: tc.annotations,
				},
				Spec: mixedprotocoltest.SpecIPv4([]int32{80}, []int32{53}),
			}
			l4netlb, fakeGCE := arrangeNetLB(t, mixedprotocoltest.GCEResources{}, svc, tc.useL3)
			if tc.forceTCPStandard {
				mockGCE := fakeGCE.Compute().(*cloud.MockGCE)
				mockGCE.MockForwardingRules.InsertHook = func(_ context.Context, _ *meta.Key, obj *compute.ForwardingRule, _ *cloud.MockForwardingRules, _ ...cloud.Option) (bool, error) {
					if obj.IPProtocol == "TCP" {
						obj.NetworkTier = cloud.NetworkTierStandard.ToGCEValue()
					}
					return false, nil
				}
			}

			result := l4netlb.EnsureFrontend([]string{mixedprotocoltest.TestNode}, svc, time.Now())
			if result.Error != nil {
				t.Fatalf("EnsureFrontend() err = %v, want nil", result.Error)
			}
			if result.MetricsLegacyState.IsPremiumTier != tc.wantPremiumTier {
				t.Errorf("EnsureFrontend() IsPremiumTier = %t, want %t", result.MetricsLegacyState.IsPremiumTier, tc.wantPremiumTier)
			}
		})
	}
}
