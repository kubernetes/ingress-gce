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
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/filter"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"google.golang.org/api/compute/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/ingress-gce/pkg/composite"
	"k8s.io/ingress-gce/pkg/l4/forwardingrules"
	"k8s.io/ingress-gce/pkg/network"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/klog/v2"

	"k8s.io/cloud-provider-gcp/providers/gce"
	l4utils "k8s.io/ingress-gce/pkg/l4/utils"
)

func TestL4EnsureIPv6ForwardingRuleUpdate(t *testing.T) {
	serviceNamespace := "testNs"
	serviceName := "testSvc"
	l4namer := namer.NewL4Namer("test", namer.NewNamer("testCluster", "testFirewall", klog.TODO()))

	bsLink := "http://www.googleapis.com/projects/test/regions/us-central1/backendServices/bs1"
	networkURL := "https://www.googleapis.com/compute/v1/projects/test-poject/global/networks/test-vpc"
	subnetworkURL := "https://www.googleapis.com/compute/v1/projects/test-poject/regions/us-central1/subnetworks/default-subnet"

	testCases := []struct {
		desc         string
		svc          *corev1.Service
		namedAddress *compute.Address
		existingRule *composite.ForwardingRule
		wantRule     *composite.ForwardingRule
		wantUpdate   l4utils.ResourceSyncStatus
		wantErrMsg   string
	}{
		{
			desc: "create",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: serviceNamespace, UID: types.UID("1")},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Port:     8080,
							Protocol: corev1.ProtocolTCP,
						},
					},
					Type: "LoadBalancer",
				},
			},
			existingRule: nil,
			wantRule: &composite.ForwardingRule{
				Ports:               []string{"8080"},
				IPProtocol:          "TCP",
				IpVersion:           IPVersionIPv6,
				LoadBalancingScheme: string(cloud.SchemeInternal),
				NetworkTier:         cloud.NetworkTierDefault.ToGCEValue(),
				Version:             meta.VersionGA,
				BackendService:      bsLink,
				Network:             networkURL,
				Subnetwork:          "https://www.googleapis.com/compute/v1/projects/test-poject/regions/us-central1/subnetworks/default-subnet",
				Description:         ipV6ForwardingRuleDescription(t, serviceNamespace, serviceName),
			},
			wantUpdate: l4utils.ResourceUpdate,
		},
		{
			desc: "no update",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: serviceNamespace, UID: types.UID("1")},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Port:     8080,
							Protocol: corev1.ProtocolTCP,
						},
					},
					Type: "LoadBalancer",
				},
			},
			existingRule: &composite.ForwardingRule{
				Ports:               []string{"8080"},
				IPProtocol:          "TCP",
				IpVersion:           IPVersionIPv6,
				LoadBalancingScheme: string(cloud.SchemeInternal),
				NetworkTier:         cloud.NetworkTierDefault.ToGCEValue(),
				Version:             meta.VersionGA,
				BackendService:      bsLink,
				Network:             networkURL,
				Subnetwork:          "https://www.googleapis.com/compute/v1/projects/test-poject/regions/us-central1/subnetworks/default-subnet",
				Description:         ipV6ForwardingRuleDescription(t, serviceNamespace, serviceName),
			},
			wantRule: &composite.ForwardingRule{
				Ports:               []string{"8080"},
				IPProtocol:          "TCP",
				IpVersion:           IPVersionIPv6,
				LoadBalancingScheme: string(cloud.SchemeInternal),
				NetworkTier:         cloud.NetworkTierDefault.ToGCEValue(),
				Version:             meta.VersionGA,
				BackendService:      bsLink,
				Network:             networkURL,
				Subnetwork:          "https://www.googleapis.com/compute/v1/projects/test-poject/regions/us-central1/subnetworks/default-subnet",
				Description:         ipV6ForwardingRuleDescription(t, serviceNamespace, serviceName),
			},
			wantUpdate: l4utils.ResourceResync,
		},
		{
			desc: "update ports",
			svc: &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: serviceNamespace, UID: types.UID("1")},
				Spec: corev1.ServiceSpec{
					Ports: []corev1.ServicePort{
						{
							Port:     8080,
							Protocol: corev1.ProtocolTCP,
						},
						{
							Port:     8082,
							Protocol: corev1.ProtocolTCP,
						},
					},
					Type: "LoadBalancer",
				},
			},
			existingRule: &composite.ForwardingRule{
				Ports:               []string{"8080"},
				IPProtocol:          "TCP",
				IpVersion:           IPVersionIPv6,
				LoadBalancingScheme: string(cloud.SchemeInternal),
				NetworkTier:         cloud.NetworkTierDefault.ToGCEValue(),
				Version:             meta.VersionGA,
				BackendService:      bsLink,
				Network:             networkURL,
				Subnetwork:          "https://www.googleapis.com/compute/v1/projects/test-poject/regions/us-central1/subnetworks/default-subnet",
				Description:         ipV6ForwardingRuleDescription(t, serviceNamespace, serviceName),
			},
			wantRule: &composite.ForwardingRule{
				Ports:               []string{"8080", "8082"},
				IPProtocol:          "TCP",
				IpVersion:           IPVersionIPv6,
				LoadBalancingScheme: string(cloud.SchemeInternal),
				NetworkTier:         cloud.NetworkTierDefault.ToGCEValue(),
				Version:             meta.VersionGA,
				BackendService:      bsLink,
				Network:             networkURL,
				Subnetwork:          "https://www.googleapis.com/compute/v1/projects/test-poject/regions/us-central1/subnetworks/default-subnet",
				Description:         ipV6ForwardingRuleDescription(t, serviceNamespace, serviceName),
			},
			wantUpdate: l4utils.ResourceUpdate,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			fakeGCE := gce.NewFakeGCECloud(gce.DefaultTestClusterValues())
			l4 := &L4{
				cloud:           fakeGCE,
				forwardingRules: forwardingrules.New(fakeGCE, meta.VersionGA, meta.Regional, klog.TODO()),
				namer:           l4namer,
				Service:         tc.svc,
				network: network.NetworkInfo{
					IsDefault:     true,
					NetworkURL:    networkURL,
					SubnetworkURL: subnetworkURL,
				},
				recorder: &record.FakeRecorder{},
			}
			tc.wantRule.Name = l4.getIPv6FRName()
			if tc.existingRule != nil {
				tc.existingRule.Name = l4.getIPv6FRName()
			}
			if tc.namedAddress != nil {
				fakeGCE.ReserveRegionAddress(tc.namedAddress, fakeGCE.Region())
			}
			fr, updated, err := l4.ensureIPv6ForwardingRule(bsLink, gce.ILBOptions{}, tc.existingRule, l4.network.SubnetworkURL, "", unreservedHolder(""))

			if err != nil && tc.wantErrMsg == "" {
				t.Errorf("ensureIPv4ForwardingRule() err=%v", err)
			}
			if tc.wantErrMsg != "" {
				if err == nil {
					t.Errorf("ensureIPv4ForwardingRule() wanted error with msg=%q but got none", tc.wantErrMsg)
				} else if !strings.Contains(err.Error(), tc.wantErrMsg) {
					t.Errorf("ensureIPv4ForwardingRule() wanted error with msg=%q but got err=%v", tc.wantErrMsg, err)
				}
				return
			}
			if updated != tc.wantUpdate {
				t.Errorf("ensureIPv4ForwardingRule() wanted updated=%v but got=%v", tc.wantUpdate, updated)
			}

			if diff := cmp.Diff(tc.wantRule, fr, cmpopts.IgnoreFields(composite.ForwardingRule{}, "SelfLink", "Region", "Scope")); diff != "" {
				t.Errorf("ensureIPv4ForwardingRule() diff -want +got\n%v\n", diff)
			}
		})
	}
}

func TestL4EnsureIPv6ForwardingRuleMultinet(t *testing.T) {
	// Arrange
	secondaryNetworkURL := "https://www.googleapis.com/compute/v1/projects/test-project/global/networks/secondary-vpc"
	secondarySubnetworkURL := "https://www.googleapis.com/compute/v1/projects/test-project/regions/us-central1/subnetworks/secondary-subnet"
	l4namer := namer.NewL4Namer("test", namer.NewNamer("testCluster", "testFirewall", klog.TODO()))
	serviceName := "testService"
	serviceNamespace := "default"
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: serviceNamespace, UID: types.UID("1")},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{
					Port:     8080,
					Protocol: corev1.ProtocolTCP,
				},
			},
			Type: "LoadBalancer",
		},
	}

	fakeGCE := gce.NewFakeGCECloud(gce.DefaultTestClusterValues())
	l4 := &L4{
		cloud:           fakeGCE,
		forwardingRules: forwardingrules.New(fakeGCE, meta.VersionGA, meta.Regional, klog.TODO()),
		namer:           l4namer,
		recorder:        record.NewFakeRecorder(100),
		Service:         svc,
		network: network.NetworkInfo{
			IsDefault:     false,
			K8sNetwork:    "secondary",
			NetworkURL:    secondaryNetworkURL,
			SubnetworkURL: secondarySubnetworkURL,
		},
	}
	if fakeGCE.NetworkURL() == secondaryNetworkURL {
		t.Fatalf("test setup: cluster network %q must differ from the secondary network", fakeGCE.NetworkURL())
	}
	bsLink := "http://www.googleapis.com/projects/test/regions/us-central1/backendServices/bs1"

	// Act
	fr, syncStatus, err := l4.ensureIPv6ForwardingRule(bsLink, gce.ILBOptions{}, nil, l4.network.SubnetworkURL, "", unreservedHolder(""))
	if err != nil {
		t.Fatalf("ensureIPv6ForwardingRule() err=%v, want nil", err)
	}
	if syncStatus != l4utils.ResourceUpdate {
		t.Errorf("ensureIPv6ForwardingRule() syncStatus=%v, want %v", syncStatus, l4utils.ResourceUpdate)
	}

	// Assert
	if fr.Network != secondaryNetworkURL {
		t.Errorf("ensureIPv6ForwardingRule() network=%v, want %v", fr.Network, secondaryNetworkURL)
	}
	if fr.Subnetwork != secondarySubnetworkURL {
		t.Errorf("ensureIPv6ForwardingRule() subnetwork=%v, want %v", fr.Subnetwork, secondarySubnetworkURL)
	}
}

func ipV6ForwardingRuleDescription(t *testing.T, namespace, name string) string {
	t.Helper()
	description, err := (&utils.L4LBResourceDescription{ServiceName: utils.ServiceKeyFunc(namespace, name)}).Marshal()
	if err != nil {
		t.Errorf("failed to create forwarding rule description for service %s/%s", namespace, name)
	}
	return description
}

// TestL4NetLBEnsureIPv6ForwardingRuleHoldsAddressToDeleteAltRule verifies that
// ensureIPv6ForwardingRule holds the IP before it deletes the rule with the alternate
// single/mixed protocol name, and releases it even when that deletion fails.
func TestL4NetLBEnsureIPv6ForwardingRuleHoldsAddressToDeleteAltRule(t *testing.T) {
	t.Parallel()
	l4NetLB, existingFR := mustEnsureIPv6NetLB(t)
	// Replace the rule with the alternate rule of the mixed protocol Service: the sync has
	// to hold its IP before deleting it, to create the single protocol rule with that IP.
	if err := l4NetLB.forwardingRules.Delete(existingFR.Name); err != nil {
		t.Fatalf("forwardingRules.Delete(%q) returned error %v, want nil", existingFR.Name, err)
	}
	altFR := mustCreateIPv6AltRule(t, l4NetLB, existingFR, existingFR.IPAddress)
	errDelete := errors.New("injected delete error")
	assertReserved := assertForwardingRuleIPReservedOnDeleteHook(t, l4NetLB.cloud)
	l4NetLB.cloud.Compute().(*cloud.MockGCE).MockForwardingRules.DeleteHook = func(ctx context.Context, key *meta.Key, m *cloud.MockForwardingRules, options ...cloud.Option) (bool, error) {
		if key.Name != altFR.Name {
			return false, nil
		}
		// The IP must be reserved when the rule is deleted, then the deletion fails.
		if _, err := assertReserved(ctx, key, m, options...); err != nil {
			return true, err
		}
		return true, errDelete
	}

	fr, syncStatus, err := l4NetLB.ensureIPv6ForwardingRule(existingFR.BackendService)
	if !errors.Is(err, errDelete) {
		t.Fatalf("ensureIPv6ForwardingRule() returned error %v, want %v", err, errDelete)
	}
	if fr != nil || syncStatus != l4utils.ResourceUpdate {
		t.Errorf("ensureIPv6ForwardingRule() = %v, %v, _, want nil, %v", fr, syncStatus, l4utils.ResourceUpdate)
	}
	if addrs, err := l4NetLB.cloud.Compute().(*cloud.MockGCE).MockAddresses.List(t.Context(), l4NetLB.cloud.Region(), filter.None); err != nil || len(addrs) != 0 {
		t.Errorf("MockAddresses.List() returned %d addresses (err=%v), want the reserved address released", len(addrs), err)
	}
}

// TestL4NetLBEnsureIPv6ForwardingRuleDeletesAltRuleWithoutReservation verifies that the
// rule with the alternate single/mixed protocol name is deleted without reserving the
// address when the rule under the expected name is up to date: its IP isn't reused.
func TestL4NetLBEnsureIPv6ForwardingRuleDeletesAltRuleWithoutReservation(t *testing.T) {
	t.Parallel()
	l4NetLB, existingFR := mustEnsureIPv6NetLB(t)
	altFR := mustCreateIPv6AltRule(t, l4NetLB, existingFR, "2001:db8::99/96")
	am := trackAddressMutations(l4NetLB.cloud)

	fr, _, err := l4NetLB.ensureIPv6ForwardingRule(existingFR.BackendService)
	if err != nil {
		t.Fatalf("ensureIPv6ForwardingRule() returned error %v, want nil", err)
	}
	if inserts, deletes := am.counts(); inserts != 0 || deletes != 0 {
		t.Errorf("ensureIPv6ForwardingRule() made %d address inserts and %d address deletes, want 0 and 0", inserts, deletes)
	}
	if got, err := l4NetLB.forwardingRules.Get(altFR.Name); err != nil || got != nil {
		t.Errorf("forwardingRules.Get(%q) = %v, %v, want the alternate rule deleted", altFR.Name, got, err)
	}
	if diff := cmp.Diff(existingFR, fr); diff != "" {
		t.Errorf("ensureIPv6ForwardingRule() returned a rule other than the existing one (-want +got):\n%s", diff)
	}
}

// TestL4NetLBEnsureIPv6ForwardingRuleKeepsAltRuleWhenReservationFails verifies that the
// rule with the alternate single/mixed protocol name is kept when its IP can't be held,
// and that the sync then reports no update.
func TestL4NetLBEnsureIPv6ForwardingRuleKeepsAltRuleWhenReservationFails(t *testing.T) {
	t.Parallel()
	l4NetLB, existingFR := mustEnsureIPv6NetLB(t)
	if err := l4NetLB.forwardingRules.Delete(existingFR.Name); err != nil {
		t.Fatalf("forwardingRules.Delete(%q) returned error %v, want nil", existingFR.Name, err)
	}
	altFR := mustCreateIPv6AltRule(t, l4NetLB, existingFR, existingFR.IPAddress)
	errInsert := errors.New("injected address insert error")
	l4NetLB.cloud.Compute().(*cloud.MockGCE).MockAddresses.InsertHook = func(context.Context, *meta.Key, *compute.Address, *cloud.MockAddresses, ...cloud.Option) (bool, error) {
		return true, errInsert
	}

	fr, syncStatus, err := l4NetLB.ensureIPv6ForwardingRule(existingFR.BackendService)
	if !errors.Is(err, errInsert) {
		t.Fatalf("ensureIPv6ForwardingRule() returned error %v, want %v", err, errInsert)
	}
	if fr != nil || syncStatus != l4utils.ResourceResync {
		t.Errorf("ensureIPv6ForwardingRule() = %v, %v, _, want nil, %v", fr, syncStatus, l4utils.ResourceResync)
	}
	got, err := l4NetLB.forwardingRules.Get(altFR.Name)
	if err != nil {
		t.Fatalf("forwardingRules.Get(%q) returned error %v, want nil", altFR.Name, err)
	}
	if diff := cmp.Diff(altFR, got); diff != "" {
		t.Errorf("alternate rule changed by the failed sync (-before +after):\n%s", diff)
	}
}
