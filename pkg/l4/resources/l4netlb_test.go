/*
Copyright 2021 The Kubernetes Authors.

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
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	l4lbconfigv1 "k8s.io/ingress-gce/pkg/apis/l4lbconfig/v1"
	"k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/l4/backends"
	"k8s.io/ingress-gce/pkg/network"
	"k8s.io/klog/v2"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/mock"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/compute/v1"
	ga "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/cloud-provider-gcp/providers/gce"
	servicehelper "k8s.io/cloud-provider/service/helpers"
	"k8s.io/ingress-gce/pkg/composite"
	"k8s.io/ingress-gce/pkg/firewalls"
	"k8s.io/ingress-gce/pkg/flags"
	"k8s.io/ingress-gce/pkg/l4/forwardingrules"
	"k8s.io/ingress-gce/pkg/l4/healthchecks"
	"k8s.io/ingress-gce/pkg/l4/metrics"
	l4utils "k8s.io/ingress-gce/pkg/l4/utils"
	"k8s.io/ingress-gce/pkg/test"
	"k8s.io/ingress-gce/pkg/utils"
	namer_util "k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/utils/ptr"
	"k8s.io/utils/strings/slices"
)

const (
	usersIP        = "35.10.211.60"
	usersIPPremium = "35.10.211.70"
	// IP collections (BYOIPv6 public delegated prefixes) in the test project.
	testIPCollection      = "projects/test-project/regions/us-central1/publicDelegatedPrefixes/my-collection"
	testOtherIPCollection = "projects/test-project/regions/us-central1/publicDelegatedPrefixes/other-collection"
)

var noExternalIPv6InSubnetError = regexp.MustCompile("subnet [a-z]([-a-z0-9]*[a-z0-9])? does not have external IPv6 ranges, required for an external IPv6 Service. You can specify an external IPv6 subnet using the \"networking.gke.io/load-balancer-subnet\" annotation on the Service")

func TestEnsureL4NetLoadBalancer(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4NetLBRBSService(8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))

	l4NetLBParams := &L4NetLBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4netlb := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4netlb.healthChecks = healthchecks.Fake(fakeGCE, l4netlb.recorder)

	if _, err := test.CreateAndInsertNodes(l4netlb.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	result := l4netlb.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4netlb)
	}
	l4netlb.Service.Annotations = result.Annotations
	assertNetLBResources(t, l4netlb, nodeNames)
	if err := checkMetrics(result.MetricsLegacyState /*isManaged = */, true /*isPremium = */, true /*isUserError =*/, false); err != nil {
		t.Errorf("Metrics error: %v", err)
	}
}

func TestEnsureMultinetL4NetLoadBalancer(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4NetLBRBSService(8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))

	l4NetLBParams := &L4NetLBParams{
		Service:  svc,
		Cloud:    fakeGCE,
		Namer:    namer,
		Recorder: record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(&network.NetworkInfo{
			IsDefault:     false,
			K8sNetwork:    "secondary",
			NetworkURL:    "secondaryNetURL",
			SubnetworkURL: "secondarySubnetURL",
		}),
	}
	l4netlb := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4netlb.healthChecks = healthchecks.Fake(fakeGCE, l4netlb.recorder)

	if _, err := test.CreateAndInsertNodes(l4netlb.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	result := l4netlb.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4netlb)
	}
	l4netlb.Service.Annotations = result.Annotations
	assertNetLBResources(t, l4netlb, nodeNames)
	if err := checkMetrics(result.MetricsLegacyState /*isManaged = */, true /*isPremium = */, true /*isUserError =*/, false); err != nil {
		t.Errorf("Metrics error: %v", err)
	}
}

func TestDeleteL4NetLoadBalancer(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4NetLBRBSService(8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))

	l4NetLBParams := &L4NetLBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4NetLB := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4NetLB.healthChecks = healthchecks.Fake(fakeGCE, l4NetLB.recorder)

	if _, err := test.CreateAndInsertNodes(l4NetLB.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4NetLB)
	}
	l4NetLB.Service.Annotations = result.Annotations
	assertNetLBResources(t, l4NetLB, nodeNames)

	if err := l4NetLB.EnsureLoadBalancerDeleted(svc); err.Error != nil {
		t.Errorf("UnexpectedError %v", err.Error)
	}
	assertNetLBResourcesDeleted(t, l4NetLB)
}

func TestDeleteL4NetLoadBalancerWithSharedHC(t *testing.T) {
	t.Parallel()
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)
	(fakeGCE.Compute().(*cloud.MockGCE)).MockRegionHealthChecks.DeleteHook = test.DeleteRegionalHealthCheckResourceInUseErrorHook

	_, _ = ensureLoadBalancer(8080, vals, fakeGCE, t)
	svc, l4NetLB := ensureLoadBalancer(8081, vals, fakeGCE, t)

	if err := l4NetLB.EnsureLoadBalancerDeleted(svc); err.Error != nil {
		t.Errorf("UnexpectedError %v", err.Error)
	}
	// Health check is in used by second service
	// we expectEqual that firewall rule will not be deleted
	hcFwName := l4NetLB.namer.L4HealthCheckFirewall(svc.Namespace, svc.Name, true)
	firewall, err := l4NetLB.cloud.GetFirewall(hcFwName)
	if err != nil || firewall == nil {
		t.Errorf("Expected firewall exists err: %v, fwR: %v", err, firewall)
	}
}

func TestHealthCheckFirewallDeletionWithILB(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()

	fakeGCE := getFakeGCECloud(vals)
	namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))

	// Create ILB service
	_, l4ilb, ilbResult := ensureService(fakeGCE, namer, nodeNames, vals.ZoneName, 8080, t)
	if ilbResult != nil && ilbResult.Error != nil {
		t.Fatalf("Error ensuring service err: %v", ilbResult.Error)
	}

	// Create NetLB Service
	netlbSvc := test.NewL4NetLBRBSService(8080)
	l4NetlbParams := &L4NetLBParams{
		Service:         netlbSvc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4NetLB := NewL4NetLB(l4NetlbParams, klog.TODO())

	// make sure both ilb and netlb use the same l4 healthcheck instance
	l4NetLB.healthChecks = l4ilb.healthChecks

	// create netlb resources
	result := l4NetLB.EnsureFrontend(nodeNames, netlbSvc, time.Now())
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4NetLB)
	}
	l4NetLB.Service.Annotations = result.Annotations
	assertNetLBResources(t, l4NetLB, nodeNames)

	// Delete the NetLB loadbalancer.
	if err := l4NetLB.EnsureLoadBalancerDeleted(netlbSvc); err.Error != nil {
		t.Errorf("UnexpectedError %v", err.Error)
	}

	// When ILB health check uses the same firewall rules we expectEqual that hc firewall rule will not be deleted.
	hcName := l4NetLB.namer.L4HealthCheck(l4NetLB.Service.Namespace, l4NetLB.Service.Name, true)
	hcFwName := l4NetLB.namer.L4HealthCheckFirewall(l4NetLB.Service.Namespace, l4NetLB.Service.Name, true)
	firewall, err := l4NetLB.cloud.GetFirewall(hcFwName)
	if err != nil {
		t.Errorf("Expected error: firewall exists, got %v", err)
	}
	if firewall == nil {
		t.Error("Healthcheck Firewall should still exist, got nil")
	}

	// The healthcheck itself should be deleted.
	_, err = composite.GetHealthCheck(l4NetLB.cloud, meta.RegionalKey(hcName, l4NetLB.cloud.Region()), meta.VersionGA, klog.TODO())
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("Healthcheck %s should be deleted", hcName)
	}
}

func TestMetricsForStandardNetworkTier(t *testing.T) {
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)
	createUserStaticIPInStandardTier(fakeGCE, vals.Region)
	(fakeGCE.Compute().(*cloud.MockGCE)).MockForwardingRules.GetHook = test.GetRBSForwardingRuleInStandardTier

	svc := test.NewL4NetLBRBSService(8080)
	svc.Spec.LoadBalancerIP = usersIP
	svc.ObjectMeta.Annotations[annotations.NetworkTierAnnotationKey] = string(cloud.NetworkTierStandard)
	namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))

	l4NetLBParams := &L4NetLBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4netlb := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4netlb.healthChecks = healthchecks.Fake(fakeGCE, l4netlb.recorder)

	if _, err := test.CreateAndInsertNodes(l4netlb.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	result := l4netlb.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if err := checkMetrics(result.MetricsLegacyState /*isManaged = */, false /*isPremium = */, false /*isUserError =*/, false); err != nil {
		t.Errorf("Metrics error: %v", err)
	}
	// Check that service sync will return error if User Address IP Network Tier mismatch with service Network Tier.
	svc.ObjectMeta.Annotations[annotations.NetworkTierAnnotationKey] = string(cloud.NetworkTierPremium)
	result = l4netlb.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error == nil || !l4utils.IsNetworkTierError(result.Error) {
		t.Errorf("LoadBalancer sync should return Network Tier error, err %v", result.Error)
	}
	if err := checkMetrics(result.MetricsLegacyState /*isManaged = */, false /*isPremium = */, false /*isUserError =*/, true); err != nil {
		t.Errorf("Metrics error: %v", err)
	}
	// Check that when network tier annotation will be deleted which will change desired service Network Tier to PREMIUM
	// service sync will return User Error because we do not support updating forwarding rule.
	// Forwarding rule with wrong tier should be tear down and it can be done only via annotation change.

	// Crete new Static IP in Premium Network Tier to match default service Network Tier.
	createUserStaticIPInPremiumTier(fakeGCE, vals.Region)
	svc.Spec.LoadBalancerIP = usersIPPremium
	delete(svc.ObjectMeta.Annotations, annotations.NetworkTierAnnotationKey)

	result = l4netlb.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error == nil || !l4utils.IsNetworkTierError(result.Error) {
		t.Errorf("LoadBalancer sync should return Network Tier error, err %v", result.Error)
	}
	if err := checkMetrics(result.MetricsLegacyState /*isManaged = */, false /*isPremium = */, false /*isUserError =*/, true); err != nil {
		t.Errorf("Metrics error: %v", err)
	}
}

func TestEnsureNetLBFirewallDestinations(t *testing.T) {
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4NetLBRBSService(8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)
	l4NetLBParams := &L4NetLBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4netlb := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4netlb.healthChecks = healthchecks.Fake(fakeGCE, l4netlb.recorder)

	if _, err := test.CreateAndInsertNodes(l4netlb.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}

	flags.F.EnablePinhole = true
	fwName := l4netlb.namer.L4Backend(l4netlb.Service.Namespace, l4netlb.Service.Name)

	fwrParams := firewalls.FirewallParams{
		Name:              fwName,
		SourceRanges:      []string{"10.0.0.0/20"},
		DestinationRanges: []string{"20.0.0.0/20"},
		NodeNames:         nodeNames,
		Allowed: []*compute.FirewallAllowed{
			{
				IPProtocol: string(v1.ProtocolTCP),
			},
		},
		IP: "1.2.3.4",
	}

	_, err := firewalls.EnsureL4FirewallRule(l4netlb.cloud, utils.ServiceKeyFunc(svc.Namespace, svc.Name), &fwrParams /*sharedRule = */, false, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error %v when ensuring firewall rule %s for svc %+v", err, fwName, svc)
	}
	existingFirewall, err := l4netlb.cloud.GetFirewall(fwName)
	if err != nil || existingFirewall == nil || len(existingFirewall.Allowed) == 0 {
		t.Errorf("Unexpected error %v when looking up firewall %s, Got firewall %+v", err, fwName, existingFirewall)
	}
	oldDestinationRanges := existingFirewall.DestinationRanges

	fwrParams.DestinationRanges = []string{"30.0.0.0/20"}
	_, err = firewalls.EnsureL4FirewallRule(l4netlb.cloud, utils.ServiceKeyFunc(svc.Namespace, svc.Name), &fwrParams /*sharedRule = */, false, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error %v when ensuring firewall rule %s for svc %+v", err, fwName, svc)
	}

	updatedFirewall, err := l4netlb.cloud.GetFirewall(fwName)
	if err != nil || updatedFirewall == nil || len(updatedFirewall.Allowed) == 0 {
		t.Errorf("Unexpected error %v when looking up firewall %s, Got firewall %+v", err, fwName, updatedFirewall)
	}

	if reflect.DeepEqual(oldDestinationRanges, updatedFirewall.DestinationRanges) {
		t.Errorf("DestinationRanges is not updated. oldDestinationRanges:%v, updatedFirewall.DestinationRanges:%v", oldDestinationRanges, updatedFirewall.DestinationRanges)
	}
}

func TestEnsureExternalDualStackLoadBalancer(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	testCases := []struct {
		ipFamilies    []v1.IPFamily
		trafficPolicy v1.ServiceExternalTrafficPolicyType
		desc          string
	}{
		{
			desc:          "Test ipv4 ipv6 service",
			ipFamilies:    []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			trafficPolicy: v1.ServiceExternalTrafficPolicyTypeCluster,
		},
		{
			desc:          "Test ipv4 ipv6 local service",
			ipFamilies:    []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			trafficPolicy: v1.ServiceExternalTrafficPolicyTypeLocal,
		},
		{
			desc:          "Test ipv6 ipv4 service",
			ipFamilies:    []v1.IPFamily{v1.IPv6Protocol, v1.IPv4Protocol},
			trafficPolicy: v1.ServiceExternalTrafficPolicyTypeCluster,
		},
		{
			desc:          "Test ipv4 service",
			ipFamilies:    []v1.IPFamily{v1.IPv4Protocol},
			trafficPolicy: v1.ServiceExternalTrafficPolicyTypeCluster,
		},
		{
			desc:          "Test ipv6 service",
			ipFamilies:    []v1.IPFamily{v1.IPv6Protocol},
			trafficPolicy: v1.ServiceExternalTrafficPolicyTypeCluster,
		},
	}

	for _, tc := range testCases {
		tc := tc

		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := test.NewL4NetLBRBSDualStackService(v1.ProtocolTCP, tc.ipFamilies, tc.trafficPolicy)
			l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			if len(result.Status.Ingress) == 0 {
				t.Errorf("Got empty loadBalancer status using handler %v", l4NetLB)
			}
			l4NetLB.Service.Annotations = result.Annotations
			assertDualStackNetLBResources(t, l4NetLB, nodeNames)

			l4NetLB.EnsureLoadBalancerDeleted(l4NetLB.Service)
			assertDualStackNetLBResourcesDeleted(t, l4NetLB)
		})
	}
}

func TestEnsureDualStackNetLBNetworkTierChange(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	ipFamilies := []v1.IPFamily{v1.IPv6Protocol, v1.IPv4Protocol}
	svc := test.NewL4NetLBRBSDualStackService(v1.ProtocolTCP, ipFamilies, v1.ServiceExternalTrafficPolicyTypeCluster)
	svc.Annotations[annotations.NetworkTierAnnotationKey] = "Standard"
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

	// Ensure dualstack load balancer with Standard Network Tier and verify it did not synced successfully.
	result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if _, ok := result.Error.(*l4utils.UnsupportedNetworkTierError); !ok {
		t.Errorf("Expected error to be of type *l4utils.UnsupportedNetworkTierError, got %T", result.Error)
	}

	// Change network Tier to Premium, and trigger sync.
	svc.Annotations[annotations.NetworkTierAnnotationKey] = "Premium"
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error == nil {
		// This is buggy existing behaviour. Switching Network Tier (even before DualStack),
		// returns error on the first sync. However, after that it immediately resyncs,
		// and successfully provides the service. This bug was reported and should be fixed
		// but in separate PR.
		t.Errorf("Expected error on the first sync after switching network tier, got %v", result.Error)
	}
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4NetLB)
	}
	l4NetLB.Service.Annotations = result.Annotations
	svc.Annotations[annotations.NetworkTierAnnotationKey] = "Premium"
	assertDualStackNetLBResources(t, l4NetLB, nodeNames)

	l4NetLB.EnsureLoadBalancerDeleted(l4NetLB.Service)
	assertDualStackNetLBResourcesDeleted(t, l4NetLB)
}

// This is exhaustive test that checks for all possible transitions of
// - ServiceExternalTrafficPolicy
// - Protocol
// - IPFamilies
// for dual-stack service. In total 400 combinations.
func TestDualStackNetLBTransitions(t *testing.T) {
	t.Parallel()

	trafficPolicyStates := []v1.ServiceExternalTrafficPolicyType{v1.ServiceExternalTrafficPolicyTypeLocal, v1.ServiceExternalTrafficPolicyTypeCluster}
	protocols := []v1.Protocol{v1.ProtocolTCP, v1.ProtocolUDP}
	ipFamiliesStates := [][]v1.IPFamily{
		{v1.IPv4Protocol},
		{v1.IPv4Protocol, v1.IPv6Protocol},
		{v1.IPv6Protocol},
		{v1.IPv6Protocol, v1.IPv4Protocol},
		{},
	}

	type testCase struct {
		desc                 string
		initialIPFamily      []v1.IPFamily
		finalIPFamily        []v1.IPFamily
		initialTrafficPolicy v1.ServiceExternalTrafficPolicyType
		finalTrafficPolicy   v1.ServiceExternalTrafficPolicyType
		initialProtocol      v1.Protocol
		finalProtocol        v1.Protocol
	}

	var testCases []testCase

	for _, initialIPFamily := range ipFamiliesStates {
		for _, finalIPFamily := range ipFamiliesStates {
			for _, initialTrafficPolicy := range trafficPolicyStates {
				for _, finalTrafficPolicy := range trafficPolicyStates {
					for _, initialProtocol := range protocols {
						for _, finalProtocol := range protocols {
							testCases = append(testCases, testCase{
								desc:                 dualStackNetLBTransitionTestDesc(initialIPFamily, finalIPFamily, initialTrafficPolicy, finalTrafficPolicy, initialProtocol, finalProtocol),
								initialIPFamily:      initialIPFamily,
								finalIPFamily:        finalIPFamily,
								initialTrafficPolicy: initialTrafficPolicy,
								finalTrafficPolicy:   finalTrafficPolicy,
								initialProtocol:      initialProtocol,
								finalProtocol:        finalProtocol,
							})
						}
					}
				}
			}
		}
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			nodeNames := []string{"test-node-1"}

			svc := test.NewL4NetLBRBSDualStackService(tc.initialProtocol, tc.initialIPFamily, tc.initialTrafficPolicy)
			l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

			l4NetLB.cloud.Compute().(*cloud.MockGCE).MockForwardingRules.DeleteHook = assertAddressOldReservedHook(t, l4NetLB.cloud)

			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			svc.Annotations = result.Annotations
			assertDualStackNetLBResources(t, l4NetLB, nodeNames)

			finalSvc := test.NewL4NetLBRBSDualStackService(tc.finalProtocol, tc.finalIPFamily, tc.finalTrafficPolicy)
			finalSvc.Annotations = svc.Annotations
			l4NetLB.Service = finalSvc

			result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			finalSvc.Annotations = result.Annotations
			assertDualStackNetLBResources(t, l4NetLB, nodeNames)

			l4NetLB.cloud.Compute().(*cloud.MockGCE).MockForwardingRules.DeleteHook = nil
			l4NetLB.EnsureLoadBalancerDeleted(l4NetLB.Service)
			assertDualStackNetLBResourcesDeleted(t, l4NetLB)
		})
	}
}

func dualStackNetLBTransitionTestDesc(initialIPFamily []v1.IPFamily, finalIPFamily []v1.IPFamily, initialTrafficPolicy v1.ServiceExternalTrafficPolicyType, finalTrafficPolicy v1.ServiceExternalTrafficPolicyType, initialProtocol v1.Protocol, finalProtocol v1.Protocol) string {
	var stringInitialIPFamily []string
	for _, f := range initialIPFamily {
		stringInitialIPFamily = append(stringInitialIPFamily, string(f))
	}

	var stringFinalIPFamily []string
	for _, f := range finalIPFamily {
		stringFinalIPFamily = append(stringFinalIPFamily, string(f))
	}
	fromIPFamily := strings.Join(stringInitialIPFamily, ",")
	toIPFamily := strings.Join(stringFinalIPFamily, ",")
	fromTrafficPolicy := string(initialTrafficPolicy)
	toTrafficPolicy := string(finalTrafficPolicy)
	fromProtocol := string(initialProtocol)
	toProtocol := string(finalProtocol)

	return fmt.Sprintf("IP family: %s->%s, Traffic Policy: %s->%s, Protocol: %s->%s,", fromIPFamily, toIPFamily, fromTrafficPolicy, toTrafficPolicy, fromProtocol, toProtocol)
}

func TestDualStackNetLBSyncIgnoresNoAnnotationIPv6Resources(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	svc := test.NewL4NetLBRBSService(8080)
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

	result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	svc.Annotations = result.Annotations

	// Delete IPv4 resources annotation
	annotationsToDelete := []string{annotations.TCPForwardingRuleIPv6Key, annotations.FirewallRuleIPv6Key, annotations.FirewallRuleForHealthcheckIPv6Key}
	for _, annotationToDelete := range annotationsToDelete {
		delete(svc.Annotations, annotationToDelete)
	}
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}

	// Run new sync. Controller should not delete resources, if they don't exist in annotation
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	svc.Annotations = result.Annotations

	// Verify IPv4 Firewall was not deleted
	ipv6FWName := l4NetLB.namer.L4IPv6Firewall(l4NetLB.Service.Namespace, l4NetLB.Service.Name)
	err := verifyFirewallNotExists(l4NetLB.cloud, ipv6FWName)
	if err == nil {
		t.Errorf("firewall rule %s was deleted, expected not", ipv6FWName)
	}

	// Verify IPv6 Forwarding Rule was not deleted
	ipv6FRName := l4NetLB.ipv6FRName()
	err = verifyForwardingRuleNotExists(l4NetLB.cloud, ipv6FRName)
	if err == nil {
		t.Errorf("forwarding rule %s was deleted, expected not", ipv6FRName)
	}

	l4NetLB.EnsureLoadBalancerDeleted(l4NetLB.Service)
	// After complete deletion, IPv6 and IPv4 resources should be cleaned up, even if the were leaked
	assertDualStackNetLBResourcesDeleted(t, l4NetLB)
}

func TestDualStackNetLBSyncIgnoresNoAnnotationIPv4Resources(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	svc := test.NewL4NetLBRBSService(8080)
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol, v1.IPv4Protocol}
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

	result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	svc.Annotations = result.Annotations
	assertDualStackNetLBResources(t, l4NetLB, nodeNames)

	// Delete IPv4 resources annotation
	annotationsToDelete := []string{annotations.TCPForwardingRuleKey, annotations.FirewallRuleKey, annotations.FirewallRuleForHealthcheckKey}
	for _, annotationToDelete := range annotationsToDelete {
		delete(svc.Annotations, annotationToDelete)
	}
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}

	// Run new sync. Controller should not delete resources, if they don't exist in annotation
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	svc.Annotations = result.Annotations

	// Verify IPv4 Firewall was not deleted
	fwName := l4NetLB.namer.L4Backend(l4NetLB.Service.Namespace, l4NetLB.Service.Name)
	err := verifyFirewallNotExists(l4NetLB.cloud, fwName)
	if err == nil {
		t.Errorf("firewall rule %s was deleted, expected not", fwName)
	}

	// Verify IPv4 Forwarding Rule was not deleted
	ipv4FRName := l4NetLB.frName()
	err = verifyForwardingRuleNotExists(l4NetLB.cloud, ipv4FRName)
	if err == nil {
		t.Errorf("forwarding rule %s was deleted, expected not", ipv4FRName)
	}

	l4NetLB.EnsureLoadBalancerDeleted(l4NetLB.Service)
	// After complete deletion, IPv6 and IPv4 resources should be cleaned up, even if the were leaked
	assertDualStackNetLBResourcesDeleted(t, l4NetLB)
}

// TestEnsureIPv6ExternalLoadBalancerCustomSubnet verifies custom subnet work with IPv6 NetLB:
//  1. Creates Service on cluster default subnet.
//  2. Creates custom "test-subnet" and specifies it in Service Annotation and verifies sync works properly.
//  3. Creates another subnet, puts it in annotation and verifies sync switches to it.
//  4. Removes custom subnet annotation and verifies syncing moves LB back to default subnet.
func TestEnsureIPv6ExternalLoadBalancerCustomSubnet(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	svc := test.NewL4NetLBRBSService(8080)
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

	result := l4NetLB.EnsureFrontend(nodeNames, l4NetLB.Service, time.Now())
	if result.Error != nil {
		t.Fatalf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	// Copy result annotations to the service, as assertion verifies that service got proper annotations.
	svc.Annotations = result.Annotations
	assertDualStackNetLBResourcesWithCustomIPv6Subnet(t, l4NetLB, nodeNames, l4NetLB.cloud.SubnetworkURL())

	// create custom subnet
	subnetKey := meta.RegionalKey("test-subnet", l4NetLB.cloud.Region())
	subnetToCreate := &ga.Subnetwork{
		Ipv6AccessType: subnetExternalIPv6AccessType,
		StackType:      "IPV4_IPV6",
	}
	err := l4NetLB.cloud.Compute().(*cloud.MockGCE).Subnetworks().Insert(context.TODO(), subnetKey, subnetToCreate)
	if err != nil {
		t.Fatalf("Failed to create subnet, error: %v", err)
	}
	svc.Annotations[annotations.CustomSubnetAnnotationKey] = "test-subnet"
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Fatalf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	svc.Annotations = result.Annotations
	assertDualStackNetLBResourcesWithCustomIPv6Subnet(t, l4NetLB, nodeNames, "test-subnet")

	// Change to a different subnet
	otherSubnetKey := meta.RegionalKey("another-subnet", l4NetLB.cloud.Region())
	err = l4NetLB.cloud.Compute().(*cloud.MockGCE).Subnetworks().Insert(context.TODO(), otherSubnetKey, subnetToCreate)
	if err != nil {
		t.Fatalf("Failed to create subnet, error: %v", err)
	}
	svc.Annotations[annotations.CustomSubnetAnnotationKey] = "another-subnet"
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Fatalf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	svc.Annotations = result.Annotations
	assertDualStackNetLBResourcesWithCustomIPv6Subnet(t, l4NetLB, nodeNames, "another-subnet")

	// remove the annotation - NetLB should revert to default subnet.
	delete(svc.Annotations, annotations.CustomSubnetAnnotationKey)
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	svc.Annotations = result.Annotations
	assertDualStackNetLBResourcesWithCustomIPv6Subnet(t, l4NetLB, nodeNames, l4NetLB.cloud.SubnetworkURL())

	// Delete the loadbalancer
	result = l4NetLB.EnsureLoadBalancerDeleted(svc)
	if result.Error != nil {
		t.Errorf("Unexpected error deleting loadbalancer - err %v", result.Error)
	}
	assertDualStackNetLBResourcesDeleted(t, l4NetLB)
}

func TestDualStackNetLBBadCustomSubnet(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	testCases := []struct {
		desc                 string
		subnetStackType      string
		subnetIpv6AccessType string
	}{
		{
			desc:            "Should return error on ipv4 subnet",
			subnetStackType: "IPV4",
		},
		{
			desc:                 "Should return error on internal ipv6 subnet",
			subnetIpv6AccessType: subnetInternalIPv6AccessType,
			subnetStackType:      "IPV4_IPV6",
		},
		{
			desc:                 "Internal IPv6 subnet",
			subnetIpv6AccessType: subnetInternalIPv6AccessType,
			subnetStackType:      "IPV6_ONLY",
		},
	}

	for _, tc := range testCases {
		tc := tc

		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := test.NewL4NetLBRBSService(8080)
			svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol, v1.IPv4Protocol}
			l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

			customBadSubnetName := "bad-subnet"
			key := meta.RegionalKey(customBadSubnetName, l4NetLB.cloud.Region())
			subnetToCreate := &ga.Subnetwork{
				Ipv6AccessType: tc.subnetIpv6AccessType,
				StackType:      tc.subnetStackType,
			}
			err := l4NetLB.cloud.Compute().(*cloud.MockGCE).Subnetworks().Insert(context.TODO(), key, subnetToCreate)
			if err != nil {
				t.Fatalf("failed to create subnet %v, error: %v", subnetToCreate, err)
			}

			svc.Annotations[annotations.CustomSubnetAnnotationKey] = customBadSubnetName

			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if result.Error == nil {
				t.Fatalf("Expected error ensuring external dualstack loadbalancer in bad subnet, got: %v", result.Error)
			}
			if !IsUserError(result.Error) {
				t.Errorf("Expected to get user error if internal IPv6 subnet specified for external IPv6 service, got %v", result.Error)
			}
			if !noExternalIPv6InSubnetError.MatchString(result.Error.Error()) {
				t.Errorf("Expected error to match %v regexp, got %v", noExternalIPv6InSubnetError.String(), result.Error)
			}
		})
	}
}

func TestDualStackNetLBNetworkTier(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	testCases := []struct {
		desc        string
		ipFamilies  []v1.IPFamily
		networkTier string
		returnError bool
	}{
		{
			desc:        "Should not return error on ipv4 with Standard NetworkTier",
			ipFamilies:  []v1.IPFamily{v1.IPv4Protocol},
			networkTier: string(cloud.NetworkTierStandard),
			returnError: false,
		},
		{
			desc:        "Should not return error on ipv4 with Premium NetworkTier",
			ipFamilies:  []v1.IPFamily{v1.IPv4Protocol},
			networkTier: string(cloud.NetworkTierPremium),
			returnError: false,
		},
		{
			desc:        "Should return error on Dualstack with Standard NetworkTier",
			ipFamilies:  []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			networkTier: string(cloud.NetworkTierStandard),
			returnError: true,
		},
		{
			desc:        "Should not return error on Dualstack with Premium NetworkTier",
			ipFamilies:  []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			networkTier: string(cloud.NetworkTierPremium),
			returnError: false,
		},
	}

	for _, tc := range testCases {
		tc := tc

		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := test.NewL4NetLBRBSService(8080)
			l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

			svc.Annotations[annotations.NetworkTierAnnotationKey] = tc.networkTier
			svc.Spec.IPFamilies = tc.ipFamilies

			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if tc.returnError {
				if result.Error == nil {
					t.Fatalf("Expected an error to be returned when ensuring the external load balancer, but the call succeeded unexpectedly.")
				}
				if !IsUserError(result.Error) {
					t.Fatalf("Expected to get user error if ensuring external IPv6 service, got %v", result.Error)
				}
			} else {
				if result.Error != nil {
					t.Fatalf("Unexpected error ensuring external load balancer: %v", result.Error)
				}
			}
		})
	}
}

func TestDualStackNetLBStaticIPAnnotation(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	ipv4Address := &ga.Address{
		Name:    "ipv4-address",
		Address: "111.111.111.111",
	}
	ipv6Address := &ga.Address{
		Name:         "ipv6-address",
		Address:      "2::2",
		IpVersion:    "IPV6",
		PrefixLength: 96,
	}

	testCases := []struct {
		desc                          string
		staticAnnotationVal           string
		addressesToReserve            []*ga.Address
		expectedStaticLoadBalancerIPs []string
	}{
		{
			desc:                          "2 Reserved addresses",
			staticAnnotationVal:           "ipv4-address,ipv6-address",
			addressesToReserve:            []*ga.Address{ipv4Address, ipv6Address},
			expectedStaticLoadBalancerIPs: []string{"111.111.111.111", "2::2"},
		},
		{
			desc:                          "Addresses in annotation, but not reserved",
			staticAnnotationVal:           "ipv4-address,ipv6-address",
			addressesToReserve:            []*ga.Address{},
			expectedStaticLoadBalancerIPs: []string{},
		},
		{
			desc:                          "1 Reserved address, 1 random",
			staticAnnotationVal:           "ipv6-address",
			addressesToReserve:            []*ga.Address{ipv6Address},
			expectedStaticLoadBalancerIPs: []string{"2::2"},
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			svc := test.NewL4NetLBRBSService(8080)
			l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

			for _, addr := range tc.addressesToReserve {
				err := l4NetLB.cloud.ReserveRegionAddress(addr, l4NetLB.cloud.Region())
				if err != nil {
					t.Fatal(err)
				}
			}
			svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = tc.staticAnnotationVal
			svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}

			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			svc.Annotations = result.Annotations
			assertDualStackNetLBResources(t, l4NetLB, nodeNames)

			var gotIPs []string
			for _, ip := range result.Status.Ingress {
				gotIPs = append(gotIPs, ip.IP)
			}
			if len(gotIPs) != 2 {
				t.Errorf("Expected to get 2 addresses for RequireDualStack Service, got %v", gotIPs)
			}
			for _, expectedAddr := range tc.expectedStaticLoadBalancerIPs {
				if !slices.Contains(gotIPs, expectedAddr) {
					t.Errorf("Expected to find static address %s in load balancer IPs, got %v", expectedAddr, gotIPs)
				}
			}
			// Delete the loadbalancer
			result = l4NetLB.EnsureLoadBalancerDeleted(svc)
			if result.Error != nil {
				t.Errorf("Unexpected error deleting loadbalancer - err %v", result.Error)
			}
			assertDualStackNetLBResourcesDeleted(t, l4NetLB)

			// Verify user reserved addresses were not deleted
			for _, addr := range tc.addressesToReserve {
				cloudAddr, err := l4NetLB.cloud.GetRegionAddress(addr.Name, l4NetLB.cloud.Region())
				if err != nil || cloudAddr == nil {
					t.Errorf("Reserved address should exist after service deletion. Got addr: %v, err: %v", cloudAddr, err)
				}
			}
		})
	}
}

func TestEnsureIPv6OnlyNetLBNetworkTierChange(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	ipFamilies := []v1.IPFamily{v1.IPv6Protocol}
	svc := test.NewL4NetLBRBSDualStackService(v1.ProtocolTCP, ipFamilies, v1.ServiceExternalTrafficPolicyTypeCluster)
	svc.Annotations[annotations.NetworkTierAnnotationKey] = "Standard"
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

	// Initial Sync with Standard Tier: Expect an error - external IPv6 LoadBalancers require Premium Tier.
	result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if _, ok := result.Error.(*l4utils.UnsupportedNetworkTierError); !ok {
		t.Errorf("Expected error to be of type *l4utils.UnsupportedNetworkTierError for Stanard Tier, got %T", result.Error)
	}

	// Change network Tier to Premium, and trigger sync.
	svc.Annotations[annotations.NetworkTierAnnotationKey] = "Premium"

	// Since the previous sync failed early, no GCE resources should have been created.
	// This sync should now provision the resources correctly with Premium Tier.
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Errorf("Failed to ensure load balancer after switching to Premium, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status after switching to Premium using handler %v", l4NetLB)
	}
	l4NetLB.Service.Annotations = result.Annotations

	// This call ensures that resyncing an already correctly provisioned service
	// does not cause errors or unexpected changes
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer on the second sync, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status on the second sync using handler %v", l4NetLB)
	}

	assertNetLBResourcesIPv6Only(t, l4NetLB, nodeNames)

	l4NetLB.EnsureLoadBalancerDeleted(l4NetLB.Service)
	assertDualStackNetLBResourcesDeleted(t, l4NetLB)
}

func TestIPv6OnlyNetLBSyncIgnoresNoAnnotationResources(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	svc := test.NewL4NetLBRBSDualStackService(v1.ProtocolTCP, []v1.IPFamily{v1.IPv6Protocol}, v1.ServiceExternalTrafficPolicyTypeCluster)
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

	result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Fatalf("Initial EnsureFrontend failed: %v", result.Error)
	}
	svc.Annotations = result.Annotations

	assertNetLBResourcesIPv6Only(t, l4NetLB, nodeNames)

	annotationsToDelete := []string{
		annotations.TCPForwardingRuleIPv6Key,
		annotations.FirewallRuleIPv6Key,
		annotations.FirewallRuleForHealthcheckIPv6Key,
		annotations.BackendServiceKey,
		annotations.HealthcheckKey,
	}

	for _, annotationToDelete := range annotationsToDelete {
		delete(svc.Annotations, annotationToDelete)
	}

	l4NetLB.Service = svc

	// Run new sync. Controller should not delete resources, if they don't exist in annotation
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Fatalf("EnsureFrontend after deleting annotations failed: %v", result.Error)
	}

	// Verify IPv6 Firewall Rule was not deleted
	ipv6FWName := l4NetLB.namer.L4IPv6Firewall(l4NetLB.Service.Namespace, l4NetLB.Service.Name)
	err := verifyFirewallNotExists(l4NetLB.cloud, ipv6FWName)
	if err == nil {
		t.Errorf("firewall rule %s was deleted, expected not", ipv6FWName)
	}

	// Verify IPv6 Forwarding Rule was not deleted
	ipv6FRName := l4NetLB.ipv6FRName()
	err = verifyForwardingRuleNotExists(l4NetLB.cloud, ipv6FRName)
	if err == nil {
		t.Errorf("forwarding rule %s was deleted, expected not", ipv6FRName)
	}

	deleteResult := l4NetLB.EnsureLoadBalancerDeleted(l4NetLB.Service)
	if deleteResult.Error != nil {
		t.Errorf("EnsureLoadBalancerDeleted() resulted in an error: %v", deleteResult.Error)
	}
	// After complete deletion, IPv6 and IPv4 resources should be cleaned up, even if the were leaked
	assertDualStackNetLBResourcesDeleted(t, l4NetLB)
}

func TestEnsureExternalLoadBalancerCustomSubnetIPv6Only(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	svc := test.NewL4NetLBRBSDualStackService(v1.ProtocolTCP, []v1.IPFamily{v1.IPv6Protocol}, v1.ServiceExternalTrafficPolicyTypeCluster)
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

	result := l4NetLB.EnsureFrontend(nodeNames, l4NetLB.Service, time.Now())
	if result.Error != nil {
		t.Fatalf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	// Copy result annotations to the service, as assertion verifies that service got proper annotations.
	svc.Annotations = result.Annotations
	assertDualStackNetLBResourcesWithCustomIPv6Subnet(t, l4NetLB, nodeNames, l4NetLB.cloud.SubnetworkURL())

	// create custom subnet
	subnetKey := meta.RegionalKey("test-subnet", l4NetLB.cloud.Region())
	subnetToCreate := &ga.Subnetwork{
		Ipv6AccessType: subnetExternalIPv6AccessType,
		StackType:      "IPV6_ONLY",
	}
	err := l4NetLB.cloud.Compute().(*cloud.MockGCE).Subnetworks().Insert(context.TODO(), subnetKey, subnetToCreate)
	if err != nil {
		t.Fatalf("Failed to create subnet, error: %v", err)
	}
	svc.Annotations[annotations.CustomSubnetAnnotationKey] = "test-subnet"
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Fatalf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	svc.Annotations = result.Annotations
	assertDualStackNetLBResourcesWithCustomIPv6Subnet(t, l4NetLB, nodeNames, "test-subnet")

	// Change to a different subnet
	otherSubnetKey := meta.RegionalKey("another-subnet", l4NetLB.cloud.Region())
	err = l4NetLB.cloud.Compute().(*cloud.MockGCE).Subnetworks().Insert(context.TODO(), otherSubnetKey, subnetToCreate)
	if err != nil {
		t.Fatalf("Failed to create subnet, error: %v", err)
	}
	svc.Annotations[annotations.CustomSubnetAnnotationKey] = "another-subnet"
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Fatalf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	svc.Annotations = result.Annotations
	assertDualStackNetLBResourcesWithCustomIPv6Subnet(t, l4NetLB, nodeNames, "another-subnet")

	// remove the annotation - NetLB should revert to default subnet.
	delete(svc.Annotations, annotations.CustomSubnetAnnotationKey)
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	svc.Annotations = result.Annotations
	assertDualStackNetLBResourcesWithCustomIPv6Subnet(t, l4NetLB, nodeNames, l4NetLB.cloud.SubnetworkURL())

	// Delete the loadbalancer
	result = l4NetLB.EnsureLoadBalancerDeleted(svc)
	if result.Error != nil {
		t.Errorf("Unexpected error deleting loadbalancer - err %v", result.Error)
	}
	assertDualStackNetLBResourcesDeleted(t, l4NetLB)
}

func TestIPv6OnlyNetLBStaticIPAnnotation(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	ipv6Address := &ga.Address{
		Name:             "ipv6-address",
		Address:          "2::2",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "EXTERNAL",
		Ipv6EndpointType: "NETLB",
	}
	ipv6Address1 := &ga.Address{
		Name:             "ipv6-address1",
		Address:          "2::3",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "EXTERNAL",
		Ipv6EndpointType: "NETLB",
	}

	testCases := []struct {
		desc                         string
		staticAnnotationVal          string
		addressesToReserve           []*ga.Address
		expectedStaticLoadBalancerIP string
	}{
		{
			desc:                         "Valid static IPv6 address",
			staticAnnotationVal:          "ipv6-address",
			addressesToReserve:           []*ga.Address{ipv6Address},
			expectedStaticLoadBalancerIP: "2::2",
		},
		{
			desc:                         "Annotation with two reserved IPv6 addresses",
			staticAnnotationVal:          "ipv6-address,ipv6-address1",
			addressesToReserve:           []*ga.Address{ipv6Address, ipv6Address1},
			expectedStaticLoadBalancerIP: "2::2",
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			svc := test.NewL4NetLBRBSDualStackService(v1.ProtocolTCP, []v1.IPFamily{v1.IPv6Protocol}, v1.ServiceExternalTrafficPolicyTypeCluster)
			l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

			for _, addr := range tc.addressesToReserve {
				err := l4NetLB.cloud.ReserveRegionAddress(addr, l4NetLB.cloud.Region())
				if err != nil {
					t.Fatalf("Failed to reserve address %q: %v", addr.Name, err)
				}
			}
			svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = tc.staticAnnotationVal

			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			svc.Annotations = result.Annotations

			assertNetLBResourcesIPv6Only(t, l4NetLB, nodeNames)

			var gotIPs []string
			for _, ip := range result.Status.Ingress {
				gotIPs = append(gotIPs, ip.IP)
			}
			if len(gotIPs) != 1 {
				t.Errorf("Expected to get 1 address or SingleStack Service, got %v", gotIPs)
			}
			gotIP := gotIPs[0]

			if gotIP != tc.expectedStaticLoadBalancerIP {
				t.Errorf("Expected to find static address %s in load balancer IPs, got %s", tc.expectedStaticLoadBalancerIP, gotIP)
			} else {
				t.Logf("Got expected IP %s", gotIP)
			}

			// Delete the loadbalancer
			result = l4NetLB.EnsureLoadBalancerDeleted(svc)
			if result.Error != nil {
				t.Errorf("Unexpected error deleting loadbalancer - err %v", result.Error)
			}
			assertDualStackNetLBResourcesDeleted(t, l4NetLB)

			// Verify user reserved addresses were not deleted
			for _, addr := range tc.addressesToReserve {
				cloudAddr, err := l4NetLB.cloud.GetRegionAddress(addr.Name, l4NetLB.cloud.Region())
				if err != nil || cloudAddr == nil {
					t.Errorf("Reserved address should exist after service deletion. Got addr: %v, err: %v", cloudAddr, err)
				}
			}
		})
	}
}

// TestEnsureFrontendReservesAddressOnlyWhenRulesChange verifies that syncing an unchanged
// NetLB Service doesn't reserve (and release) its addresses, while creating the load
// balancer and re-creating a forwarding rule still do.
func TestEnsureFrontendReservesAddressOnlyWhenRulesChange(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	testCases := []struct {
		desc           string
		ipFamilies     []v1.IPFamily
		svcAnnotations map[string]string
		// wantMutations is the number of address inserts, and of deletes, when the
		// forwarding rules are created or changed: one reservation per IP family.
		wantMutations int
	}{
		{
			desc:          "ipv4",
			ipFamilies:    []v1.IPFamily{v1.IPv4Protocol},
			wantMutations: 1,
		},
		{
			desc:           "ipv4 with network tier annotation",
			ipFamilies:     []v1.IPFamily{v1.IPv4Protocol},
			svcAnnotations: map[string]string{annotations.NetworkTierAnnotationKey: string(cloud.NetworkTierStandard)},
			wantMutations:  1,
		},
		{
			desc:          "ipv6",
			ipFamilies:    []v1.IPFamily{v1.IPv6Protocol},
			wantMutations: 1,
		},
		{
			desc:          "ipv4 ipv6",
			ipFamilies:    []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			wantMutations: 2,
		},
		{
			desc:           "ipv4 ipv6 with network tier annotation",
			ipFamilies:     []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			svcAnnotations: map[string]string{annotations.NetworkTierAnnotationKey: string(cloud.NetworkTierPremium)},
			wantMutations:  2,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := test.NewL4NetLBRBSDualStackService(v1.ProtocolTCP, tc.ipFamilies, v1.ServiceExternalTrafficPolicyTypeCluster)
			maps.Copy(svc.Annotations, tc.svcAnnotations)
			l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)
			am := trackAddressMutations(l4NetLB.cloud)
			l4NetLB.cloud.Compute().(*cloud.MockGCE).MockForwardingRules.DeleteHook = assertForwardingRuleIPReservedOnDeleteHook(t, l4NetLB.cloud)

			// Creating the load balancer reserves the address(es) to pick the IP.
			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if result.Error != nil {
				t.Fatalf("EnsureFrontend() on create returned error %v, want nil", result.Error)
			}
			if inserts, deletes := am.counts(); inserts != tc.wantMutations || deletes != tc.wantMutations {
				t.Errorf("EnsureFrontend() on create made %d address inserts and %d address deletes, want %d and %d", inserts, deletes, tc.wantMutations, tc.wantMutations)
			}
			maps.Copy(svc.Annotations, result.Annotations)
			assertDualStackNetLBResources(t, l4NetLB, nodeNames)
			ipsAfterCreate := result.Status.Ingress

			// Syncing the unchanged Service must not touch addresses at all.
			am.reset()
			result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if result.Error != nil {
				t.Fatalf("EnsureFrontend() on resync returned error %v, want nil", result.Error)
			}
			if result.GCEResourceUpdate.WereAnyResourcesModified() {
				t.Errorf("EnsureFrontend() on resync modified resources: %v, want none", result.GCEResourceUpdate.String())
			}
			if inserts, deletes := am.counts(); inserts != 0 || deletes != 0 {
				t.Errorf("EnsureFrontend() on resync made %d address inserts and %d address deletes, want 0 and 0", inserts, deletes)
			}
			if !sameIngressIPs(ipsAfterCreate, result.Status.Ingress) {
				t.Errorf("EnsureFrontend() on resync changed the LoadBalancer IPs from %v to %v", ipsAfterCreate, result.Status.Ingress)
			}
			assertDualStackNetLBResources(t, l4NetLB, nodeNames)

			// Changing the ports re-creates the forwarding rule(s); the IP must be reserved meanwhile.
			am.reset()
			svc.Spec.Ports[0].Port = 8081
			result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if result.Error != nil {
				t.Fatalf("EnsureFrontend() on update returned error %v, want nil", result.Error)
			}
			if inserts, deletes := am.counts(); inserts != tc.wantMutations || deletes != tc.wantMutations {
				t.Errorf("EnsureFrontend() on update made %d address inserts and %d address deletes, want %d and %d", inserts, deletes, tc.wantMutations, tc.wantMutations)
			}
			if !sameIngressIPs(ipsAfterCreate, result.Status.Ingress) {
				t.Errorf("EnsureFrontend() on update changed the LoadBalancer IPs from %v to %v", ipsAfterCreate, result.Status.Ingress)
			}
			maps.Copy(svc.Annotations, result.Annotations)
			assertDualStackNetLBResources(t, l4NetLB, nodeNames)
		})
	}
}

// mustEnsureIPv6NetLB creates the load balancer of a single protocol IPv6 NetLB Service,
// and returns its handler and IPv6 forwarding rule.
func mustEnsureIPv6NetLB(t *testing.T) (*L4NetLB, *composite.ForwardingRule) {
	t.Helper()
	nodeNames := []string{"test-node-1"}
	svc := test.NewL4NetLBRBSDualStackService(v1.ProtocolTCP, []v1.IPFamily{v1.IPv6Protocol}, v1.ServiceExternalTrafficPolicyTypeCluster)
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)
	if result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now()); result.Error != nil {
		t.Fatalf("EnsureFrontend() returned error %v, want nil", result.Error)
	}
	fr, err := l4NetLB.forwardingRules.Get(l4NetLB.ipv6FRName())
	if err != nil || fr == nil {
		t.Fatalf("forwardingRules.Get(%q) = %v, %v, want the IPv6 forwarding rule", l4NetLB.ipv6FRName(), fr, err)
	}
	return l4NetLB, fr
}

// mustCreateIPv6AltRule creates, from the IPv6 forwarding rule fr, the L3_DEFAULT rule that
// a mixed protocol version of the Service leaves under the alternate name, with IP ip. It
// returns the rule as stored.
func mustCreateIPv6AltRule(t *testing.T, l4NetLB *L4NetLB, fr *composite.ForwardingRule, ip string) *composite.ForwardingRule {
	t.Helper()
	alt := *fr
	alt.Name = l4NetLB.l3FRName()
	alt.IPAddress = ip
	alt.IPProtocol = forwardingrules.ProtocolL3
	alt.AllPorts = true
	alt.Ports = nil
	alt.PortRange = ""
	if err := l4NetLB.forwardingRules.Create(&alt); err != nil {
		t.Fatalf("forwardingRules.Create(%q) returned error %v, want nil", alt.Name, err)
	}
	created, err := l4NetLB.forwardingRules.Get(alt.Name)
	if err != nil || created == nil {
		t.Fatalf("forwardingRules.Get(%q) = %v, %v, want the alternate rule", alt.Name, created, err)
	}
	return created
}

func mustSetupNetLBTestHandler(t *testing.T, svc *v1.Service, nodeNames []string) *L4NetLB {
	t.Helper()
	return mustSetupNetLBTestHandlerWithClusterSubnet(t, svc, nodeNames, subnetExternalIPv6AccessType)
}

// mustSetupNetLBTestHandlerWithClusterSubnet sets up an L4NetLB handler whose
// cluster subnet has the given IPv6 access type (EXTERNAL or INTERNAL).
func mustSetupNetLBTestHandlerWithClusterSubnet(t *testing.T, svc *v1.Service, nodeNames []string, clusterSubnetIPv6AccessType string) *L4NetLB {
	t.Helper()

	vals := test.DefaultTestClusterValues()
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)
	fakeGCE := getFakeGCECloud(vals)

	l4NetLBParams := &L4NetLBParams{
		Service:          svc,
		Cloud:            fakeGCE,
		Namer:            namer,
		Recorder:         record.NewFakeRecorder(100),
		DualStackEnabled: true,
		NetworkResolver:  network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4NetLB := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4NetLB.healthChecks = healthchecks.Fake(fakeGCE, l4NetLBParams.Recorder)

	if _, err := test.CreateAndInsertNodes(l4NetLB.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Fatalf("unexpected error when adding nodes %v", err)
	}

	// Create cluster subnet. Mock GCE uses test.DefaultSubnetURL.
	test.MustCreateDualStackClusterSubnet(t, l4NetLB.cloud, clusterSubnetIPv6AccessType)
	return l4NetLB
}

func TestCheckStrongSessionAffinityRequirements(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		desc                        string
		enableStrongSessionAffinity bool
		serviceAnnotations          map[string]string
		sessionAffinityType         v1.ServiceAffinity
		sessionAffinityConfig       *v1.SessionAffinityConfig
		expectError                 bool
	}{
		{
			desc:                        "strong session affinity wasn't specified",
			enableStrongSessionAffinity: false,
			serviceAnnotations:          make(map[string]string),
			sessionAffinityConfig:       &v1.SessionAffinityConfig{},
			expectError:                 false,
		},
		{
			desc:                        "strong session affinity doesn't have required flag",
			enableStrongSessionAffinity: false,
			serviceAnnotations: map[string]string{
				annotations.StrongSessionAffinityAnnotationKey: annotations.StrongSessionAffinityEnabled,
			},
			sessionAffinityType:   v1.ServiceAffinityClientIP,
			sessionAffinityConfig: &v1.SessionAffinityConfig{},
			expectError:           true,
		},
		{
			desc:                        "strong session affinity was enabled on cluster but not on service annotation",
			enableStrongSessionAffinity: true,
			serviceAnnotations:          make(map[string]string),
			sessionAffinityType:         v1.ServiceAffinityClientIP,
			sessionAffinityConfig:       &v1.SessionAffinityConfig{},
			expectError:                 false,
		},
		{
			desc:                        "strong session affinity has wrong ServiceAffinity type",
			enableStrongSessionAffinity: true,
			serviceAnnotations: map[string]string{
				annotations.StrongSessionAffinityAnnotationKey: annotations.StrongSessionAffinityEnabled,
			},
			sessionAffinityType:   v1.ServiceAffinityNone,
			sessionAffinityConfig: &v1.SessionAffinityConfig{ClientIP: &v1.ClientIPConfig{TimeoutSeconds: ptr.To[int32](minStrongSessionAffinityIdleTimeout)}},
			expectError:           true,
		},
		{
			desc:                        "strong session affinity has wrong timeout type",
			enableStrongSessionAffinity: true,
			serviceAnnotations: map[string]string{
				annotations.StrongSessionAffinityAnnotationKey: annotations.StrongSessionAffinityEnabled,
			},
			sessionAffinityType:   v1.ServiceAffinityClientIP,
			sessionAffinityConfig: &v1.SessionAffinityConfig{ClientIP: &v1.ClientIPConfig{TimeoutSeconds: ptr.To[int32](maxSessionAffinityIdleTimeout + 1)}},
			expectError:           true,
		},
		{
			desc:                        "strong session affinity has empty ClientIPConfig",
			enableStrongSessionAffinity: true,
			serviceAnnotations: map[string]string{
				annotations.StrongSessionAffinityAnnotationKey: annotations.StrongSessionAffinityEnabled,
			},
			sessionAffinityType:   v1.ServiceAffinityClientIP,
			sessionAffinityConfig: &v1.SessionAffinityConfig{ClientIP: &v1.ClientIPConfig{}},
			expectError:           true,
		},
		{
			desc:                        "strong session affinity has nil SessionAffinityConfig",
			enableStrongSessionAffinity: true,
			serviceAnnotations: map[string]string{
				annotations.StrongSessionAffinityAnnotationKey: annotations.StrongSessionAffinityEnabled,
			},
			sessionAffinityType:   v1.ServiceAffinityClientIP,
			sessionAffinityConfig: nil,
			expectError:           true,
		},
		{
			desc:                        "strong session affinity set up is correct",
			enableStrongSessionAffinity: true,
			serviceAnnotations: map[string]string{
				annotations.StrongSessionAffinityAnnotationKey: annotations.StrongSessionAffinityEnabled,
			},
			sessionAffinityType:   v1.ServiceAffinityClientIP,
			sessionAffinityConfig: &v1.SessionAffinityConfig{ClientIP: &v1.ClientIPConfig{TimeoutSeconds: ptr.To[int32](minStrongSessionAffinityIdleTimeout)}},
			expectError:           false,
		},
	}
	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			service := test.NewL4NetLBRBSService(8080)
			for key, val := range tc.serviceAnnotations {
				service.Annotations[key] = val
			}
			service.Spec.SessionAffinity = tc.sessionAffinityType
			service.Spec.SessionAffinityConfig = tc.sessionAffinityConfig
			l4netlb := NewL4NetLB(&L4NetLBParams{
				Service:                      service,
				StrongSessionAffinityEnabled: tc.enableStrongSessionAffinity,
			}, klog.TODO())

			err := l4netlb.checkStrongSessionAffinityRequirements()
			if tc.expectError != (err != nil) {
				t.Errorf("checkStrongSessionAffinityRequirements returned (%v) but WasErrorExpected=%v", err, tc.expectError)
			}
		})
	}
}

func ensureLoadBalancer(port int, vals gce.TestClusterValues, fakeGCE *gce.Cloud, t *testing.T) (*v1.Service, *L4NetLB) {
	svc := test.NewL4NetLBRBSService(port)
	namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))
	emptyNodes := []string{}

	l4NetLBParams := &L4NetLBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4NetLB := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4NetLB.healthChecks = healthchecks.Fake(fakeGCE, l4NetLBParams.Recorder)

	result := l4NetLB.EnsureFrontend(emptyNodes, svc, time.Now())
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4NetLB)
	}
	l4NetLB.Service.Annotations = result.Annotations
	assertNetLBResources(t, l4NetLB, emptyNodes)
	return svc, l4NetLB
}

func assertNetLBResourcesDeleted(t *testing.T, l4netlb *L4NetLB) {
	t.Helper()

	nodesFwName := l4netlb.namer.L4Firewall(l4netlb.Service.Namespace, l4netlb.Service.Name)
	hcFwNameShared := l4netlb.namer.L4HealthCheckFirewall(l4netlb.Service.Namespace, l4netlb.Service.Name, true)
	hcFwNameNonShared := l4netlb.namer.L4HealthCheckFirewall(l4netlb.Service.Namespace, l4netlb.Service.Name, false)

	fwNames := []string{
		nodesFwName,
		hcFwNameShared,
		hcFwNameNonShared,
	}

	for _, fwName := range fwNames {
		err := verifyFirewallNotExists(l4netlb.cloud, fwName)
		if err != nil {
			t.Errorf("verifyFirewallNotExists(_, %s) returned error %v, want nil", fwName, err)
		}
	}

	frName := l4netlb.frName()
	err := verifyForwardingRuleNotExists(l4netlb.cloud, frName)
	if err != nil {
		t.Errorf("verifyForwardingRuleNotExists(_, %s) returned error %v, want nil", frName, err)
	}

	hcNameShared := l4netlb.namer.L4HealthCheck(l4netlb.Service.Namespace, l4netlb.Service.Name, true)
	err = verifyHealthCheckNotExists(l4netlb.cloud, hcNameShared, meta.Regional, klog.TODO())
	if err != nil {
		t.Errorf("verifyHealthCheckNotExists(_, %s)", hcNameShared)
	}

	hcNameNonShared := l4netlb.namer.L4HealthCheck(l4netlb.Service.Namespace, l4netlb.Service.Name, false)
	err = verifyHealthCheckNotExists(l4netlb.cloud, hcNameNonShared, meta.Regional, klog.TODO())
	if err != nil {
		t.Errorf("verifyHealthCheckNotExists(_, %s)", hcNameNonShared)
	}

	err = verifyBackendServiceNotExists(l4netlb.cloud, nodesFwName)
	if err != nil {
		t.Errorf("verifyBackendServiceNotExists(_, %s)", nodesFwName)
	}

	err = verifyAddressNotExists(l4netlb.cloud, frName)
	if err != nil {
		t.Errorf("verifyAddressNotExists(_, %s)", frName)
	}
}

func assertDualStackNetLBResourcesDeleted(t *testing.T, l4netlb *L4NetLB) {
	t.Helper()

	err := verifyNetLBCommonDualStackResourcesDeleted(l4netlb)
	if err != nil {
		t.Errorf("verifyNetLBCommonDualStackResourcesDeleted(_) returned erorr %v, want nil", err)
	}

	err = verifyNetLBIPv4ResourcesDeletedOnSync(l4netlb)
	if err != nil {
		t.Errorf("verifyNetLBIPv4ResourcesDeletedOnSync(_) returned erorr %v, want nil", err)
	}

	err = verifyNetLBIPv6ResourcesDeletedOnSync(l4netlb)
	if err != nil {
		t.Errorf("verifyNetLBIPv6ResourcesDeletedOnSync(_) returned erorr %v, want nil", err)
	}

	// Check health check firewalls separately, because we don't clean them on sync, only on final deletion
	ipv4HcFwNameShared := l4netlb.namer.L4HealthCheckFirewall(l4netlb.Service.Namespace, l4netlb.Service.Name, true)
	ipv6HcFwNameShared := l4netlb.namer.L4IPv6HealthCheckFirewall(l4netlb.Service.Namespace, l4netlb.Service.Name, true)
	ipv4HcFwNameNonShared := l4netlb.namer.L4HealthCheckFirewall(l4netlb.Service.Namespace, l4netlb.Service.Name, false)
	ipv6HcFwNameNonShared := l4netlb.namer.L4IPv6HealthCheckFirewall(l4netlb.Service.Namespace, l4netlb.Service.Name, false)

	fwNames := []string{
		ipv4HcFwNameShared,
		ipv4HcFwNameNonShared,
		ipv6HcFwNameShared,
		ipv6HcFwNameNonShared,
	}

	for _, fwName := range fwNames {
		err = verifyFirewallNotExists(l4netlb.cloud, fwName)
		if err != nil {
			t.Errorf("verifyFirewallNotExists(_, %s) returned error %v, want nil", fwName, err)
		}
	}
}

func TestWeightedNetLB(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		desc                     string
		addAnnotationForWeighted bool
		weightedFlagEnabled      bool
		externalTrafficPolicy    v1.ServiceExternalTrafficPolicy
		wantLocalityLBPolicy     backends.LocalityLBPolicyType
	}{
		{
			desc:                     "Flag enabled, Service with weighted annotation, externalTrafficPolicy local",
			addAnnotationForWeighted: true,
			weightedFlagEnabled:      true,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeLocal,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyWeightedMaglev,
		},
		{
			desc:                     "Flag enabled, NO weighted annotation, externalTrafficPolicy local",
			addAnnotationForWeighted: false,
			weightedFlagEnabled:      true,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeLocal,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyMaglev,
		},
		{
			desc:                     "Flag DISABLED, Service with weighted annotation, externalTrafficPolicy local",
			addAnnotationForWeighted: true,
			weightedFlagEnabled:      false,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeLocal,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyDefault,
		},
		{
			desc:                     "Flag enabled, Service with weighted annotation and externalTrafficPolicy CLUSTER",
			addAnnotationForWeighted: true,
			weightedFlagEnabled:      true,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeCluster,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyMaglev,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			svc := test.NewL4NetLBRBSService(8080)
			svc.Spec.ExternalTrafficPolicy = tc.externalTrafficPolicy
			if tc.addAnnotationForWeighted {
				svc.Annotations[annotations.WeightedL4AnnotationKey] = annotations.WeightedL4AnnotationPodsPerNode
			}

			nodeNames := []string{"test-node-1"}

			l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)
			l4NetLB.enableWeightedLB = tc.weightedFlagEnabled

			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if result.Error != nil {
				t.Fatalf("Failed to ensure loadBalancer, err %v", result.Error)
			}

			backendServiceName := l4NetLB.namer.L4Backend(l4NetLB.Service.Namespace, l4NetLB.Service.Name)
			key := meta.RegionalKey(backendServiceName, l4NetLB.cloud.Region())
			bs, err := composite.GetBackendService(l4NetLB.cloud, key, meta.VersionGA, klog.TODO())
			if err != nil {
				t.Fatalf("failed to read BackendService, %v", err)
			}

			if bs.LocalityLbPolicy != string(tc.wantLocalityLBPolicy) {
				t.Errorf("Unexpected BackendService LocalityLbPolicy value, got: %v, want: %v", bs.LocalityLbPolicy, tc.wantLocalityLBPolicy)
			}

			isWeightedLBPodsPerNode := l4NetLB.isWeightedLBPodsPerNode()
			if tc.weightedFlagEnabled && tc.addAnnotationForWeighted && tc.externalTrafficPolicy == v1.ServiceExternalTrafficPolicyTypeLocal && !isWeightedLBPodsPerNode {
				t.Errorf("Expected isWeightedLBPodsPerNode() to return true for Service with weighted load balancing enabled")
			}
		})
	}
}

func TestDisableNetLBIngressFirewall(t *testing.T) {
	t.Parallel()
	fakeGCE := getFakeGCECloud(gce.DefaultTestClusterValues())
	nodeNames := []string{"test-node-1"}
	// create a test VM so that target tags can be found
	createVMInstanceWithTag(t, fakeGCE, "test-node-1", "test-node-1")

	svc := test.NewL4NetLBRBSService(8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4netlbParams := &L4NetLBParams{
		Service:                          svc,
		Cloud:                            fakeGCE,
		Namer:                            namer,
		DisableNodesFirewallProvisioning: true,
	}
	l4netlb := NewL4NetLB(l4netlbParams, klog.TODO())
	syncResult := &L4NetLBSyncResult{
		Annotations: make(map[string]string),
	}

	l4netlb.ensureIPv4NodesFirewall(nodeNames, "10.0.0.7", syncResult)
	if syncResult.Error != nil {
		t.Fatalf("ensureIPv4NodesFirewall() error %+v", syncResult)
	}

	ipv4FirewallName := l4netlb.namer.L4Firewall(l4netlb.Service.Namespace, l4netlb.Service.Name)
	err := verifyFirewallNotExists(l4netlb.cloud, ipv4FirewallName)
	if err != nil {
		t.Errorf("verifyFirewallNotExists(_, %s) for IPv4 NetLB firewall returned error %v, want nil", ipv4FirewallName, err)
	}

	l4netlb.ensureIPv6NodesFirewall("2001:db8::ff00:42:8329", nodeNames, syncResult)
	if syncResult.Error != nil {
		t.Fatalf("ensureIPv6NodesFirewall() error %+v", syncResult)
	}
	ipv6firewallName := l4netlb.namer.L4IPv6Firewall(l4netlb.Service.Namespace, l4netlb.Service.Name)
	err = verifyFirewallNotExists(l4netlb.cloud, ipv6firewallName)
	if err != nil {
		t.Errorf("verifyFirewallNotExists(_, %s) for IPv6 NetLB firewall returned error %v, want nil", ipv6firewallName, err)
	}
}

func verifyNetLBCommonDualStackResourcesDeleted(l4netlb *L4NetLB) error {
	backendServiceName := l4netlb.namer.L4Backend(l4netlb.Service.Namespace, l4netlb.Service.Name)

	err := verifyBackendServiceNotExists(l4netlb.cloud, backendServiceName)
	if err != nil {
		return fmt.Errorf("verifyBackendServiceNotExists(_, %s)", backendServiceName)
	}

	hcNameShared := l4netlb.namer.L4HealthCheck(l4netlb.Service.Namespace, l4netlb.Service.Name, true)
	err = verifyHealthCheckNotExists(l4netlb.cloud, hcNameShared, meta.Regional, klog.TODO())
	if err != nil {
		return fmt.Errorf("verifyHealthCheckNotExists(_, %s)", hcNameShared)
	}

	hcNameNonShared := l4netlb.namer.L4HealthCheck(l4netlb.Service.Namespace, l4netlb.Service.Name, false)
	err = verifyHealthCheckNotExists(l4netlb.cloud, hcNameNonShared, meta.Regional, klog.TODO())
	if err != nil {
		return fmt.Errorf("verifyHealthCheckNotExists(_, %s)", hcNameNonShared)
	}

	err = verifyAddressNotExists(l4netlb.cloud, backendServiceName)
	if err != nil {
		return fmt.Errorf("verifyAddressNotExists(_, %s)", backendServiceName)
	}
	return nil
}

func assertNetLBResources(t *testing.T, l4NetLB *L4NetLB, nodeNames []string) {
	t.Helper()

	err := verifyNetLBIPv4NodesFirewall(l4NetLB, nodeNames)
	if err != nil {
		t.Errorf("verifyNetLBIPv4NodesFirewall(_, %v) returned error %v, want nil", nodeNames, err)
	}

	err = verifyNetLBIPv4HealthCheckFirewall(l4NetLB, nodeNames)
	if err != nil {
		t.Errorf("verifyNetLBIPv4HealthCheckFirewall(_, %v) returned error %v, want nil", nodeNames, err)
	}

	// Check that HealthCheck is created
	healthcheck, err := getAndVerifyNetLBHealthCheck(l4NetLB)
	if err != nil {
		t.Errorf("getAndVerifyNetLBHealthCheck(_) returned error %v, want nil", err)
	}

	backendService, err := getAndVerifyNetLBBackendService(l4NetLB, healthcheck)
	if err != nil {
		t.Errorf("getAndVerifyNetLBBackendService(_, %v) returned error %v, want nil", healthcheck, err)
	}

	err = verifyNetLBIPv4ForwardingRule(l4NetLB, backendService.SelfLink)
	if err != nil {
		t.Errorf("verifyNetLBIPv4ForwardingRule(_, %s) returned error %v, want nil", backendService.SelfLink, err)
	}

	expectedAnnotations := buildExpectedNetLBAnnotations(l4NetLB)
	if !reflect.DeepEqual(expectedAnnotations, l4NetLB.Service.Annotations) {
		diff := cmp.Diff(expectedAnnotations, l4NetLB.Service.Annotations)
		t.Errorf("Expected annotations %v, got %v, diff %v", expectedAnnotations, l4NetLB.Service.Annotations, diff)
	}
}

func assertDualStackNetLBResources(t *testing.T, l4NetLB *L4NetLB, nodeNames []string) {
	t.Helper()
	assertDualStackNetLBResourcesWithCustomIPv6Subnet(t, l4NetLB, nodeNames, l4NetLB.cloud.SubnetworkURL())
}

func assertDualStackNetLBResourcesWithCustomIPv6Subnet(t *testing.T, l4NetLB *L4NetLB, nodeNames []string, expectedIPv6Subnet string) {
	t.Helper()

	if annotations.FromService(l4NetLB.Service).GetIPCollectionV6() != "" {
		expectedIPv6Subnet = ""
	}

	// Check that HealthCheck is created
	healthCheck, err := getAndVerifyNetLBHealthCheck(l4NetLB)
	if err != nil {
		t.Errorf("getAndVerifyNetLBHealthCheck(_) returned error %v, want nil", err)
	}

	backendService, err := getAndVerifyNetLBBackendService(l4NetLB, healthCheck)
	if err != nil {
		t.Fatalf("getAndVerifyNetLBBackendService(_, %v) returned error %v, want nil", healthCheck, err)
	}

	if l4utils.NeedsIPv4(l4NetLB.Service) {
		err = verifyNetLBIPv4ForwardingRule(l4NetLB, backendService.SelfLink)
		if err != nil {
			t.Errorf("verifyNetLBIPv4ForwardingRule(_, %s) returned error %v, want nil", backendService.SelfLink, err)
		}

		err = verifyNetLBIPv4NodesFirewall(l4NetLB, nodeNames)
		if err != nil {
			t.Errorf("verifyNetLBIPv4NodesFirewall(_, %v) returned error %v, want nil", nodeNames, err)
		}

		err = verifyNetLBIPv4HealthCheckFirewall(l4NetLB, nodeNames)
		if err != nil {
			t.Errorf("verifyNetLBIPv4HealthCheckFirewall(_, %v) returned error %v, want nil", nodeNames, err)
		}
	} else {
		err = verifyNetLBIPv4ResourcesDeletedOnSync(l4NetLB)
		if err != nil {
			t.Errorf("verifyNetLBIPv4ResourcesDeletedOnSync(_) returned error %v, want nil", err)
		}
	}
	if l4utils.NeedsIPv6(l4NetLB.Service) {
		err = verifyNetLBIPv6ForwardingRule(l4NetLB, backendService.SelfLink, expectedIPv6Subnet)
		if err != nil {
			t.Errorf("verifyNetLBIPv6ForwardingRule(_, %s) returned error %v, want nil", backendService.SelfLink, err)
		}

		err = verifyNetLBIPv6NodesFirewall(l4NetLB, nodeNames)
		if err != nil {
			t.Errorf("verifyNetLBIPv6NodesFirewall(_, %v) returned error %v, want nil", nodeNames, err)
		}

		err = verifyNetLBIPv6HealthCheckFirewall(l4NetLB, nodeNames)
		if err != nil {
			t.Errorf("verifyNetLBIPv6HealthCheckFirewall(_, %v) returned error %v, want nil", nodeNames, err)
		}
	} else {
		err = verifyNetLBIPv6ResourcesDeletedOnSync(l4NetLB)
		if err != nil {
			t.Errorf("verifyNetLBIPv6ResourcesDeletedOnSync(_) returned error %v, want nil", err)
		}
	}

	expectedAnnotations := buildExpectedNetLBAnnotations(l4NetLB)
	if !reflect.DeepEqual(expectedAnnotations, l4NetLB.Service.Annotations) {
		diff := cmp.Diff(expectedAnnotations, l4NetLB.Service.Annotations)
		t.Errorf("Expected annotations %v, got %v, diff %v", expectedAnnotations, l4NetLB.Service.Annotations, diff)
	}
}

func assertNetLBResourcesIPv6Only(t *testing.T, l4NetLB *L4NetLB, nodeNames []string) {
	t.Helper()

	// assert IPv4 resources are not created in this mode
	err := verifyNetLBIPv4ResourcesDeletedOnSync(l4NetLB)
	if err != nil {
		t.Errorf("verifyNetLBIPv4ResourcesDeletedOnSync(_) returned error %v, want no IPv4 resources", err)
	}

	// also check for IPv4 Healthcheck Firewall
	isSharedHC := !servicehelper.RequestsOnlyLocalTraffic(l4NetLB.Service)
	hcFwName := l4NetLB.namer.L4HealthCheckFirewall(l4NetLB.Service.Namespace, l4NetLB.Service.Name, isSharedHC)

	if err := verifyFirewallNotExists(l4NetLB.cloud, hcFwName); err != nil {
		t.Errorf("verifyFirewallNotExists(_, %s) for IPv4 HC FW returned error %v, want nil", hcFwName, err)
	}

	// check for resources
	healthcheck, err := getAndVerifyNetLBHealthCheck(l4NetLB)
	if err != nil {
		t.Errorf("getAndVerifyNetLBHealthCheck(_) = %v, want nil", err)
	}

	backendService, err := getAndVerifyNetLBBackendService(l4NetLB, healthcheck)
	if err != nil {
		t.Errorf("getAndVerifyNetLBBackendService(_, %v) = %v, want nil", healthcheck, err)
	}

	expectedIPv6Subnet := l4NetLB.cloud.SubnetworkURL()
	if annotations.FromService(l4NetLB.Service).GetIPCollectionV6() != "" {
		expectedIPv6Subnet = ""
	}
	if err := verifyNetLBIPv6ForwardingRule(l4NetLB, backendService.SelfLink, expectedIPv6Subnet); err != nil {
		t.Errorf("verifyNetLBIPv6ForwardingRule() = %v, want nil", err)
	}

	if err := verifyNetLBIPv6HealthCheckFirewall(l4NetLB, nodeNames); err != nil {
		t.Errorf("verifyNetLBIPv6HealthCheckFirewall() = %v, want nil", err)
	}

	if err := verifyNetLBIPv6NodesFirewall(l4NetLB, nodeNames); err != nil {
		t.Errorf("verifyNetLBIPv6NodesFirewall() = %v, want nil", err)
	}

	expectedAnnotations := buildExpectedNetLBAnnotations(l4NetLB)
	if diff := cmp.Diff(expectedAnnotations, l4NetLB.Service.Annotations); diff != "" {
		t.Errorf("Unexpected annotations (-want +got):\n%s", diff)
	}
}

func verifyNetLBIPv4NodesFirewall(l4netlb *L4NetLB, nodeNames []string) error {
	fwName := l4netlb.namer.L4Firewall(l4netlb.Service.Namespace, l4netlb.Service.Name)
	fwDesc, err := utils.MakeL4LBServiceDescription(utils.ServiceKeyFunc(l4netlb.Service.Namespace, l4netlb.Service.Name), "", meta.VersionGA, false, utils.XLB)
	if err != nil {
		return fmt.Errorf("failed to create description for resources, err %w", err)
	}

	sourceRanges, err := l4utils.IPv4ServiceSourceRanges(l4netlb.Service)
	if err != nil {
		return fmt.Errorf("servicehelper.GetLoadBalancerSourceRanges(%+v) returned error %v, want nil", l4netlb.Service, err)
	}
	return verifyFirewall(l4netlb.cloud, nodeNames, fwName, fwDesc, sourceRanges, l4netlb.networkInfo.NetworkURL)
}

func verifyNetLBIPv6NodesFirewall(l4netlb *L4NetLB, nodeNames []string) error {
	ipv6FirewallName := l4netlb.namer.L4IPv6Firewall(l4netlb.Service.Namespace, l4netlb.Service.Name)

	fwDesc, err := utils.MakeL4LBServiceDescription(utils.ServiceKeyFunc(l4netlb.Service.Namespace, l4netlb.Service.Name), "", meta.VersionGA, false, utils.XLB)
	if err != nil {
		return fmt.Errorf("failed to create description for resources, err %w", err)
	}

	sourceRanges, err := l4utils.IPv6ServiceSourceRanges(l4netlb.Service)
	if err != nil {
		return fmt.Errorf("servicehelper.GetLoadBalancerSourceRanges(%+v) returned error %v, want nil", l4netlb.Service, err)
	}
	return verifyFirewall(l4netlb.cloud, nodeNames, ipv6FirewallName, fwDesc, sourceRanges, l4netlb.networkInfo.NetworkURL)
}

func verifyNetLBIPv4HealthCheckFirewall(l4netlb *L4NetLB, nodeNames []string) error {
	isSharedHC := !servicehelper.RequestsOnlyLocalTraffic(l4netlb.Service) && l4netlb.networkInfo.IsDefault

	hcFwName := l4netlb.namer.L4HealthCheckFirewall(l4netlb.Service.Namespace, l4netlb.Service.Name, isSharedHC)
	hcFwDesc, err := utils.MakeL4LBFirewallDescription(utils.ServiceKeyFunc(l4netlb.Service.Namespace, l4netlb.Service.Name), "", meta.VersionGA, isSharedHC)
	if err != nil {
		return fmt.Errorf("failed to calculate decsription for health check for service %v, error %v", l4netlb.Service, err)
	}

	return verifyFirewall(l4netlb.cloud, nodeNames, hcFwName, hcFwDesc, gce.L4LoadBalancerSrcRanges(), l4netlb.networkInfo.NetworkURL)
}

func verifyNetLBIPv6HealthCheckFirewall(l4netlb *L4NetLB, nodeNames []string) error {
	isSharedHC := !servicehelper.RequestsOnlyLocalTraffic(l4netlb.Service)

	ipv6hcFwName := l4netlb.namer.L4IPv6HealthCheckFirewall(l4netlb.Service.Namespace, l4netlb.Service.Name, isSharedHC)
	hcFwDesc, err := utils.MakeL4LBFirewallDescription(utils.ServiceKeyFunc(l4netlb.Service.Namespace, l4netlb.Service.Name), "", meta.VersionGA, isSharedHC)
	if err != nil {
		return fmt.Errorf("failed to calculate decsription for health check for service %v, error %v", l4netlb.Service, err)
	}

	expectedIPv6Ranges := []string{healthchecks.L4NetLBIPv6HCRange}
	if isSharedHC {
		expectedIPv6Ranges = []string{healthchecks.L4ILBIPv6HCRange, healthchecks.L4NetLBIPv6HCRange}
	}
	return verifyFirewall(l4netlb.cloud, nodeNames, ipv6hcFwName, hcFwDesc, expectedIPv6Ranges, l4netlb.networkInfo.NetworkURL)
}

func getAndVerifyNetLBHealthCheck(l4netlb *L4NetLB) (*composite.HealthCheck, error) {
	isSharedHC := !servicehelper.RequestsOnlyLocalTraffic(l4netlb.Service)
	hcName := l4netlb.namer.L4HealthCheck(l4netlb.Service.Namespace, l4netlb.Service.Name, isSharedHC)

	healthcheck, err := composite.GetHealthCheck(l4netlb.cloud, meta.RegionalKey(hcName, l4netlb.cloud.Region()), meta.VersionGA, klog.TODO())
	if err != nil {
		return nil, fmt.Errorf("failed to fetch healthcheck %s - err %w", hcName, err)
	}

	if healthcheck.Name != hcName {
		return nil, fmt.Errorf("unexpected name for healthcheck '%s' - expected '%s'", healthcheck.Name, hcName)
	}

	expectedDesc, err := utils.MakeL4LBServiceDescription(utils.ServiceKeyFunc(l4netlb.Service.Namespace, l4netlb.Service.Name), "", meta.VersionGA, isSharedHC, utils.XLB)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate Health Check description")
	}
	if healthcheck.Description != expectedDesc {
		return nil, fmt.Errorf("unexpected description in healthcheck - Expected %s, Got %s", healthcheck.Description, expectedDesc)
	}
	return healthcheck, nil
}

func getAndVerifyNetLBBackendService(l4netlb *L4NetLB, healthCheck *composite.HealthCheck) (*composite.BackendService, error) {
	backendServiceName := l4netlb.namer.L4Backend(l4netlb.Service.Namespace, l4netlb.Service.Name)
	key := meta.RegionalKey(backendServiceName, l4netlb.cloud.Region())
	bs, err := composite.GetBackendService(l4netlb.cloud, key, meta.VersionGA, klog.TODO())
	if err != nil {
		return nil, fmt.Errorf("failed to fetch backend service %s - err %w", backendServiceName, err)
	}
	proto := utils.GetProtocol(l4netlb.Service.Spec.Ports)
	if bs.Protocol != string(proto) {
		return nil, fmt.Errorf("unexpected protocol '%s' for backend service %v", bs.Protocol, bs)
	}
	backendServiceLink := cloud.SelfLink(meta.VersionGA, l4netlb.cloud.ProjectID(), "backendServices", key)
	if bs.SelfLink != backendServiceLink {
		return nil, fmt.Errorf("unexpected self link in backend service - Expected %s, Got %s", bs.SelfLink, backendServiceLink)
	}

	resourceDesc, err := utils.MakeL4LBServiceDescription(utils.ServiceKeyFunc(l4netlb.Service.Namespace, l4netlb.Service.Name), "", meta.VersionGA, false, utils.XLB)
	if err != nil {
		return nil, fmt.Errorf("failed to create description for resources, err %w", err)
	}
	if bs.Description != resourceDesc {
		return nil, fmt.Errorf("unexpected description in backend service - Expected %s, Got %s", bs.Description, resourceDesc)
	}
	if !utils.EqualStringSets(bs.HealthChecks, []string{healthCheck.SelfLink}) {
		return nil, fmt.Errorf("unexpected healthcheck reference '%v' in backend service, expected '%s'", bs.HealthChecks,
			healthCheck.SelfLink)
	}
	return bs, nil
}

func verifyNetLBIPv4ForwardingRule(l4netlb *L4NetLB, backendServiceLink string) error {
	frName := l4netlb.frName()
	return verifyNetLBForwardingRule(l4netlb, frName, backendServiceLink, "")
}

func verifyNetLBIPv6ForwardingRule(l4netlb *L4NetLB, backendServiceLink string, expectedSubnet string) error {
	ipv6FrName := l4netlb.ipv6FRName()
	return verifyNetLBForwardingRule(l4netlb, ipv6FrName, backendServiceLink, expectedSubnet)
}

func verifyNetLBForwardingRule(l4netlb *L4NetLB, frName string, backendServiceLink string, expectedSubnet string) error {
	fwdRule, err := composite.GetForwardingRule(l4netlb.cloud, meta.RegionalKey(frName, l4netlb.cloud.Region()), meta.VersionGA, klog.TODO())
	if err != nil {
		return fmt.Errorf("failed to fetch forwarding rule %s - err %w", frName, err)
	}
	if fwdRule.Name != frName {
		return fmt.Errorf("unexpected name for forwarding rule '%s' - expected '%s'", fwdRule.Name, frName)
	}
	if fwdRule.LoadBalancingScheme != string(cloud.SchemeExternal) {
		return fmt.Errorf("unexpected LoadBalancingScheme for forwarding rule '%s' - expected '%s'", fwdRule.LoadBalancingScheme, cloud.SchemeExternal)
	}

	proto := utils.GetProtocol(l4netlb.Service.Spec.Ports)
	if fwdRule.IPProtocol != string(proto) {
		return fmt.Errorf("unexpected protocol '%s' for forwarding rule %v", fwdRule.IPProtocol, fwdRule)
	}

	if fwdRule.BackendService != backendServiceLink {
		return fmt.Errorf("unexpected backend service link '%s' for forwarding rule, expected '%s'", fwdRule.BackendService, backendServiceLink)
	}

	serviceNetTier, _ := annotations.NetworkTier(l4netlb.Service)
	if fwdRule.NetworkTier != serviceNetTier.ToGCEValue() {
		return fmt.Errorf("unexpected network tier '%s' for forwarding rule, expected '%s'", fwdRule.NetworkTier, serviceNetTier.ToGCEValue())
	}

	addr, err := l4netlb.cloud.GetRegionAddress(frName, l4netlb.cloud.Region())
	if err == nil || addr != nil {
		return fmt.Errorf("expected error when looking up ephemeral address, got %v", addr)
	}

	if !strings.HasSuffix(fwdRule.Subnetwork, expectedSubnet) {
		return fmt.Errorf("fwdRule.Subnetwork = %s, expectedSubnet = %s. Exepected suffixes to match", fwdRule.Subnetwork, expectedSubnet)
	}

	return nil
}

// we don't delete ipv4 health check firewall on sync
func verifyNetLBIPv4ResourcesDeletedOnSync(l4netlb *L4NetLB) error {
	ipv4FwName := l4netlb.namer.L4Backend(l4netlb.Service.Namespace, l4netlb.Service.Name)
	err := verifyFirewallNotExists(l4netlb.cloud, ipv4FwName)
	if err != nil {
		return fmt.Errorf("verifyFirewallNotExists(_, %s) returned error %w, want nil", ipv4FwName, err)
	}

	ipv4FrName := l4netlb.frName()
	err = verifyForwardingRuleNotExists(l4netlb.cloud, ipv4FrName)
	if err != nil {
		return fmt.Errorf("verifyForwardingRuleNotExists(_, %s) returned error %w, want nil", ipv4FrName, err)
	}

	addressName := ipv4FwName
	err = verifyAddressNotExists(l4netlb.cloud, addressName)
	if err != nil {
		return fmt.Errorf("verifyAddressNotExists(_, %s)", addressName)
	}

	return nil
}

// we don't delete ipv6 health check firewall on sync
func verifyNetLBIPv6ResourcesDeletedOnSync(l4netlb *L4NetLB) error {
	ipv6FwName := l4netlb.namer.L4IPv6Firewall(l4netlb.Service.Namespace, l4netlb.Service.Name)
	err := verifyFirewallNotExists(l4netlb.cloud, ipv6FwName)
	if err != nil {
		return fmt.Errorf("verifyFirewallNotExists(_, %s) returned error %w, want nil", ipv6FwName, err)
	}

	ipv6FrName := l4netlb.ipv6FRName()
	err = verifyForwardingRuleNotExists(l4netlb.cloud, ipv6FrName)
	if err != nil {
		return fmt.Errorf("verifyForwardingRuleNotExists(_, %s) returned error %w, want nil", ipv6FrName, err)
	}

	return nil
}

func buildExpectedNetLBAnnotations(l4netlb *L4NetLB) map[string]string {
	isSharedHC := !servicehelper.RequestsOnlyLocalTraffic(l4netlb.Service)
	proto := utils.GetProtocol(l4netlb.Service.Spec.Ports)

	backendName := l4netlb.namer.L4Backend(l4netlb.Service.Namespace, l4netlb.Service.Name)
	hcName := l4netlb.namer.L4HealthCheck(l4netlb.Service.Namespace, l4netlb.Service.Name, isSharedHC)

	expectedAnnotations := map[string]string{
		annotations.BackendServiceKey: backendName,
		annotations.HealthcheckKey:    hcName,
	}

	isSharedHCFW := isSharedHC && l4netlb.networkInfo.IsDefault
	if l4utils.NeedsIPv4(l4netlb.Service) {
		hcFwName := l4netlb.namer.L4HealthCheckFirewall(l4netlb.Service.Namespace, l4netlb.Service.Name, isSharedHCFW)

		expectedAnnotations[annotations.FirewallRuleForHealthcheckKey] = hcFwName
		expectedAnnotations[annotations.FirewallRuleKey] = backendName

		ipv4FRName := l4netlb.frName()
		if proto == v1.ProtocolTCP {
			expectedAnnotations[annotations.TCPForwardingRuleKey] = ipv4FRName
		} else {
			expectedAnnotations[annotations.UDPForwardingRuleKey] = ipv4FRName
		}
	}
	if l4utils.NeedsIPv6(l4netlb.Service) {
		ipv6hcFwName := l4netlb.namer.L4IPv6HealthCheckFirewall(l4netlb.Service.Namespace, l4netlb.Service.Name, isSharedHCFW)
		ipv6FirewallName := l4netlb.namer.L4IPv6Firewall(l4netlb.Service.Namespace, l4netlb.Service.Name)

		expectedAnnotations[annotations.FirewallRuleForHealthcheckIPv6Key] = ipv6hcFwName
		expectedAnnotations[annotations.FirewallRuleIPv6Key] = ipv6FirewallName

		ipv6FRName := l4netlb.ipv6FRName()
		if proto == v1.ProtocolTCP {
			expectedAnnotations[annotations.TCPForwardingRuleIPv6Key] = ipv6FRName
		} else {
			expectedAnnotations[annotations.UDPForwardingRuleIPv6Key] = ipv6FRName
		}
	}
	if val, ok := l4netlb.Service.Annotations[annotations.CustomSubnetAnnotationKey]; ok {
		expectedAnnotations[annotations.CustomSubnetAnnotationKey] = val
	}
	if val, ok := l4netlb.Service.Annotations[annotations.NetworkTierAnnotationKey]; ok {
		expectedAnnotations[annotations.NetworkTierAnnotationKey] = val
	}
	if val, ok := l4netlb.Service.Annotations[annotations.RBSAnnotationKey]; ok {
		expectedAnnotations[annotations.RBSAnnotationKey] = val
	}
	if val, ok := l4netlb.Service.Annotations[annotations.IPCollectionV6AnnotationKey]; ok {
		expectedAnnotations[annotations.IPCollectionV6AnnotationKey] = val
	}
	return expectedAnnotations
}

func createUserStaticIPInStandardTier(fakeGCE *gce.Cloud, region string) {
	fakeGCE.Compute().(*cloud.MockGCE).MockAddresses.InsertHook = mock.InsertAddressHook
	fakeGCE.Compute().(*cloud.MockGCE).MockAlphaAddresses.X = mock.AddressAttributes{}
	fakeGCE.Compute().(*cloud.MockGCE).MockAddresses.X = mock.AddressAttributes{}
	newAddr := &ga.Address{
		Name:        "userAddrName",
		Description: fmt.Sprintf(`{"kubernetes.io/service-name":"%s"}`, "userAddrName"),
		Address:     usersIP,
		AddressType: string(cloud.SchemeExternal),
		NetworkTier: cloud.NetworkTierStandard.ToGCEValue(),
	}
	fakeGCE.ReserveRegionAddress(newAddr, region)
}

func createUserStaticIPInPremiumTier(fakeGCE *gce.Cloud, region string) {
	fakeGCE.Compute().(*cloud.MockGCE).MockAddresses.InsertHook = mock.InsertAddressHook
	fakeGCE.Compute().(*cloud.MockGCE).MockAlphaAddresses.X = mock.AddressAttributes{}
	fakeGCE.Compute().(*cloud.MockGCE).MockAddresses.X = mock.AddressAttributes{}
	newAddr := &ga.Address{
		Name:        "userAddrNamePremium",
		Description: fmt.Sprintf(`{"kubernetes.io/service-name":"%s"}`, "userAddrName"),
		Address:     usersIPPremium,
		AddressType: string(cloud.SchemeExternal),
		NetworkTier: cloud.NetworkTierPremium.ToGCEValue(),
	}
	fakeGCE.ReserveRegionAddress(newAddr, region)
}

func checkMetrics(m metrics.L4NetLBServiceLegacyState, isManaged, isPremium, isUserError bool) error {
	if m.IsPremiumTier != isPremium {
		return fmt.Errorf("L4 NetLB metric premium tier should be %v", isPremium)
	}
	if m.IsManagedIP != isManaged {
		return fmt.Errorf("L4 NetLB metric is managed ip should be %v", isManaged)
	}
	if m.IsUserError != isUserError {
		return fmt.Errorf("L4 NetLB metric is user error should be %v", isUserError)
	}
	return nil
}

func assertAddressOldReservedHook(t *testing.T, gceCloud *gce.Cloud) func(ctx context.Context, key *meta.Key, m *cloud.MockForwardingRules, options ...cloud.Option) (bool, error) {
	mockGCE := gceCloud.Compute().(*cloud.MockGCE)
	return func(ctx context.Context, key *meta.Key, _ *cloud.MockForwardingRules, _ ...cloud.Option) (bool, error) {
		fr, err := mockGCE.MockForwardingRules.Get(ctx, key)
		// if forwarding rule not exists, don't need to check if address reserved
		if utils.IsNotFoundError(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}

		addr, err := gceCloud.GetRegionAddressByIP(fr.Region, fr.IPAddress)
		if utils.IgnoreHTTPNotFound(err) != nil {
			return true, err
		}
		if addr == nil || utils.IsNotFoundError(err) {
			t.Errorf("Address not reserved before deleting forwarding rule +%v", fr)
		}

		return false, nil
	}
}

func TestEnsureL4NetLB_L4LBConfigLogging(t *testing.T) {
	// Constants for reusable GCE and CRD configurations
	loggingEnabled := &composite.BackendServiceLogConfig{Enable: true, SampleRate: 1.0, OptionalMode: "EXCLUDE_ALL_OPTIONAL"}
	loggingDisabled := &composite.BackendServiceLogConfig{Enable: false}
	loggingEnabledWithCustomFields := &composite.BackendServiceLogConfig{
		Enable:         true,
		SampleRate:     0.5,
		OptionalMode:   "CUSTOM",
		OptionalFields: []string{"field1", "field2"},
	}

	enabledCRDConfig := &l4lbconfigv1.LoggingConfig{Enabled: true}
	disabledCRDConfig := &l4lbconfigv1.LoggingConfig{Enabled: false}
	complexCRDConfig := &l4lbconfigv1.LoggingConfig{
		Enabled:        true,
		SampleRate:     ptr.To[int32](500000), // 0.5
		OptionalMode:   "CUSTOM",
		OptionalFields: []string{"field1", "field2"},
	}

	testCases := []struct {
		desc              string
		manageLoggingFlag bool
		existingGCEConfig *composite.BackendServiceLogConfig
		crdLoggingConfig  *l4lbconfigv1.LoggingConfig
		hasAnnotation     bool
		expectError       bool // used to simulate a CRD lookup failure
		expectedGCEConfig *composite.BackendServiceLogConfig
	}{
		{
			desc:              "Global Flag OFF: Should ignore CRD and preserve GCE state",
			manageLoggingFlag: false,
			existingGCEConfig: loggingEnabled,
			crdLoggingConfig:  disabledCRDConfig,
			hasAnnotation:     true,
			expectedGCEConfig: loggingEnabled,
		},
		{
			desc:              "Flag ON, No Annotation: Controller ceases management (Safety over Purity)",
			manageLoggingFlag: true,
			existingGCEConfig: loggingEnabled,
			hasAnnotation:     false,
			expectedGCEConfig: loggingEnabled,
		},
		{
			desc:              "Flag ON, CRD enables logging: Successfully update GCE Backend",
			manageLoggingFlag: true,
			existingGCEConfig: loggingDisabled,
			crdLoggingConfig:  enabledCRDConfig,
			hasAnnotation:     true,
			expectedGCEConfig: loggingEnabled,
		},
		{
			desc:              "Flag ON, Logging section omitted in CRD: Preserve LKG state",
			manageLoggingFlag: true,
			existingGCEConfig: loggingEnabled,
			crdLoggingConfig:  nil, // Section missing in the spec
			hasAnnotation:     true,
			expectedGCEConfig: loggingEnabled,
		},
		{
			desc:              "Mapping Verification: SampleRate and OptionalFields transition",
			manageLoggingFlag: true,
			existingGCEConfig: loggingDisabled,
			crdLoggingConfig:  complexCRDConfig,
			hasAnnotation:     true,
			expectedGCEConfig: loggingEnabledWithCustomFields,
		},
		{
			desc:              "CRD Object Missing (but annotated): Issue warning and preserve LKG",
			manageLoggingFlag: true,
			existingGCEConfig: loggingEnabled,
			crdLoggingConfig:  nil,
			hasAnnotation:     true,
			expectError:       true, // CRD lookup will return error/not found
			expectedGCEConfig: loggingEnabled,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			// Set global feature flag for the duration of the test
			oldFlag := flags.F.ManageL4LBLogging
			flags.F.ManageL4LBLogging = tc.manageLoggingFlag
			defer func() { flags.F.ManageL4LBLogging = oldFlag }()

			vals := gce.DefaultTestClusterValues()
			fakeGCE := getFakeGCECloud(vals)
			nodeNames := []string{"test-node-1"}
			svc := test.NewL4NetLBRBSService(8080)

			// 1. Setup Mock L4LBConfig CRD in Lister
			configName := "netlb-config"
			lister := cache.NewStore(cache.MetaNamespaceKeyFunc)

			if tc.hasAnnotation {
				svc.Annotations[annotations.L4LBConfigKey] = configName
				// Only add to store if we don't expect a "Not Found" error
				if tc.crdLoggingConfig != nil && !tc.expectError {
					lister.Add(&l4lbconfigv1.L4LBConfig{
						ObjectMeta: metav1.ObjectMeta{Name: configName, Namespace: svc.Namespace},
						Spec:       l4lbconfigv1.L4LBConfigSpec{Logging: tc.crdLoggingConfig},
					})
				}
			}

			// 2. Setup Existing State in GCE
			// We need to pre-create the Backend Service to test "Preserve LKG" logic
			bsName := namer_util.NewL4Namer(kubeSystemUID, nil).L4Backend(svc.Namespace, svc.Name)
			key := meta.RegionalKey(bsName, vals.Region)

			// Initialize Backend Service with existing config if provided
			initialBS := &composite.BackendService{
				Name:      bsName,
				Protocol:  "TCP",
				LogConfig: tc.existingGCEConfig,
			}
			if err := composite.CreateBackendService(fakeGCE, key, initialBS, klog.TODO()); err != nil {
				t.Errorf("Failed to create fake backend service %s, err %v", bsName, err)
			}

			// 3. Initialize Handler
			l4netlb := NewL4NetLB(&L4NetLBParams{
				Service:          svc,
				Cloud:            fakeGCE,
				Namer:            namer_util.NewL4Namer(kubeSystemUID, nil),
				Recorder:         record.NewFakeRecorder(100),
				NetworkResolver:  network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
				L4LBConfigLister: lister,
			}, klog.TODO())
			l4netlb.healthChecks = healthchecks.Fake(fakeGCE, l4netlb.recorder)

			if _, err := test.CreateAndInsertNodes(l4netlb.cloud, nodeNames, vals.ZoneName); err != nil {
				t.Errorf("Unexpected error when adding nodes %v", err)
			}

			// 4. Execution
			// EnsureFrontend is the NetLB entry point for reconciliation
			result := l4netlb.EnsureFrontend(nodeNames, svc, time.Now())
			if tc.expectError && result.Error != nil {
				// Some errors are expected in specific safety scenarios (e.g. CRD missing)
				t.Logf("Caught expected reconciliation error: %v", result.Error)
			}

			// 5. Verification
			finalBS, err := composite.GetBackendService(fakeGCE, key, meta.VersionGA, klog.TODO())
			if err != nil {
				t.Fatalf("Failed to retrieve Backend Service from GCE: %v", err)
			}

			if diff := cmp.Diff(tc.expectedGCEConfig, finalBS.LogConfig); diff != "" {
				t.Errorf("LogConfig mismatch following reconciliation (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIPv6OnlyNetLBIPCollectionAnnotation(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	nodeNames := []string{"test-node-1"}

	svc := test.NewL4NetLBRBSService(8080)
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

	svc.Annotations[annotations.IPCollectionV6AnnotationKey] = testIPCollection
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}

	result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Fatalf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if svc.Annotations == nil {
		svc.Annotations = make(map[string]string)
	}
	for k, v := range result.Annotations {
		svc.Annotations[k] = v
	}
	assertNetLBResourcesIPv6Only(t, l4NetLB, nodeNames)

	// Check IpCollection and Subnetwork on IPv6 Forwarding Rule
	frName := l4NetLB.ipv6FRName()
	fwdRule, err := composite.GetForwardingRule(l4NetLB.cloud, meta.RegionalKey(frName, l4NetLB.cloud.Region()), meta.VersionGA, klog.TODO())
	if err != nil {
		t.Fatalf("failed to fetch forwarding rule %s - err %v", frName, err)
	}
	if fwdRule.IpCollection != testIPCollection {
		t.Errorf("fwdRule.IpCollection = %v, want my-collection", fwdRule.IpCollection)
	}
	if fwdRule.Subnetwork != "" {
		t.Errorf("fwdRule.Subnetwork = %v, want empty string", fwdRule.Subnetwork)
	}
}

func TestEnsureFrontendConflictingAnnotations(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4NetLBRBSService(8080)
	if svc.Annotations == nil {
		svc.Annotations = make(map[string]string)
	}
	svc.Annotations[annotations.IPCollectionV6AnnotationKey] = testIPCollection
	svc.Annotations[annotations.CustomSubnetAnnotationKey] = "my-subnet"

	namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))

	l4NetLBParams := &L4NetLBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4netlb := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4netlb.healthChecks = healthchecks.Fake(fakeGCE, l4netlb.recorder)

	if _, err := test.CreateAndInsertNodes(l4netlb.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}

	result := l4netlb.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error == nil {
		t.Errorf("Expected error for conflicting annotations, but got nil")
	} else if !IsUserError(result.Error) {
		t.Errorf("Expected UserError for conflicting annotations, but got %v", result.Error)
	}
}

func TestEnsureFrontendConflictingIPAnnotations(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4NetLBRBSService(8080)
	if svc.Annotations == nil {
		svc.Annotations = make(map[string]string)
	}
	svc.Annotations[annotations.IPCollectionV6AnnotationKey] = testIPCollection
	svc.Spec.LoadBalancerIP = "1.2.3.4"

	namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))

	l4NetLBParams := &L4NetLBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4netlb := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4netlb.healthChecks = healthchecks.Fake(fakeGCE, l4netlb.recorder)

	if _, err := test.CreateAndInsertNodes(l4netlb.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}

	result := l4netlb.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error == nil {
		t.Errorf("Expected error for conflicting annotations, but got nil")
	} else if !IsUserError(result.Error) {
		t.Errorf("Expected UserError for conflicting annotations, but got %v", result.Error)
	}
}

func TestEnsureFrontendConflictingIPAddressesAnnotation(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4NetLBRBSService(8080)
	if svc.Annotations == nil {
		svc.Annotations = make(map[string]string)
	}
	svc.Annotations[annotations.IPCollectionV6AnnotationKey] = testIPCollection
	svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = "1.2.3.4"

	namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))

	l4NetLBParams := &L4NetLBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4netlb := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4netlb.healthChecks = healthchecks.Fake(fakeGCE, l4netlb.recorder)

	if _, err := test.CreateAndInsertNodes(l4netlb.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}

	result := l4netlb.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error == nil {
		t.Errorf("Expected error for conflicting annotations, but got nil")
	} else if !IsUserError(result.Error) {
		t.Errorf("Expected UserError for conflicting annotations, but got %v", result.Error)
	}
}

func TestEnsureFrontendIPv4OnlyIPCollectionError(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)
	svc := test.NewL4NetLBRBSService(8080)
	if svc.Annotations == nil {
		svc.Annotations = make(map[string]string)
	}
	svc.Annotations[annotations.IPCollectionV6AnnotationKey] = testIPCollection
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}

	namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))

	l4NetLBParams := &L4NetLBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4netlb := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4netlb.healthChecks = healthchecks.Fake(fakeGCE, l4netlb.recorder)

	if _, err := test.CreateAndInsertNodes(l4netlb.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}

	result := l4netlb.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error == nil {
		t.Errorf("Expected error for ip-collection on IPv4 service, but got nil")
	} else if !IsUserError(result.Error) {
		t.Errorf("Expected UserError for ip-collection on IPv4 service, but got %v", result.Error)
	}
}

func TestEnsureFrontendDualStackIPCollectionError(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)
	svc := test.NewL4NetLBRBSService(8080)
	if svc.Annotations == nil {
		svc.Annotations = make(map[string]string)
	}
	svc.Annotations[annotations.IPCollectionV6AnnotationKey] = testIPCollection
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}

	namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))

	l4NetLBParams := &L4NetLBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4netlb := NewL4NetLB(l4NetLBParams, klog.TODO())
	l4netlb.healthChecks = healthchecks.Fake(fakeGCE, l4netlb.recorder)

	if _, err := test.CreateAndInsertNodes(l4netlb.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}

	result := l4netlb.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error == nil {
		t.Errorf("Expected error for ip-collection on dualstack service, but got nil")
	} else if !IsUserError(result.Error) {
		t.Errorf("Expected UserError for ip-collection on dualstack service, but got %v", result.Error)
	}
}

func TestIPv6NetLBIPCollectionWithStaticAddressValidation(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	nodeNames := []string{"test-node-1"}

	ipv6AddressMatching := &ga.Address{
		Name:             "ipv6-address-matching",
		Address:          "2::2",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "EXTERNAL",
		Ipv6EndpointType: "NETLB",
		IpCollection:     testIPCollection,
	}
	ipv6AddressMismatching := &ga.Address{
		Name:             "ipv6-address-mismatching",
		Address:          "2::3",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "EXTERNAL",
		Ipv6EndpointType: "NETLB",
		IpCollection:     testOtherIPCollection,
	}

	testCases := []struct {
		desc                string
		ipCollectionVal     string
		staticAnnotationVal string
		addressToReserve    *ga.Address
		expectError         bool
	}{
		{
			desc:                "Case 1: Reserved PDP static address without ip-collection-v6 annotation is accepted",
			ipCollectionVal:     "",
			staticAnnotationVal: "ipv6-address-matching",
			addressToReserve:    ipv6AddressMatching,
			expectError:         false,
		},
		{
			desc:                "Case 2: Static address matching ip-collection-v6 is accepted",
			ipCollectionVal:     testIPCollection,
			staticAnnotationVal: "ipv6-address-matching",
			addressToReserve:    ipv6AddressMatching,
			expectError:         false,
		},
		{
			desc:                "Case 3: Static address mismatching ip-collection-v6 is rejected",
			ipCollectionVal:     testIPCollection,
			staticAnnotationVal: "ipv6-address-mismatching",
			addressToReserve:    ipv6AddressMismatching,
			expectError:         true,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			svc := test.NewL4NetLBRBSService(8080)
			l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

			if err := l4NetLB.cloud.ReserveRegionAddress(tc.addressToReserve, l4NetLB.cloud.Region()); err != nil {
				t.Fatalf("Failed to reserve region address: %v", err)
			}

			if tc.ipCollectionVal != "" {
				svc.Annotations[annotations.IPCollectionV6AnnotationKey] = tc.ipCollectionVal
			}
			svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = tc.staticAnnotationVal
			svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}

			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if tc.expectError {
				if result.Error == nil {
					t.Errorf("Expected error for static address with mismatching IpCollection, but got nil")
				}
			} else {
				if result.Error != nil {
					t.Errorf("Expected success, but got err %v", result.Error)
				}
				frName := l4NetLB.ipv6FRName()
				fwdRule, err := composite.GetForwardingRule(l4NetLB.cloud, meta.RegionalKey(frName, l4NetLB.cloud.Region()), meta.VersionGA, klog.TODO())
				if err != nil {
					t.Fatalf("failed to fetch forwarding rule %s - err %v", frName, err)
				}
				if tc.ipCollectionVal != "" && fwdRule.IpCollection != tc.ipCollectionVal {
					t.Errorf("fwdRule.IpCollection = %v, want %v", fwdRule.IpCollection, tc.ipCollectionVal)
				}
				if strings.Split(fwdRule.IPAddress, "/")[0] != tc.addressToReserve.Address {
					t.Errorf("fwdRule.IPAddress = %v, want %v", fwdRule.IPAddress, tc.addressToReserve.Address)
				}
			}
		})
	}
}

// TestIPv6OnlyNetLBBYOIPClusterSubnetAccessType verifies that BYOIPv6 NetLB
// Services (ephemeral via ip-collection-v6, or a static address reserved from
// an IP collection) do not depend on the cluster subnet having external IPv6
// ranges, because their forwarding rule does not use a subnet at all, while
// plain IPv6 NetLB Services keep requiring an external IPv6 subnet.
func TestIPv6OnlyNetLBBYOIPClusterSubnetAccessType(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	nodeNames := []string{"test-node-1"}

	const ipCollection = testIPCollection
	byoipAddress := &ga.Address{
		Name:             "byoip-ipv6-address",
		Address:          "2::2",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "EXTERNAL",
		Ipv6EndpointType: "NETLB",
		IpCollection:     ipCollection,
	}
	googleAddress := &ga.Address{
		Name:             "google-ipv6-address",
		Address:          "2::3",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "EXTERNAL",
		Ipv6EndpointType: "NETLB",
	}

	testCases := []struct {
		desc                        string
		clusterSubnetIPv6AccessType string
		ipCollectionAnnotation      string
		staticAddress               *ga.Address
		wantSubnetworkError         bool
		wantFRSubnetworkCluster     bool
		wantFRIPCollection          string
	}{
		{
			desc:                        "INTERNAL cluster subnet, ip-collection-v6 succeeds without subnet",
			clusterSubnetIPv6AccessType: subnetInternalIPv6AccessType,
			ipCollectionAnnotation:      ipCollection,
			wantFRIPCollection:          ipCollection,
		},
		{
			desc:                        "INTERNAL cluster subnet, static BYOIP address succeeds without subnet",
			clusterSubnetIPv6AccessType: subnetInternalIPv6AccessType,
			staticAddress:               byoipAddress,
			wantFRIPCollection:          ipCollection,
		},
		{
			desc:                        "INTERNAL cluster subnet, static BYOIP address and ip-collection-v6 succeeds without subnet",
			clusterSubnetIPv6AccessType: subnetInternalIPv6AccessType,
			ipCollectionAnnotation:      ipCollection,
			staticAddress:               byoipAddress,
			wantFRIPCollection:          ipCollection,
		},
		{
			desc:                        "INTERNAL cluster subnet, plain IPv6 NetLB still fails",
			clusterSubnetIPv6AccessType: subnetInternalIPv6AccessType,
			wantSubnetworkError:         true,
		},
		{
			desc:                        "INTERNAL cluster subnet, static Google address still fails",
			clusterSubnetIPv6AccessType: subnetInternalIPv6AccessType,
			staticAddress:               googleAddress,
			wantSubnetworkError:         true,
		},
		{
			desc:                        "EXTERNAL cluster subnet, ip-collection-v6 succeeds without subnet",
			clusterSubnetIPv6AccessType: subnetExternalIPv6AccessType,
			ipCollectionAnnotation:      ipCollection,
			wantFRIPCollection:          ipCollection,
		},
		{
			desc:                        "EXTERNAL cluster subnet, static BYOIP address succeeds without subnet",
			clusterSubnetIPv6AccessType: subnetExternalIPv6AccessType,
			staticAddress:               byoipAddress,
			wantFRIPCollection:          ipCollection,
		},
		{
			desc:                        "EXTERNAL cluster subnet, plain IPv6 NetLB uses cluster subnet",
			clusterSubnetIPv6AccessType: subnetExternalIPv6AccessType,
			wantFRSubnetworkCluster:     true,
		},
		{
			desc:                        "EXTERNAL cluster subnet, static Google address uses cluster subnet",
			clusterSubnetIPv6AccessType: subnetExternalIPv6AccessType,
			staticAddress:               googleAddress,
			wantFRSubnetworkCluster:     true,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			svc := test.NewL4NetLBRBSService(8080)
			svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
			l4NetLB := mustSetupNetLBTestHandlerWithClusterSubnet(t, svc, nodeNames, tc.clusterSubnetIPv6AccessType)

			if tc.ipCollectionAnnotation != "" {
				svc.Annotations[annotations.IPCollectionV6AnnotationKey] = tc.ipCollectionAnnotation
			}
			if tc.staticAddress != nil {
				if err := l4NetLB.cloud.ReserveRegionAddress(tc.staticAddress, l4NetLB.cloud.Region()); err != nil {
					t.Fatalf("ReserveRegionAddress(%q) returned error: %v", tc.staticAddress.Name, err)
				}
				svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = tc.staticAddress.Name
			}

			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if tc.wantSubnetworkError {
				if result.Error == nil {
					t.Fatalf("EnsureFrontend() returned nil error, want error matching %q", noExternalIPv6InSubnetError.String())
				}
				if !IsUserError(result.Error) {
					t.Errorf("EnsureFrontend() returned non-user error %v, want user error", result.Error)
				}
				if !noExternalIPv6InSubnetError.MatchString(result.Error.Error()) {
					t.Errorf("EnsureFrontend() returned error %v, want error matching %q", result.Error, noExternalIPv6InSubnetError.String())
				}
				return
			}
			if result.Error != nil {
				t.Fatalf("EnsureFrontend() returned error: %v", result.Error)
			}

			frName := l4NetLB.ipv6FRName()
			fwdRule, err := composite.GetForwardingRule(l4NetLB.cloud, meta.RegionalKey(frName, l4NetLB.cloud.Region()), meta.VersionGA, klog.TODO())
			if err != nil {
				t.Fatalf("GetForwardingRule(%q) returned error: %v", frName, err)
			}
			wantSubnetwork := ""
			if tc.wantFRSubnetworkCluster {
				wantSubnetwork = l4NetLB.cloud.SubnetworkURL()
			}
			if fwdRule.Subnetwork != wantSubnetwork {
				t.Errorf("fwdRule.Subnetwork = %q, want %q", fwdRule.Subnetwork, wantSubnetwork)
			}
			if fwdRule.IpCollection != tc.wantFRIPCollection {
				t.Errorf("fwdRule.IpCollection = %q, want %q", fwdRule.IpCollection, tc.wantFRIPCollection)
			}
			if tc.staticAddress != nil {
				if got := strings.Split(fwdRule.IPAddress, "/")[0]; got != tc.staticAddress.Address {
					t.Errorf("fwdRule.IPAddress = %q, want %q", fwdRule.IPAddress, tc.staticAddress.Address)
				}
			}
		})
	}
}

// TestIPv6OnlyNetLBStaticBYOIPExistingForwardingRuleNotRecreated verifies that
// a forwarding rule created by an older controller for a static BYOIP address
// (Subnetwork set to the cluster subnet, IpCollection back-filled by GCE) is
// left untouched on resync instead of being deleted and recreated.
func TestIPv6OnlyNetLBStaticBYOIPExistingForwardingRuleNotRecreated(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	nodeNames := []string{"test-node-1"}

	const ipCollection = testIPCollection
	byoipAddress := &ga.Address{
		Name:             "byoip-ipv6-address",
		Address:          "2::2",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "EXTERNAL",
		Ipv6EndpointType: "NETLB",
		IpCollection:     ipCollection,
	}

	svc := test.NewL4NetLBRBSService(8080)
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)
	if err := l4NetLB.cloud.ReserveRegionAddress(byoipAddress, l4NetLB.cloud.Region()); err != nil {
		t.Fatalf("ReserveRegionAddress(%q) returned error: %v", byoipAddress.Name, err)
	}
	svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = byoipAddress.Name

	// First sync creates the forwarding rule.
	result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Fatalf("EnsureFrontend() returned error: %v", result.Error)
	}
	for k, v := range result.Annotations {
		svc.Annotations[k] = v
	}

	// Rewrite the forwarding rule to look like one created by an older
	// controller version: Subnetwork set to the cluster subnet and
	// IpCollection back-filled by GCE from the static address.
	frName := l4NetLB.ipv6FRName()
	frKey := meta.RegionalKey(frName, l4NetLB.cloud.Region())
	fwdRule, err := composite.GetForwardingRule(l4NetLB.cloud, frKey, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Fatalf("GetForwardingRule(%q) returned error: %v", frName, err)
	}
	if err := composite.DeleteForwardingRule(l4NetLB.cloud, frKey, meta.VersionGA, klog.TODO()); err != nil {
		t.Fatalf("DeleteForwardingRule(%q) returned error: %v", frName, err)
	}
	legacyFwdRule := *fwdRule
	legacyFwdRule.Subnetwork = l4NetLB.cloud.SubnetworkURL()
	legacyFwdRule.IpCollection = ipCollection
	legacyFwdRule.Description = fwdRule.Description + " "
	if err := composite.CreateForwardingRule(l4NetLB.cloud, frKey, &legacyFwdRule, klog.TODO()); err != nil {
		t.Fatalf("CreateForwardingRule(%q) returned error: %v", frName, err)
	}

	// Second sync must not recreate the forwarding rule.
	result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
	if result.Error != nil {
		t.Fatalf("EnsureFrontend() on resync returned error: %v", result.Error)
	}
	gotFwdRule, err := composite.GetForwardingRule(l4NetLB.cloud, frKey, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Fatalf("GetForwardingRule(%q) after resync returned error: %v", frName, err)
	}
	if gotFwdRule.Description != legacyFwdRule.Description {
		t.Errorf("forwarding rule %q was recreated on resync: Description = %q, want %q (unchanged)", frName, gotFwdRule.Description, legacyFwdRule.Description)
	}
	if gotFwdRule.Subnetwork != legacyFwdRule.Subnetwork {
		t.Errorf("forwarding rule %q was recreated on resync: Subnetwork = %q, want %q (unchanged)", frName, gotFwdRule.Subnetwork, legacyFwdRule.Subnetwork)
	}
}

// TestDualStackNetLBStaticBYOIPv6Address verifies that a dual-stack Service
// cannot use a static BYOIPv6 address (symmetric to the ip-collection-v6
// rejection), while a static Google IPv6 address keeps working as before.
func TestDualStackNetLBStaticBYOIPv6Address(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	nodeNames := []string{"test-node-1"}

	byoipAddress := &ga.Address{
		Name:             "byoip-ipv6-address",
		Address:          "2::2",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "EXTERNAL",
		Ipv6EndpointType: "NETLB",
		IpCollection:     testIPCollection,
	}
	googleAddress := &ga.Address{
		Name:             "google-ipv6-address",
		Address:          "2::3",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "EXTERNAL",
		Ipv6EndpointType: "NETLB",
	}

	testCases := []struct {
		desc          string
		staticAddress *ga.Address
		wantUserError string
	}{
		{
			desc:          "dual-stack with static BYOIP IPv6 address is rejected",
			staticAddress: byoipAddress,
			wantUserError: fmt.Sprintf("static IPv6 address %q is a BYOIP address from IP collection %q, which is currently only supported for IPv6-only Services", "byoip-ipv6-address", testIPCollection),
		},
		{
			desc:          "dual-stack with static Google IPv6 address is unchanged",
			staticAddress: googleAddress,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			svc := test.NewL4NetLBRBSService(8080)
			svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}
			l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)

			if err := l4NetLB.cloud.ReserveRegionAddress(tc.staticAddress, l4NetLB.cloud.Region()); err != nil {
				t.Fatalf("ReserveRegionAddress(%q) returned error: %v", tc.staticAddress.Name, err)
			}
			svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = tc.staticAddress.Name

			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if tc.wantUserError != "" {
				if result.Error == nil {
					t.Fatalf("EnsureFrontend() returned nil error, want user error %q", tc.wantUserError)
				}
				if !IsUserError(result.Error) {
					t.Errorf("EnsureFrontend() returned non-user error %v, want user error", result.Error)
				}
				if result.Error.Error() != tc.wantUserError {
					t.Errorf("EnsureFrontend() returned error %q, want %q", result.Error, tc.wantUserError)
				}
				if result.MetricsState.Status != metrics.StatusUserError {
					t.Errorf("result.MetricsState.Status = %v, want %v", result.MetricsState.Status, metrics.StatusUserError)
				}
				return
			}
			if result.Error != nil {
				t.Fatalf("EnsureFrontend() returned error: %v", result.Error)
			}
			for k, v := range result.Annotations {
				svc.Annotations[k] = v
			}
			ipv4FRName := l4NetLB.frName()
			ipv4FwdRule, err := composite.GetForwardingRule(l4NetLB.cloud, meta.RegionalKey(ipv4FRName, l4NetLB.cloud.Region()), meta.VersionGA, klog.TODO())
			if err != nil {
				t.Fatalf("GetForwardingRule(%q) returned error: %v", ipv4FRName, err)
			}
			if ipv4FwdRule.IpVersion == IPVersionIPv6 {
				t.Errorf("fwdRule %q IpVersion = %q, want IPv4", ipv4FRName, ipv4FwdRule.IpVersion)
			}

			frName := l4NetLB.ipv6FRName()
			fwdRule, err := composite.GetForwardingRule(l4NetLB.cloud, meta.RegionalKey(frName, l4NetLB.cloud.Region()), meta.VersionGA, klog.TODO())
			if err != nil {
				t.Fatalf("GetForwardingRule(%q) returned error: %v", frName, err)
			}
			if fwdRule.IpCollection != "" {
				t.Errorf("fwdRule.IpCollection = %q, want empty", fwdRule.IpCollection)
			}
			if fwdRule.Subnetwork != l4NetLB.cloud.SubnetworkURL() {
				t.Errorf("fwdRule.Subnetwork = %q, want %q", fwdRule.Subnetwork, l4NetLB.cloud.SubnetworkURL())
			}
			if got := strings.Split(fwdRule.IPAddress, "/")[0]; got != tc.staticAddress.Address {
				t.Errorf("fwdRule.IPAddress = %q, want %q", fwdRule.IPAddress, tc.staticAddress.Address)
			}
		})
	}
}

// byoipTestAddresses returns a static BYOIP address (reserved from
// testIPCollection) and a static Google address for IPv6 NetLB tests.
func byoipTestAddresses() (byoip, google *ga.Address) {
	byoip = &ga.Address{
		Name:             "byoip-ipv6-address",
		Address:          "2::2",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "EXTERNAL",
		Ipv6EndpointType: "NETLB",
		IpCollection:     testIPCollection,
	}
	google = &ga.Address{
		Name:             "google-ipv6-address",
		Address:          "2::3",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "EXTERNAL",
		Ipv6EndpointType: "NETLB",
	}
	return byoip, google
}

// legacyForwardingRuleMarker is appended to the description of a forwarding
// rule rewritten by the tests, so a recreate can be detected.
const legacyForwardingRuleMarker = " legacy"

// mustRewriteIPv6ForwardingRule replaces the IPv6 forwarding rule of the
// Service with a copy modified by mutate, marking its description so the tests
// can tell whether the controller recreated it afterwards.
func mustRewriteIPv6ForwardingRule(t *testing.T, l4NetLB *L4NetLB, mutate func(fr *composite.ForwardingRule)) {
	t.Helper()
	frName := l4NetLB.ipv6FRName()
	frKey := meta.RegionalKey(frName, l4NetLB.cloud.Region())
	fwdRule, err := composite.GetForwardingRule(l4NetLB.cloud, frKey, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Fatalf("GetForwardingRule(%q) returned error: %v", frName, err)
	}
	if err := composite.DeleteForwardingRule(l4NetLB.cloud, frKey, meta.VersionGA, klog.TODO()); err != nil {
		t.Fatalf("DeleteForwardingRule(%q) returned error: %v", frName, err)
	}
	legacyFwdRule := *fwdRule
	legacyFwdRule.Description += legacyForwardingRuleMarker
	mutate(&legacyFwdRule)
	if err := composite.CreateForwardingRule(l4NetLB.cloud, frKey, &legacyFwdRule, klog.TODO()); err != nil {
		t.Fatalf("CreateForwardingRule(%q) returned error: %v", frName, err)
	}
}

func mustGetIPv6ForwardingRule(t *testing.T, l4NetLB *L4NetLB) *composite.ForwardingRule {
	t.Helper()
	frName := l4NetLB.ipv6FRName()
	fwdRule, err := composite.GetForwardingRule(l4NetLB.cloud, meta.RegionalKey(frName, l4NetLB.cloud.Region()), meta.VersionGA, klog.TODO())
	if err != nil {
		t.Fatalf("GetForwardingRule(%q) returned error: %v", frName, err)
	}
	return fwdRule
}

// TestIPv6NetLBBYOIPForwardingRuleTransitions drives an IPv6-only NetLB Service
// through configuration changes with an existing forwarding rule and checks
// whether the rule is recreated, which subnet / IP collection / IP it ends up
// with, and that no new BYOIP address is reserved when the existing IP can be kept.
func TestIPv6NetLBBYOIPForwardingRuleTransitions(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	nodeNames := []string{"test-node-1"}
	byoipAddress, googleAddress := byoipTestAddresses()

	type svcConfig struct {
		ipCollectionAnnotation string
		staticAddressName      string
		port                   int32
	}
	testCases := []struct {
		desc string
		// initial Service configuration; its forwarding rule is created by the first sync.
		initial svcConfig
		// mutateExisting rewrites the created forwarding rule to simulate a rule left by an older controller / GCE back-fill.
		mutateExisting func(l4NetLB *L4NetLB, fr *composite.ForwardingRule)
		// desired Service configuration for the second sync.
		desired            svcConfig
		wantRecreated      bool
		wantSubnetCluster  bool
		wantIPCollection   string
		wantIP             string // "" = don't check
		wantUserError      bool
		wantNoNewReserveIP bool // no address reservation with an empty (new) IP during the second sync
	}{
		{
			desc:    "(2) static BYOIP, existing rule has cluster subnet and no ip collection: recreated once as BYOIP",
			initial: svcConfig{staticAddressName: byoipAddress.Name, port: 8080},
			mutateExisting: func(l4NetLB *L4NetLB, fr *composite.ForwardingRule) {
				fr.Subnetwork = l4NetLB.cloud.SubnetworkURL()
				fr.IpCollection = ""
			},
			desired:          svcConfig{staticAddressName: byoipAddress.Name, port: 8080},
			wantRecreated:    true,
			wantIPCollection: testIPCollection,
			wantIP:           byoipAddress.Address,
		},
		{
			desc:    "(3) ip-collection-v6, existing legacy static BYOIP rule with subnet: kept, ip kept, no new reservation",
			initial: svcConfig{staticAddressName: byoipAddress.Name, port: 8080},
			mutateExisting: func(l4NetLB *L4NetLB, fr *composite.ForwardingRule) {
				fr.Subnetwork = l4NetLB.cloud.SubnetworkURL()
			},
			desired:            svcConfig{ipCollectionAnnotation: testIPCollection, port: 8080},
			wantRecreated:      false,
			wantIPCollection:   testIPCollection,
			wantIP:             byoipAddress.Address,
			wantNoNewReserveIP: true,
		},
		{
			desc:             "(4) ip-collection-v6 changed to another collection: recreated with new collection",
			initial:          svcConfig{ipCollectionAnnotation: testIPCollection, port: 8080},
			mutateExisting:   func(*L4NetLB, *composite.ForwardingRule) {},
			desired:          svcConfig{ipCollectionAnnotation: testOtherIPCollection, port: 8080},
			wantRecreated:    true,
			wantIPCollection: testOtherIPCollection,
		},
		{
			desc:              "(5) ip-collection-v6 removed on EXTERNAL cluster: recreated as plain rule on cluster subnet",
			initial:           svcConfig{ipCollectionAnnotation: testIPCollection, port: 8080},
			mutateExisting:    func(*L4NetLB, *composite.ForwardingRule) {},
			desired:           svcConfig{port: 8080},
			wantRecreated:     true,
			wantSubnetCluster: true,
			wantIPCollection:  "",
		},
		{
			desc:             "(6) static BYOIP port change: recreated with same ip",
			initial:          svcConfig{staticAddressName: byoipAddress.Name, port: 8080},
			mutateExisting:   func(*L4NetLB, *composite.ForwardingRule) {},
			desired:          svcConfig{staticAddressName: byoipAddress.Name, port: 9090},
			wantRecreated:    true,
			wantIPCollection: testIPCollection,
			wantIP:           byoipAddress.Address,
		},
		{
			desc:    "(7) legacy static BYOIP rule switched to static Google address: recreated on cluster subnet",
			initial: svcConfig{staticAddressName: byoipAddress.Name, port: 8080},
			mutateExisting: func(l4NetLB *L4NetLB, fr *composite.ForwardingRule) {
				fr.Subnetwork = l4NetLB.cloud.SubnetworkURL()
			},
			desired:           svcConfig{staticAddressName: googleAddress.Name, port: 8080},
			wantRecreated:     true,
			wantSubnetCluster: true,
			wantIPCollection:  "",
			wantIP:            googleAddress.Address,
		},
		{
			desc:           "(8) static BYOIP address with mismatching ip-collection-v6: user error",
			initial:        svcConfig{staticAddressName: byoipAddress.Name, port: 8080},
			mutateExisting: func(*L4NetLB, *composite.ForwardingRule) {},
			desired:        svcConfig{staticAddressName: byoipAddress.Name, ipCollectionAnnotation: testOtherIPCollection, port: 8080},
			wantUserError:  true,
		},
	}

	applyConfig := func(svc *v1.Service, cfg svcConfig) {
		delete(svc.Annotations, annotations.IPCollectionV6AnnotationKey)
		delete(svc.Annotations, annotations.StaticL4AddressesAnnotationKey)
		if cfg.ipCollectionAnnotation != "" {
			svc.Annotations[annotations.IPCollectionV6AnnotationKey] = cfg.ipCollectionAnnotation
		}
		if cfg.staticAddressName != "" {
			svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = cfg.staticAddressName
		}
		svc.Spec.Ports[0].Port = cfg.port
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			svc := test.NewL4NetLBRBSService(8080)
			svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
			l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNames)
			for _, addr := range []*ga.Address{byoipAddress, googleAddress} {
				addrCopy := *addr
				if err := l4NetLB.cloud.ReserveRegionAddress(&addrCopy, l4NetLB.cloud.Region()); err != nil {
					t.Fatalf("ReserveRegionAddress(%q) returned error: %v", addr.Name, err)
				}
			}

			applyConfig(svc, tc.initial)
			result := l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if result.Error != nil {
				t.Fatalf("initial EnsureFrontend() returned error: %v", result.Error)
			}
			for k, v := range result.Annotations {
				svc.Annotations[k] = v
			}
			mustRewriteIPv6ForwardingRule(t, l4NetLB, func(fr *composite.ForwardingRule) { tc.mutateExisting(l4NetLB, fr) })

			// Record every address reservation made during the second sync.
			var reservedIPs []string
			mockGCE := l4NetLB.cloud.Compute().(*cloud.MockGCE)
			mockGCE.MockAddresses.InsertHook = func(ctx context.Context, key *meta.Key, obj *ga.Address, m *cloud.MockAddresses, options ...cloud.Option) (bool, error) {
				reservedIPs = append(reservedIPs, obj.Address)
				return mock.InsertAddressHook(ctx, key, obj, m, options...)
			}

			applyConfig(svc, tc.desired)
			result = l4NetLB.EnsureFrontend(nodeNames, svc, time.Now())
			if tc.wantUserError {
				if result.Error == nil {
					t.Fatalf("EnsureFrontend() returned nil error, want user error")
				}
				if !IsUserError(result.Error) {
					t.Errorf("EnsureFrontend() returned non-user error %v, want user error", result.Error)
				}
				return
			}
			if result.Error != nil {
				t.Fatalf("EnsureFrontend() returned error: %v", result.Error)
			}

			fwdRule := mustGetIPv6ForwardingRule(t, l4NetLB)
			gotRecreated := !strings.HasSuffix(fwdRule.Description, legacyForwardingRuleMarker)
			if gotRecreated != tc.wantRecreated {
				t.Errorf("forwarding rule recreated = %t, want %t (description %q)", gotRecreated, tc.wantRecreated, fwdRule.Description)
			}
			wantSubnetwork := ""
			if tc.wantSubnetCluster {
				wantSubnetwork = l4NetLB.cloud.SubnetworkURL()
			}
			if tc.wantRecreated && fwdRule.Subnetwork != wantSubnetwork {
				t.Errorf("fwdRule.Subnetwork = %q, want %q", fwdRule.Subnetwork, wantSubnetwork)
			}
			if fwdRule.IpCollection != tc.wantIPCollection {
				t.Errorf("fwdRule.IpCollection = %q, want %q", fwdRule.IpCollection, tc.wantIPCollection)
			}
			if tc.wantIP != "" {
				if got := strings.Split(fwdRule.IPAddress, "/")[0]; got != tc.wantIP {
					t.Errorf("fwdRule.IPAddress = %q, want %q", fwdRule.IPAddress, tc.wantIP)
				}
			}
			if tc.wantNoNewReserveIP {
				for _, ip := range reservedIPs {
					if ip == "" {
						t.Errorf("a new address was reserved from the IP collection during resync, want the existing IP to be kept (reservations: %q)", reservedIPs)
					}
				}
			}
		})
	}
}

// TestIPv6NetLBBYOIPValidation covers the input handling of the BYOIPv6
// resolution: the EnableBYOIPv6 flag, annotation forms, validation ordering,
// the load-balancer-subnet annotation with a static BYOIP address, and GCE
// errors while looking up the static address.
func TestIPv6NetLBBYOIPValidation(t *testing.T) {
	byoipAddress, _ := byoipTestAddresses()

	testCases := []struct {
		desc                        string
		enableBYOIPv6               bool
		clusterSubnetIPv6AccessType string
		ipFamilies                  []v1.IPFamily
		ipCollectionAnnotation      string
		staticAddress               bool
		customSubnet                *ga.Subnetwork
		addressGetError             error
		wantErrorContains           string
		wantUserError               bool
		wantResourceInError         string
		wantFRIPCollection          string
	}{
		{
			desc:                        "T2: flag off, static BYOIP address on INTERNAL cluster subnet fails like master",
			enableBYOIPv6:               false,
			clusterSubnetIPv6AccessType: subnetInternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			staticAddress:               true,
			wantErrorContains:           "does not have external IPv6 ranges",
			wantUserError:               true,
		},
		{
			desc:                        "T3: dual-stack with ip-collection-v6 and static BYOIP address: annotation error wins",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetExternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			ipCollectionAnnotation:      testIPCollection,
			staticAddress:               true,
			wantErrorContains:           annotations.IPCollectionV6AnnotationKey + " is currently only supported for IPv6-only Services",
			wantUserError:               true,
		},
		{
			desc:                        "T7: static BYOIP address with EXTERNAL load-balancer-subnet: accepted, subnet ignored",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetInternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			staticAddress:               true,
			customSubnet:                &ga.Subnetwork{Name: "custom-ext", StackType: "IPV6_ONLY", Ipv6AccessType: subnetExternalIPv6AccessType},
			wantFRIPCollection:          testIPCollection,
		},
		{
			desc:                        "T7: static BYOIP address with INTERNAL load-balancer-subnet: accepted, subnet ignored",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetInternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			staticAddress:               true,
			customSubnet:                &ga.Subnetwork{Name: "custom-int", StackType: "IPV6_ONLY", Ipv6AccessType: subnetInternalIPv6AccessType},
			wantFRIPCollection:          testIPCollection,
		},
		{
			desc:                        "region-relative ip-collection-v6 is resolved in the cluster project",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetInternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			ipCollectionAnnotation:      "regions/us-central1/publicDelegatedPrefixes/my-collection",
			wantFRIPCollection:          testIPCollection,
		},
		{
			desc:                        "full URL ip-collection-v6 is canonicalized to the relative resource name",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetInternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			ipCollectionAnnotation:      "https://www.googleapis.com/compute/v1/" + testIPCollection,
			wantFRIPCollection:          testIPCollection,
		},
		{
			desc:                        "N1: surrounding whitespace in ip-collection-v6 is trimmed",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetInternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			ipCollectionAnnotation:      " " + testIPCollection + "\n",
			wantFRIPCollection:          testIPCollection,
		},
		{
			desc:                        "bare name ip-collection-v6 is a user error",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetExternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			ipCollectionAnnotation:      "my-collection",
			wantErrorContains:           "invalid " + annotations.IPCollectionV6AnnotationKey,
			wantUserError:               true,
		},
		{
			desc:                        "N2: project-only ip-collection-v6 is a user error",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetExternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			ipCollectionAnnotation:      "projects/test-project",
			wantErrorContains:           "invalid " + annotations.IPCollectionV6AnnotationKey,
			wantUserError:               true,
		},
		{
			desc:                        "N2: ip-collection-v6 with empty prefix name is a user error",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetExternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			ipCollectionAnnotation:      "projects/test-project/regions/us-central1/publicDelegatedPrefixes/",
			wantErrorContains:           "invalid " + annotations.IPCollectionV6AnnotationKey,
			wantUserError:               true,
		},
		{
			desc:                        "N2: ip-collection-v6 of another resource type is a user error",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetExternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			ipCollectionAnnotation:      "projects/test-project/regions/us-central1/subnetworks/my-collection",
			wantErrorContains:           "invalid " + annotations.IPCollectionV6AnnotationKey,
			wantUserError:               true,
		},
		{
			desc:                        "N2: ip-collection-v6 in another region is a user error",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetExternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			ipCollectionAnnotation:      "projects/test-project/regions/europe-west1/publicDelegatedPrefixes/my-collection",
			wantErrorContains:           "must be in the cluster region us-central1",
			wantUserError:               true,
		},
		{
			desc:                        "T4: transient GCE error looking up the static address is not a user error",
			enableBYOIPv6:               true,
			clusterSubnetIPv6AccessType: subnetExternalIPv6AccessType,
			ipFamilies:                  []v1.IPFamily{v1.IPv6Protocol},
			staticAddress:               true,
			addressGetError:             &googleapi.Error{Code: 500, Message: "backend error"},
			wantErrorContains:           "backend error",
			wantUserError:               false,
			wantResourceInError:         annotations.AddressResource,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			flags.F.EnableBYOIPv6 = tc.enableBYOIPv6
			defer func() { flags.F.EnableBYOIPv6 = false }()

			svc := test.NewL4NetLBRBSService(8080)
			svc.Spec.IPFamilies = tc.ipFamilies
			l4NetLB := mustSetupNetLBTestHandlerWithClusterSubnet(t, svc, nodeNamesForBYOIPTests, tc.clusterSubnetIPv6AccessType)

			if tc.ipCollectionAnnotation != "" {
				svc.Annotations[annotations.IPCollectionV6AnnotationKey] = tc.ipCollectionAnnotation
			}
			if tc.staticAddress {
				addrCopy := *byoipAddress
				if err := l4NetLB.cloud.ReserveRegionAddress(&addrCopy, l4NetLB.cloud.Region()); err != nil {
					t.Fatalf("ReserveRegionAddress(%q) returned error: %v", byoipAddress.Name, err)
				}
				svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = byoipAddress.Name
			}
			if tc.customSubnet != nil {
				key := meta.RegionalKey(tc.customSubnet.Name, l4NetLB.cloud.Region())
				if err := l4NetLB.cloud.Compute().(*cloud.MockGCE).Subnetworks().Insert(context.TODO(), key, tc.customSubnet); err != nil {
					t.Fatalf("failed to create subnet %q: %v", tc.customSubnet.Name, err)
				}
				svc.Annotations[annotations.CustomSubnetAnnotationKey] = tc.customSubnet.Name
			}
			if tc.addressGetError != nil {
				mockGCE := l4NetLB.cloud.Compute().(*cloud.MockGCE)
				mockGCE.MockAddresses.GetHook = func(ctx context.Context, key *meta.Key, m *cloud.MockAddresses, options ...cloud.Option) (bool, *ga.Address, error) {
					if key.Name == byoipAddress.Name {
						return true, nil, tc.addressGetError
					}
					return false, nil, nil
				}
			}

			result := l4NetLB.EnsureFrontend(nodeNamesForBYOIPTests, svc, time.Now())
			if tc.wantErrorContains != "" {
				if result.Error == nil {
					t.Fatalf("EnsureFrontend() returned nil error, want error containing %q", tc.wantErrorContains)
				}
				if !strings.Contains(result.Error.Error(), tc.wantErrorContains) {
					t.Errorf("EnsureFrontend() returned error %q, want it to contain %q", result.Error, tc.wantErrorContains)
				}
				if got := IsUserError(result.Error); got != tc.wantUserError {
					t.Errorf("IsUserError(%v) = %t, want %t", result.Error, got, tc.wantUserError)
				}
				// The pre-existing subnet pre-check leaves MetricsState untouched (classified by the caller);
				// only the new BYOIPv6 validation errors set it.
				if tc.enableBYOIPv6 && tc.wantUserError && result.MetricsState.Status != metrics.StatusUserError {
					t.Errorf("result.MetricsState.Status = %v, want %v", result.MetricsState.Status, metrics.StatusUserError)
				}
				if result.GCEResourceInError != tc.wantResourceInError {
					t.Errorf("result.GCEResourceInError = %q, want %q", result.GCEResourceInError, tc.wantResourceInError)
				}
				frName := l4NetLB.ipv6FRName()
				if _, err := composite.GetForwardingRule(l4NetLB.cloud, meta.RegionalKey(frName, l4NetLB.cloud.Region()), meta.VersionGA, klog.TODO()); err == nil || !utils.IsNotFoundError(err) {
					t.Errorf("forwarding rule %q should not exist after a failed validation, GetForwardingRule error = %v", frName, err)
				}
				return
			}
			if result.Error != nil {
				t.Fatalf("EnsureFrontend() returned error: %v", result.Error)
			}
			fwdRule := mustGetIPv6ForwardingRule(t, l4NetLB)
			if fwdRule.Subnetwork != "" {
				t.Errorf("fwdRule.Subnetwork = %q, want empty for BYOIPv6", fwdRule.Subnetwork)
			}
			if fwdRule.IpCollection != tc.wantFRIPCollection {
				t.Errorf("fwdRule.IpCollection = %q, want %q", fwdRule.IpCollection, tc.wantFRIPCollection)
			}
		})
	}
}

var nodeNamesForBYOIPTests = []string{"test-node-1"}

// TestResolveBYOIPv6Memo verifies that the static address is looked up once per
// sync and that EnsureFrontend resets the memo.
func TestResolveBYOIPv6Memo(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	byoipAddress, _ := byoipTestAddresses()

	svc := test.NewL4NetLBRBSService(8080)
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNamesForBYOIPTests)
	if err := l4NetLB.cloud.ReserveRegionAddress(byoipAddress, l4NetLB.cloud.Region()); err != nil {
		t.Fatalf("ReserveRegionAddress(%q) returned error: %v", byoipAddress.Name, err)
	}
	svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = byoipAddress.Name

	gets := 0
	mockGCE := l4NetLB.cloud.Compute().(*cloud.MockGCE)
	mockGCE.MockAddresses.GetHook = func(ctx context.Context, key *meta.Key, m *cloud.MockAddresses, options ...cloud.Option) (bool, *ga.Address, error) {
		if key.Name == byoipAddress.Name {
			gets++
		}
		return false, nil, nil
	}

	l4NetLB.Service = svc
	l4NetLB.byoIPv6 = nil
	for i := 0; i < 3; i++ {
		got, err := l4NetLB.resolveBYOIPv6()
		if err != nil {
			t.Fatalf("resolveBYOIPv6() returned error: %v", err)
		}
		want := byoIPv6Config{ipCollection: testIPCollection, addressName: byoipAddress.Name}
		if got != want {
			t.Errorf("resolveBYOIPv6() = %+v, want %+v", got, want)
		}
	}
	if gets != 1 {
		t.Errorf("static address was fetched %d times across 3 resolveBYOIPv6() calls, want 1", gets)
	}

	// EnsureFrontend resets the memo, so an annotation change is picked up.
	delete(svc.Annotations, annotations.StaticL4AddressesAnnotationKey)
	svc.Annotations[annotations.IPCollectionV6AnnotationKey] = testOtherIPCollection
	if result := l4NetLB.EnsureFrontend(nodeNamesForBYOIPTests, svc, time.Now()); result.Error != nil {
		t.Fatalf("EnsureFrontend() returned error: %v", result.Error)
	}
	if l4NetLB.byoIPv6 == nil || l4NetLB.byoIPv6.ipCollection != testOtherIPCollection || l4NetLB.byoIPv6.addressName != "" {
		t.Errorf("memo after EnsureFrontend = %+v, want ipCollection %q from annotation", l4NetLB.byoIPv6, testOtherIPCollection)
	}
}

// TestEnsureIPv6ForwardingRuleIPCollectionLookupError verifies that
// ensureIPv6ForwardingRule surfaces a failure to resolve the BYOIPv6
// configuration when it is called without a primed memo.
func TestEnsureIPv6ForwardingRuleIPCollectionLookupError(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()
	byoipAddress, _ := byoipTestAddresses()

	svc := test.NewL4NetLBRBSService(8080)
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}
	l4NetLB := mustSetupNetLBTestHandler(t, svc, nodeNamesForBYOIPTests)
	svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = byoipAddress.Name
	l4NetLB.Service = svc
	l4NetLB.byoIPv6 = nil

	mockGCE := l4NetLB.cloud.Compute().(*cloud.MockGCE)
	mockGCE.MockAddresses.GetHook = func(ctx context.Context, key *meta.Key, m *cloud.MockAddresses, options ...cloud.Option) (bool, *ga.Address, error) {
		return true, nil, &googleapi.Error{Code: 503, Message: "service unavailable"}
	}

	fr, syncStatus, err := l4NetLB.ensureIPv6ForwardingRule("backend-service-link")
	if err == nil {
		t.Fatalf("ensureIPv6ForwardingRule() returned nil error, want error")
	}
	if !strings.Contains(err.Error(), "error getting ipv6 forwarding rule ip collection") {
		t.Errorf("ensureIPv6ForwardingRule() returned error %q, want it to mention the ip collection lookup", err)
	}
	if fr != nil {
		t.Errorf("ensureIPv6ForwardingRule() returned forwarding rule %+v, want nil", fr)
	}
	if syncStatus != l4utils.ResourceResync {
		t.Errorf("ensureIPv6ForwardingRule() sync status = %v, want %v", syncStatus, l4utils.ResourceResync)
	}
}
