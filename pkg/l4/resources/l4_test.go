package resources

/*
Copyright 2020 The Kubernetes Authors.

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

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/compute/v1"
	ga "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	l4lbconfigv1 "k8s.io/ingress-gce/pkg/apis/l4lbconfig/v1"
	"k8s.io/ingress-gce/pkg/firewalls"
	"k8s.io/ingress-gce/pkg/flags"
	"k8s.io/ingress-gce/pkg/l4/address"
	"k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/l4/backends"
	"k8s.io/ingress-gce/pkg/l4/healthchecks"
	"k8s.io/ingress-gce/pkg/network"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"k8s.io/utils/strings/slices"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/filter"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/mock"
	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/cloud-provider-gcp/providers/gce"
	servicehelper "k8s.io/cloud-provider/service/helpers"
	"k8s.io/ingress-gce/pkg/composite"
	l4utils "k8s.io/ingress-gce/pkg/l4/utils"
	"k8s.io/ingress-gce/pkg/test"
	namer_util "k8s.io/ingress-gce/pkg/utils/namer"
)

const (
// TODO Uncomment after https://github.com/kubernetes/kubernetes/pull/87667 is available in vendor.
// eventMsgFirewallChange = "XPN Firewall change required by network admin"
)

var noInternalIPv6InSubnetError = regexp.MustCompile("subnet [a-z]([-a-z0-9]*[a-z0-9])? does not have internal IPv6 ranges, required for an internal IPv6 Service. You can specify an internal IPv6 subnet using the \"networking.gke.io/load-balancer-subnet\" annotation on the Service")

func getFakeGCECloud(vals gce.TestClusterValues) *gce.Cloud {
	fakeGCE := gce.NewFakeGCECloud(vals)
	// InsertHook required to assign an IP Address for forwarding rule
	(fakeGCE.Compute().(*cloud.MockGCE)).MockAddresses.InsertHook = mock.InsertAddressHook
	(fakeGCE.Compute().(*cloud.MockGCE)).MockAlphaAddresses.X = mock.AddressAttributes{}
	(fakeGCE.Compute().(*cloud.MockGCE)).MockAddresses.X = mock.AddressAttributes{}
	(fakeGCE.Compute().(*cloud.MockGCE)).MockForwardingRules.InsertHook = mock.InsertFwdRuleHook
	(fakeGCE.Compute().(*cloud.MockGCE)).MockForwardingRules.PatchHook = PatchForwardingRuleHook
	(fakeGCE.Compute().(*cloud.MockGCE)).MockRegionBackendServices.UpdateHook = mock.UpdateRegionBackendServiceHook
	(fakeGCE.Compute().(*cloud.MockGCE)).MockHealthChecks.UpdateHook = mock.UpdateHealthCheckHook
	(fakeGCE.Compute().(*cloud.MockGCE)).MockFirewalls.PatchHook = mock.UpdateFirewallHook

	return fakeGCE
}

func contains(slice []string, target string) bool {
	for _, item := range slice {
		if item == target {
			return true
		}
	}
	return false
}

func PatchForwardingRuleHook(ctx context.Context, key *meta.Key, obj *ga.ForwardingRule, m *cloud.MockForwardingRules, options ...cloud.Option) error {
	if !key.Valid() {
		return fmt.Errorf("invalid GCE key (%+v)", key)
	}

	mRules := m.Objects
	existingObj, ok := mRules[*key]
	if !ok {
		return fmt.Errorf("MockForwardingRule %v does not exists", key)
	}

	existingFr := existingObj.ToGA()

	// Patch only patchable fields if not empty or in ForceSendFields ( simulating json omitempty)
	if contains(obj.ForceSendFields, "AllowGlobalAccess") || obj.AllowGlobalAccess {
		existingFr.AllowGlobalAccess = obj.AllowGlobalAccess
	}

	if contains(obj.ForceSendFields, "NetworkTier") || obj.NetworkTier != "" {
		existingFr.NetworkTier = obj.NetworkTier
	}

	mRules[*key] = &cloud.MockForwardingRulesObj{Obj: existingFr}
	return nil
}

func TestEnsureInternalBackendServiceUpdates(t *testing.T) {
	t.Parallel()
	fakeGCE := getFakeGCECloud(gce.DefaultTestClusterValues())

	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)
	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	bsName := l4.namer.L4Backend(l4.Service.Namespace, l4.Service.Name)
	backendParams := backends.L4BackendServiceParams{
		Name:                     bsName,
		HealthCheckLink:          "",
		Protocol:                 "TCP",
		SessionAffinity:          string(svc.Spec.SessionAffinity),
		Scheme:                   string(cloud.SchemeInternal),
		NamespacedName:           l4.NamespacedName,
		NetworkInfo:              network.DefaultNetwork(fakeGCE),
		ConnectionTrackingPolicy: noConnectionTrackingPolicy,
	}
	_, wasUpdate, err := l4.backendPool.EnsureL4BackendService(backendParams, klog.TODO())
	if err != nil {
		t.Errorf("Failed to ensure backend service  %s - err %v", bsName, err)
	}
	if !wasUpdate {
		t.Errorf("First ensure of a Backend Service %s should be an update/create", bsName)
	}

	backendParams.SessionAffinity = string(v1.ServiceAffinityNone)
	// Update the Internal Backend Service with a new ServiceAffinity
	_, wasUpdate, err = l4.backendPool.EnsureL4BackendService(backendParams, klog.TODO())
	if err != nil {
		t.Errorf("Failed to ensure backend service  %s - err %v", bsName, err)
	}
	if !wasUpdate {
		t.Errorf("A change in Backend Service %s should be reported as update but it was not ", bsName)
	}
	key := meta.RegionalKey(bsName, l4.cloud.Region())
	bs, err := composite.GetBackendService(l4.cloud, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Failed to get backend service  %s - err %v", bsName, err)
	}
	if bs.SessionAffinity != strings.ToUpper(string(v1.ServiceAffinityNone)) {
		t.Errorf("Expected session affinity '%s' in %+v, Got '%s'", strings.ToUpper(string(v1.ServiceAffinityNone)), bs, bs.SessionAffinity)
	}
	// Change the Connection Draining timeout to a different value manually. Also update session Affinity to trigger
	// an update in the Ensure method. The timeout value should not be reconciled.
	newTimeout := int64(backends.DefaultConnectionDrainingTimeoutSeconds * 2)
	bs.ConnectionDraining.DrainingTimeoutSec = newTimeout
	bs.SessionAffinity = strings.ToUpper(string(v1.ServiceAffinityClientIP))
	err = composite.UpdateBackendService(l4.cloud, key, bs, klog.TODO())
	if err != nil {
		t.Errorf("Failed to update backend service with new connection draining timeout - err %v", err)
	}
	// ensure the backend back to previous params
	bs, _, err = l4.backendPool.EnsureL4BackendService(backendParams, klog.TODO())
	if err != nil {
		t.Errorf("Failed to ensure backend service  %s - err %v", bsName, err)
	}
	if bs.SessionAffinity != strings.ToUpper(string(v1.ServiceAffinityNone)) {
		t.Errorf("Backend service did not get updated.")
	}
	if bs.ConnectionDraining.DrainingTimeoutSec != newTimeout {
		t.Errorf("Connection Draining timeout got reconciled to %d, expected %d", bs.ConnectionDraining.DrainingTimeoutSec, newTimeout)
	}

	// check if triggering ensure with the same params does not cause an update
	bs, wasUpdate, err = l4.backendPool.EnsureL4BackendService(backendParams, klog.TODO())
	if err != nil {
		t.Errorf("Failed to ensure backend service  %s - err %v", bsName, err)
	}
	if wasUpdate {
		t.Errorf("Ensure with the same parameters should result in no update reported")
	}
}

func TestEnsureInternalLoadBalancer(t *testing.T) {
	cases := []struct {
		desc        string
		networkInfo *network.NetworkInfo
	}{
		{
			desc: "default network",
		},
		{
			desc: "non default network",
			networkInfo: &network.NetworkInfo{
				IsDefault:     false,
				K8sNetwork:    "secondary",
				NetworkURL:    "secondaryNetURL",
				SubnetworkURL: "secondarySubnetURL",
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			nodeNames := []string{"test-node-1"}
			vals := gce.DefaultTestClusterValues()
			fakeGCE := getFakeGCECloud(vals)

			svc := test.NewL4ILBService(false, 8080)
			namer := namer_util.NewL4Namer(kubeSystemUID, nil)

			var networkInfo *network.NetworkInfo
			if tc.networkInfo != nil {
				networkInfo = tc.networkInfo
			} else {
				networkInfo = network.DefaultNetwork(fakeGCE)
			}
			l4ilbParams := &L4ILBParams{
				Service:         svc,
				Cloud:           fakeGCE,
				Namer:           namer,
				Recorder:        record.NewFakeRecorder(100),
				NetworkResolver: network.NewFakeResolver(networkInfo),
			}
			l4 := NewL4Handler(l4ilbParams, klog.TODO())
			l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

			if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
				t.Errorf("Unexpected error when adding nodes %v", err)
			}

			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			if len(result.Status.Ingress) == 0 {
				t.Errorf("Got empty loadBalancer status using handler %v", l4)
			}
			assertILBResources(t, l4, nodeNames, result.Annotations)

			backendServiceName := l4.namer.L4Backend(l4.Service.Namespace, l4.Service.Name)
			key := meta.RegionalKey(backendServiceName, l4.cloud.Region())
			bs, err := composite.GetBackendService(l4.cloud, key, meta.VersionGA, klog.TODO())
			if err != nil {
				t.Errorf("Failed to lookup backend service, err %v", err)
			}
			if len(bs.Backends) != 0 {
				// Backends are populated by NEG linker.
				t.Errorf("Unexpected backends list - %v, expected empty", bs.Backends)
			}
			// Add a backend list to simulate NEG linker populating the backends.
			bs.Backends = []*composite.Backend{{Group: "test"}}
			if err := composite.UpdateBackendService(l4.cloud, key, bs, klog.TODO()); err != nil {
				t.Errorf("Failed updating backend service, err %v", err)
			}
			// Simulate a periodic sync. The backends list should not be reconciled.
			result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			if len(result.Status.Ingress) == 0 {
				t.Errorf("Got empty loadBalancer status using handler %v", l4)
			}
			assertILBResources(t, l4, nodeNames, result.Annotations)
			bs, err = composite.GetBackendService(l4.cloud, meta.RegionalKey(backendServiceName, l4.cloud.Region()), meta.VersionGA, klog.TODO())
			if err != nil {
				t.Errorf("Failed to lookup backend service, err %v", err)
			}
			if len(bs.Backends) == 0 {
				t.Errorf("Backends got reconciled by the periodic sync")
			}
		})
	}
}

func TestEnsureInternalLoadBalancerTypeChange(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Unexpected error %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)

	// Now add the latest annotation and change scheme to external
	svc.Annotations[gce.ServiceAnnotationLoadBalancerType] = ""
	// This will be invoked by service_controller
	if result = l4.EnsureInternalLoadBalancerDeleted(svc); result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	assertILBResourcesDeleted(t, l4)
}

func TestEnsureInternalLoadBalancerWithExistingResources(t *testing.T) {
	t.Parallel()

	vals := gce.DefaultTestClusterValues()
	nodeNames := []string{"test-node-1"}

	fakeGCE := getFakeGCECloud(vals)
	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}

	lbName := l4.namer.L4Backend(svc.Namespace, svc.Name)

	// Create the expected resources necessary for an Internal Load Balancer
	sharedHC := !servicehelper.RequestsOnlyLocalTraffic(svc)
	defaultNetwork := network.DefaultNetwork(fakeGCE)
	hcResult := l4.healthChecks.EnsureHealthCheckWithFirewall(l4.Service, l4.namer, sharedHC, meta.Global, utils.ILB, []string{}, *defaultNetwork, klog.TODO())

	if hcResult.Err != nil {
		t.Errorf("Failed to create healthcheck, err %v", hcResult.Err)
	}
	backendParams := backends.L4BackendServiceParams{
		Name:                     lbName,
		HealthCheckLink:          hcResult.HCLink,
		Protocol:                 "TCP",
		SessionAffinity:          string(svc.Spec.SessionAffinity),
		Scheme:                   string(cloud.SchemeInternal),
		NamespacedName:           l4.NamespacedName,
		NetworkInfo:              defaultNetwork,
		ConnectionTrackingPolicy: noConnectionTrackingPolicy,
	}
	_, _, err := l4.backendPool.EnsureL4BackendService(backendParams, klog.TODO())
	if err != nil {
		t.Errorf("Failed to create backendservice, err %v", err)
	}
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)
}

// TestEnsureInternalLoadBalancerClearPreviousResources creates ILB resources with incomplete configuration and verifies
// that they are updated when the controller processes the load balancer service.
func TestEnsureInternalLoadBalancerClearPreviousResources(t *testing.T) {
	t.Parallel()

	vals := gce.DefaultTestClusterValues()
	nodeNames := []string{"test-node-1"}

	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4ILBService(true, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	_, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName)
	if err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}

	lbName := l4.namer.L4Backend(svc.Namespace, svc.Name)
	frName := l4.GetFRName()
	key, err := composite.CreateKey(l4.cloud, frName, meta.Regional)
	if err != nil {
		t.Errorf("Unexpected error when creating key - %v", err)
	}

	// Create a ForwardingRule that's missing an IP address
	existingFwdRule := &composite.ForwardingRule{
		Name:                frName,
		IPAddress:           "",
		Ports:               []string{"123"},
		IPProtocol:          "TCP",
		LoadBalancingScheme: string(cloud.SchemeInternal),
	}
	if err = composite.CreateForwardingRule(l4.cloud, key, existingFwdRule, klog.TODO()); err != nil {
		t.Errorf("Failed to create fake forwarding rule %s, err %v", lbName, err)
	}
	key.Name = lbName
	// Create a Firewall that's missing a Description
	existingFirewall := &compute.Firewall{
		Name:    lbName,
		Network: fakeGCE.NetworkURL(),
		Allowed: []*compute.FirewallAllowed{
			{
				IPProtocol: "tcp",
				Ports:      []string{"123"},
			},
		},
	}
	if err = fakeGCE.CreateFirewall(existingFirewall); err != nil {
		t.Errorf("fakeGCE.CreateFirewall(%v) returned error %v", existingFirewall, err)
	}

	sharedHealthCheck := !servicehelper.RequestsOnlyLocalTraffic(svc)
	hcName := l4.namer.L4HealthCheck(svc.Namespace, svc.Name, sharedHealthCheck)

	// Create a healthcheck with an incomplete fields
	existingHC := &composite.HealthCheck{Name: hcName}
	// hcName will be same as lbName since this service uses trafficPolicy Local. So the same key can be used.
	if err = composite.CreateHealthCheck(fakeGCE, key, existingHC, klog.TODO()); err != nil {
		t.Errorf("Failed to create fake healthcheck %s, err %v", hcName, err)
	}

	// Create a backend Service that's missing Description and Backends
	existingBS := &composite.BackendService{
		Name:                lbName,
		Protocol:            "TCP",
		LoadBalancingScheme: string(cloud.SchemeInternal),
	}

	if err = composite.CreateBackendService(fakeGCE, key, existingBS, klog.TODO()); err != nil {
		t.Errorf("Failed to create fake backend service %s, err %v", lbName, err)
	}
	key.Name = frName
	// Set the backend service link correctly, so that forwarding rule comparison works correctly
	existingFwdRule.BackendService = cloud.SelfLink(meta.VersionGA, vals.ProjectID, "backendServices", meta.RegionalKey(existingBS.Name, vals.Region))
	if err = composite.DeleteForwardingRule(fakeGCE, key, meta.VersionGA, klog.TODO()); err != nil {
		t.Errorf("Failed to delete forwarding rule, err %v", err)
	}
	if err = composite.CreateForwardingRule(fakeGCE, key, existingFwdRule, klog.TODO()); err != nil {
		t.Errorf("Failed to update forwarding rule with new BS link, err %v", err)
	}
	if result := l4.EnsureInternalLoadBalancer(nodeNames, svc); result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer %s, err %v", lbName, result.Error)
	}
	key.Name = frName
	// Expect new resources with the correct attributes to be created
	newFwdRule, err := composite.GetForwardingRule(fakeGCE, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Failed to lookup forwarding rule %s, err %v", lbName, err)
	}
	if newFwdRule == existingFwdRule {
		t.Errorf("Expected incomplete forwarding rule to be updated")
	}

	newFirewall, err := fakeGCE.GetFirewall(lbName)
	if err != nil {
		t.Errorf("Failed to lookup firewall rule %s, err %v", lbName, err)
	}
	if newFirewall == existingFirewall {
		t.Errorf("Expected incomplete firewall rule to be updated")
	}

	key.Name = lbName
	newHC, err := composite.GetHealthCheck(fakeGCE, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Failed to lookup healthcheck %s, err %v", lbName, err)
	}
	if newHC == existingHC || newHC.SelfLink == "" {
		t.Errorf("Expected incomplete healthcheck to be updated")
	}

	newBS, err := composite.GetBackendService(fakeGCE, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Failed to lookup backend service %s, err %v", lbName, err)
	}
	if newBS == existingBS {
		t.Errorf("Expected incomplete backend service to be updated")
	}
}

// TestUpdateResourceLinks verifies that an existing backend service created with different healthchecks is reconciled
// upon load balancer sync. The other healthchecks are not deleted.
func TestUpdateResourceLinks(t *testing.T) {
	t.Parallel()

	vals := gce.DefaultTestClusterValues()
	nodeNames := []string{"test-node-1"}

	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4ILBService(true, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	_, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName)
	if err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}

	lbName := l4.namer.L4Backend(svc.Namespace, svc.Name)
	key, err := composite.CreateKey(l4.cloud, lbName, meta.Regional)
	if err != nil {
		t.Errorf("Unexpected error when creating key - %v", err)
	}
	key.Name = "hc1"
	hc1 := &composite.HealthCheck{Name: "hc1"}
	if err = composite.CreateHealthCheck(fakeGCE, key, hc1, klog.TODO()); err != nil {
		t.Errorf("Failed to create fake healthcheck hc1 , err %v", err)
	}

	key.Name = "hc2"
	hc2 := &composite.HealthCheck{Name: "hc2"}
	if err = composite.CreateHealthCheck(fakeGCE, key, hc2, klog.TODO()); err != nil {
		t.Errorf("Failed to create fake healthcheck hc2, err %v", err)
	}

	key.Name = lbName
	// Create a backend Service that's missing Description and Backends
	existingBS := &composite.BackendService{
		Name:                lbName,
		Protocol:            "TCP",
		LoadBalancingScheme: string(cloud.SchemeInternal),
		HealthChecks:        []string{"hc1", "hc2"},
	}

	if err = composite.CreateBackendService(fakeGCE, key, existingBS, klog.TODO()); err != nil {
		t.Errorf("Failed to create fake backend service %s, err %v", lbName, err)
	}
	bs, err := composite.GetBackendService(fakeGCE, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Failed to lookup backend service")
	}
	if !reflect.DeepEqual(bs.HealthChecks, []string{"hc1", "hc2"}) {
		t.Errorf("Unexpected healthchecks in backend service - %v", bs.HealthChecks)
	}
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer %s, err %v", lbName, result.Error)
	}
	// verifies that the right healthcheck is present
	assertILBResources(t, l4, nodeNames, result.Annotations)

	// ensure that the other healthchecks still exist.
	key.Name = "hc1"
	if hc1, err = composite.GetHealthCheck(fakeGCE, key, meta.VersionGA, klog.TODO()); err != nil {
		t.Errorf("Failed to lookup healthcheck - hc1")
	}
	if hc1 == nil {
		t.Errorf("Got nil healthcheck")
	}
	key.Name = "hc2"
	if hc2, err = composite.GetHealthCheck(fakeGCE, key, meta.VersionGA, klog.TODO()); err != nil {
		t.Errorf("Failed to lookup healthcheck - hc1")
	}
	if hc2 == nil {
		t.Errorf("Got nil healthcheck")
	}
}

func TestEnsureInternalLoadBalancerHealthCheckConfigurable(t *testing.T) {
	t.Parallel()

	vals := gce.DefaultTestClusterValues()
	nodeNames := []string{"test-node-1"}

	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4ILBService(true, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	_, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName)
	if err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	lbName := l4.namer.L4Backend(svc.Namespace, svc.Name)
	key, err := composite.CreateKey(l4.cloud, lbName, meta.Regional)
	if err != nil {
		t.Errorf("Unexpected error when creating key - %v", err)
	}
	sharedHealthCheck := !servicehelper.RequestsOnlyLocalTraffic(svc)
	hcName := l4.namer.L4HealthCheck(svc.Namespace, svc.Name, sharedHealthCheck)

	// Create a healthcheck with an incorrect threshold, default value is 8s.
	existingHC := &composite.HealthCheck{Name: hcName, CheckIntervalSec: 6000}
	if err = composite.CreateHealthCheck(fakeGCE, key, existingHC, klog.TODO()); err != nil {
		t.Errorf("Failed to create fake healthcheck %s, err %v", hcName, err)
	}

	if result := l4.EnsureInternalLoadBalancer(nodeNames, svc); result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer %s, err %v", lbName, result.Error)
	}

	newHC, err := composite.GetHealthCheck(fakeGCE, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Failed to lookup healthcheck %s, err %v", lbName, err)
	}
	if newHC.CheckIntervalSec != existingHC.CheckIntervalSec {
		t.Errorf("Check interval got incorrectly reconciled")
	}
}

func TestEnsureInternalLoadBalancerDeleted(t *testing.T) {
	t.Parallel()

	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	nodeNames := []string{"test-node-1"}
	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)

	// Delete the loadbalancer.
	result = l4.EnsureInternalLoadBalancerDeleted(svc)
	if result.Error != nil {
		t.Errorf("Unexpected error %v", result.Error)
	}
	assertILBResourcesDeleted(t, l4)
}

func TestEnsureInternalLoadBalancerDeletedTwiceDoesNotError(t *testing.T) {
	t.Parallel()

	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	nodeNames := []string{"test-node-1"}
	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)

	// Delete the loadbalancer
	result = l4.EnsureInternalLoadBalancerDeleted(svc)
	if result.Error != nil {
		t.Errorf("Unexpected error %v", result.Error)
	}
	assertILBResourcesDeleted(t, l4)

	// Deleting the loadbalancer and resources again should not cause an error.
	result = l4.EnsureInternalLoadBalancerDeleted(svc)
	if result.Error != nil {
		t.Errorf("Unexpected error %v", result.Error)
	}
	assertILBResourcesDeleted(t, l4)
}

func TestEnsureInternalLoadBalancerDeletedWithSharedHC(t *testing.T) {
	t.Parallel()

	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	(fakeGCE.Compute().(*cloud.MockGCE)).MockHealthChecks.DeleteHook = test.DeleteHealthCheckResourceInUseErrorHook
	nodeNames := []string{"test-node-1"}
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	svc, l4, result := ensureService(fakeGCE, namer, nodeNames, vals.ZoneName, 8080, t)
	if result != nil && result.Error != nil {
		t.Fatalf("Error ensuring service err: %v", result.Error)
	}

	// Delete the loadbalancer.
	result = l4.EnsureInternalLoadBalancerDeleted(svc)
	if result.Error != nil {
		t.Errorf("Unexpected error %v", result.Error)
	}
	// When health check is shared we expectEqual that hc firewall rule will not be deleted.
	hcFwName := l4.namer.L4HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, true)
	firewall, err := l4.cloud.GetFirewall(hcFwName)
	if err != nil || firewall == nil {
		t.Errorf("Expected firewall exists err: %v, fwR: %v", err, firewall)
	}
}

func TestHealthCheckFirewallDeletionWithNetLB(t *testing.T) {
	t.Parallel()
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	nodeNames := []string{"test-node-1"}
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	// Create ILB Service
	ilbSvc, l4, result := ensureService(fakeGCE, namer, nodeNames, vals.ZoneName, 8081, t)
	if result != nil && result.Error != nil {
		t.Fatalf("Error ensuring service err: %v", result.Error)
	}

	// Create NetLB Service
	netlbSvc := test.NewL4NetLBRBSService(8080)
	l4NetLBParams := &L4NetLBParams{
		Service:         netlbSvc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4NetLB := NewL4NetLB(l4NetLBParams, klog.TODO())
	// make sure both ilb and netlb use the same l4 healthcheck instance
	l4NetLB.healthChecks = l4.healthChecks

	// create netlb resources
	xlbResult := l4NetLB.EnsureFrontend(nodeNames, netlbSvc, time.Now())
	if xlbResult.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", xlbResult.Error)
	}
	if len(xlbResult.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4NetLB)
	}
	l4NetLB.Service.Annotations = xlbResult.Annotations
	assertNetLBResources(t, l4NetLB, nodeNames)

	// Delete the ILB loadbalancer
	result = l4.EnsureInternalLoadBalancerDeleted(ilbSvc)
	if result.Error != nil {
		t.Errorf("Unexpected error %v", result.Error)
	}

	// When NetLB health check uses the same firewall rules we expectEqual that hc firewall rule will not be deleted.
	hcName := l4.namer.L4HealthCheck(l4.Service.Namespace, l4.Service.Name, true)
	hcFwName := l4.namer.L4HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, true)
	firewall, err := l4.cloud.GetFirewall(hcFwName)
	if err != nil {
		t.Errorf("Expected error: firewall exists, got %v", err)
	}
	if firewall == nil {
		t.Error("Healthcheck Firewall should still exist, got nil")
	}

	// The healthcheck itself should be deleted.
	healthcheck, err := l4.cloud.GetHealthCheck(hcName)
	if err == nil || healthcheck != nil {
		t.Errorf("Expected error when looking up shared healthcheck after deletion")
	}
}

func ensureService(fakeGCE *gce.Cloud, namer *namer_util.L4Namer, nodeNames []string, zoneName string, port int, t *testing.T) (*v1.Service, *L4, *L4ILBSyncResult) {
	svc := test.NewL4ILBService(false, port)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, zoneName); err != nil {
		return nil, nil, &L4ILBSyncResult{Error: fmt.Errorf("Unexpected error when adding nodes %v", err)}
	}
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		return nil, nil, result
	}
	if len(result.Status.Ingress) == 0 {
		result.Error = fmt.Errorf("Got empty loadBalancer status using handler %v", l4)
		return nil, nil, result
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)
	return svc, l4, nil
}

func TestEnsureInternalLoadBalancerWithSpecialHealthCheck(t *testing.T) {
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	nodeNames := []string{"test-node-1"}
	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}

	healthCheckNodePort := int32(10101)
	svc.Spec.HealthCheckNodePort = healthCheckNodePort
	svc.Spec.Type = v1.ServiceTypeLoadBalancer
	svc.Spec.ExternalTrafficPolicy = v1.ServiceExternalTrafficPolicyTypeLocal

	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)

	lbName := l4.namer.L4Backend(svc.Namespace, svc.Name)
	key, err := composite.CreateKey(l4.cloud, lbName, meta.Global)
	if err != nil {
		t.Errorf("Unexpected error when creating key - %v", err)
	}
	hc, err := composite.GetHealthCheck(l4.cloud, key, meta.VersionGA, klog.TODO())
	if err != nil || hc == nil {
		t.Errorf("Failed to get healthcheck, err %v", err)
	}
	if hc.HttpHealthCheck.Port != int64(healthCheckNodePort) {
		t.Errorf("Unexpected port in healthcheck, expected %d, Got %d", healthCheckNodePort, hc.HttpHealthCheck.Port)
	}
}

type EnsureILBParams struct {
	service         *v1.Service
	networkResolver network.Resolver
}

// newEnsureILBParams is the constructor of EnsureILBParams.
func newEnsureILBParams() *EnsureILBParams {
	return &EnsureILBParams{
		test.NewL4ILBService(false, 8080),
		nil,
	}
}

// TestEnsureInternalLoadBalancerErrors tests the function
// EnsureInternalLoadBalancer, making sure the system won't panic when
// exceptions raised by gce.
func TestEnsureInternalLoadBalancerErrors(t *testing.T) {
	vals := gce.DefaultTestClusterValues()
	var params *EnsureILBParams

	for desc, tc := range map[string]struct {
		adjustParams func(*EnsureILBParams)
		injectMock   func(*cloud.MockGCE)
	}{
		"EnsureInternalBackendService failed": {
			injectMock: func(c *cloud.MockGCE) {
				c.MockRegionBackendServices.GetHook = mock.GetRegionBackendServicesErrHook
			},
		},
		"Create internal health check failed": {
			injectMock: func(c *cloud.MockGCE) {
				c.MockHealthChecks.GetHook = mock.GetHealthChecksInternalErrHook
			},
		},
		"Create firewall failed": {
			injectMock: func(c *cloud.MockGCE) {
				c.MockFirewalls.InsertHook = mock.InsertFirewallsUnauthorizedErrHook
			},
		},
		"Create region forwarding rule failed": {
			injectMock: func(c *cloud.MockGCE) {
				c.MockForwardingRules.InsertHook = mock.InsertForwardingRulesInternalErrHook
			},
		},
		"Get region forwarding rule failed": {
			injectMock: func(c *cloud.MockGCE) {
				c.MockForwardingRules.GetHook = mock.GetForwardingRulesInternalErrHook
			},
		},
		"Delete region forwarding rule failed": {
			injectMock: func(c *cloud.MockGCE) {
				c.MockForwardingRules.DeleteHook = mock.DeleteForwardingRuleErrHook
			},
		},
		"Network resolution failed": {
			adjustParams: func(params *EnsureILBParams) {
				params.networkResolver = network.NewFakeResolverWithError(fmt.Errorf("Failed to resolver network"))
			},
		},
	} {
		t.Run(desc, func(t *testing.T) {
			nodeNames := []string{"test-node-1"}
			params = newEnsureILBParams()
			if tc.adjustParams != nil {
				tc.adjustParams(params)
			}
			namer := namer_util.NewL4Namer(kubeSystemUID, nil)
			fakeGCE := getFakeGCECloud(gce.DefaultTestClusterValues())
			l4ilbParams := &L4ILBParams{
				Service:         params.service,
				Cloud:           fakeGCE,
				Namer:           namer,
				Recorder:        record.NewFakeRecorder(100),
				NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
			}
			if params.networkResolver != nil {
				l4ilbParams.NetworkResolver = params.networkResolver
			}
			l4 := NewL4Handler(l4ilbParams, klog.TODO())
			l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

			// lbName :=l4.namer.L4Backend(params.service.Namespace, params.service.Name)
			frName := l4.GetFRName()
			key, err := composite.CreateKey(l4.cloud, frName, meta.Regional)
			if err != nil {
				t.Errorf("Unexpected error when creating key - %v", err)
			}
			_, err = test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName)
			if err != nil {
				t.Errorf("Unexpected error when adding nodes %v", err)
			}
			// Create a dummy forwarding rule in order to trigger a delete in the EnsureInternalLoadBalancer function.
			if err = composite.CreateForwardingRule(l4.cloud, key, &composite.ForwardingRule{Name: frName}, klog.TODO()); err != nil {
				t.Errorf("Failed to create fake forwarding rule %s, err %v", frName, err)
			}
			// Inject error hooks after creating the forwarding rule.
			if tc.injectMock != nil {
				tc.injectMock(fakeGCE.Compute().(*cloud.MockGCE))
			}
			result := l4.EnsureInternalLoadBalancer(nodeNames, params.service)
			if result.Error == nil {
				t.Errorf("Expected error when %s", desc)
			}
			if result.Status != nil {
				t.Errorf("Expected empty status when %s, Got %v", desc, result.Status)
			}
		})
	}
}

/* TODO uncomment after https://github.com/kubernetes/kubernetes/pull/87667 is available in vendor
func TestEnsureLoadBalancerDeletedSucceedsOnXPN(t *testing.T) {
	t.Parallel()

	vals := gce.DefaultTestClusterValues()
	vals.OnXPN = true
	fakeGCE := gce.NewFakeGCECloud(vals)
	c := fakeGCE.Compute().(*cloud.MockGCE)
	svc := test.NewL4ILBService(false, 8080)
	nodeNames := []string{"test-node-1"}
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)
	recorder := record.NewFakeRecorder(100)
	l4 := NewL4Handler(svc, fakeGCE, meta.Regional, namer, recorder, &sync.Mutex{}))
	_, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName)
	if err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	fwName :=l4.namer.L4Backend(svc.Namespace, svc.Name)
	status, err :=l4.EnsureInternalLoadBalancer(nodeNames, svc, &metrics.L4ILBServiceState{})
	if err != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", err)
	}
	if len(status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, svc, l4, nodeNames)

	c.MockFirewalls.DeleteHook = mock.DeleteFirewallsUnauthorizedErrHook

	err =l4.EnsureInternalLoadBalancerDeleted(svc)
	if err != nil {
		t.Errorf("Failed to delete loadBalancer, err %v", err)
	}
	gcloudcmd := gce.FirewallToGCloudDeleteCmd(fwName, fakeGCE.ProjectID())
	XPNErrMsg := fmt.Sprintf("%s %s: `%v`", v1.EventTypeNormal, eventMsgFirewallChange, gcloudcmd)
	err = test.CheckEvent(recorder, XPNErrMsg, true)
	if err != nil {
		t.Errorf("Failed to check event, err %v", err)
	}
}
*/

func TestEnsureInternalLoadBalancerEnableGlobalAccess(t *testing.T) {
	t.Parallel()

	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	nodeNames := []string{"test-node-1"}
	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	frName := l4.GetFRName()
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)

	// Change service to include the global access annotation
	svc.Annotations[gce.ServiceAnnotationILBAllowGlobalAccess] = "true"
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)
	descString, err := utils.MakeL4LBServiceDescription(utils.ServiceKeyFunc(svc.Namespace, svc.Name), "1.2.3.0", meta.VersionGA, false, utils.ILB)
	if err != nil {
		t.Errorf("Unexpected error when creating description - %v", err)
	}
	key, err := composite.CreateKey(l4.cloud, frName, meta.Regional)
	if err != nil {
		t.Errorf("Unexpected error when creating key - %v", err)
	}
	fwdRule, err := composite.GetForwardingRule(l4.cloud, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error when looking up forwarding rule - %v", err)
	}
	if !fwdRule.AllowGlobalAccess {
		t.Errorf("Unexpected false value for AllowGlobalAccess")
	}
	if fwdRule.Description != descString {
		t.Errorf("Expected description %s, Got %s", descString, fwdRule.Description)
	}
	// remove the annotation and disable global access.
	delete(svc.Annotations, gce.ServiceAnnotationILBAllowGlobalAccess)
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	// make sure GlobalAccess field is off.
	fwdRule, err = composite.GetForwardingRule(l4.cloud, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error when looking up forwarding rule - %v", err)
	}

	if fwdRule.AllowGlobalAccess {
		t.Errorf("Unexpected true value for AllowGlobalAccess")
	}
	if fwdRule.Description != descString {
		t.Errorf("Expected description %s, Got %s", descString, fwdRule.Description)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)
	// Delete the service
	result = l4.EnsureInternalLoadBalancerDeleted(svc)
	if result.Error != nil {
		t.Errorf("Unexpected error %v", err)
	}
	assertILBResourcesDeleted(t, l4)
}

func TestEnsureInternalLoadBalancerCustomSubnet(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResourcesWithCustomSubnet(t, l4, nodeNames, result.Annotations, l4.cloud.SubnetworkURL())

	frName := l4.GetFRName()
	fwdRule, err := composite.GetForwardingRule(l4.cloud, meta.RegionalKey(frName, l4.cloud.Region()), meta.VersionGA, klog.TODO())
	if err != nil || fwdRule == nil {
		t.Errorf("Unexpected error looking up forwarding rule - err %v", err)
	}
	if fwdRule.Subnetwork != "" {
		t.Errorf("Unexpected subnet value %s in ILB ForwardingRule", fwdRule.Subnetwork)
	}

	subnetNames := []string{
		"test-subnet",
		"another-subnet",
		"even-one-more-subnet",
	}
	for _, subnetName := range subnetNames {
		key := meta.RegionalKey(subnetName, l4.cloud.Region())
		subnetToCreate := &ga.Subnetwork{}
		err := l4.cloud.Compute().(*cloud.MockGCE).Subnetworks().Insert(context.TODO(), key, subnetToCreate)
		if err != nil {
			t.Fatalf("failed to create subnet %v, error: %v", subnetToCreate, err)
		}
	}

	// Change service to include the global access annotation and request static ip
	requestedIP := "4.5.6.7"
	svc.Annotations[gce.ServiceAnnotationILBSubnet] = subnetNames[0]
	svc.Spec.LoadBalancerIP = requestedIP
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if err != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", err)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResourcesWithCustomSubnet(t, l4, nodeNames, result.Annotations, subnetNames[0])
	if result.Status.Ingress[0].IP != requestedIP {
		t.Fatalf("Reserved IP %s not propagated, Got '%s'", requestedIP, result.Status.Ingress[0].IP)
	}

	// Change to a different subnet
	svc.Annotations[gce.ServiceAnnotationILBSubnet] = subnetNames[1]
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResourcesWithCustomSubnet(t, l4, nodeNames, result.Annotations, subnetNames[1])
	if result.Status.Ingress[0].IP != requestedIP {
		t.Errorf("Reserved IP %s not propagated, Got %s", requestedIP, result.Status.Ingress[0].IP)
	}

	// Verify new annotation "networking.gke.io/load-balancer-subnet" works and get prioritized.
	svc.Annotations[annotations.CustomSubnetAnnotationKey] = subnetNames[2]
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResourcesWithCustomSubnet(t, l4, nodeNames, result.Annotations, subnetNames[2])
	if result.Status.Ingress[0].IP != requestedIP {
		t.Errorf("Reserved IP %s not propagated, Got %s", requestedIP, result.Status.Ingress[0].IP)
	}

	// remove both annotations - ILB should revert to default subnet.
	delete(svc.Annotations, gce.ServiceAnnotationILBSubnet)
	delete(svc.Annotations, annotations.CustomSubnetAnnotationKey)
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	assertILBResourcesWithCustomSubnet(t, l4, nodeNames, result.Annotations, l4.cloud.SubnetworkURL())
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	fwdRule, err = composite.GetForwardingRule(l4.cloud, meta.RegionalKey(frName, l4.cloud.Region()), meta.VersionGA, klog.TODO())
	if err != nil || fwdRule == nil {
		t.Errorf("Unexpected error %v", err)
	}
	if fwdRule.Subnetwork != "" {
		t.Errorf("Unexpected subnet value '%s' in ILB ForwardingRule.", fwdRule.Subnetwork)
	}
	// Delete the loadbalancer
	result = l4.EnsureInternalLoadBalancerDeleted(svc)
	if result.Error != nil {
		t.Errorf("Unexpected error deleting loadbalancer - err %v", result.Error)
	}
	assertILBResourcesDeleted(t, l4)
}

func TestDualStackILBBadCustomSubnet(t *testing.T) {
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
			desc:                 "Should return error on external ipv6 subnet",
			subnetIpv6AccessType: subnetExternalIPv6AccessType,
			subnetStackType:      "IPV4_IPV6",
		},
		{
			desc:                 "External IPv6 subnet",
			subnetIpv6AccessType: subnetExternalIPv6AccessType,
			subnetStackType:      "IPV6_ONLY",
		},
	}

	for _, tc := range testCases {
		tc := tc

		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			ipFamilies := []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}
			svc := test.NewL4ILBDualStackService(8080, v1.ProtocolTCP, ipFamilies, v1.ServiceExternalTrafficPolicyTypeCluster)
			l4 := mustSetupILBTestHandler(t, svc, nodeNames)

			customBadSubnetName := "bad-subnet"
			key := meta.RegionalKey(customBadSubnetName, l4.cloud.Region())
			subnetToCreate := &compute.Subnetwork{
				Ipv6AccessType: tc.subnetIpv6AccessType,
				StackType:      tc.subnetStackType,
			}
			err := l4.cloud.Compute().(*cloud.MockGCE).Subnetworks().Insert(context.TODO(), key, subnetToCreate)
			if err != nil {
				t.Fatalf("failed to create subnet %v, error: %v", subnetToCreate, err)
			}

			svc.Annotations[annotations.CustomSubnetAnnotationKey] = customBadSubnetName

			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error == nil {
				t.Fatalf("Expected error ensuring internal dualstack loadbalancer in bad subnet, got: %v", result.Error)
			}
			if !IsUserError(result.Error) {
				t.Errorf("Expected to get user error if external IPv6 subnet specified for internal IPv6 service, got %v", result.Error)
			}
			if !noInternalIPv6InSubnetError.MatchString(result.Error.Error()) {
				t.Errorf("Expected error to match %v regexp, got %v", noInternalIPv6InSubnetError.String(), result.Error)
			}
		})
	}
}

func TestInternalLBBadCustomSubnet(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	testCases := []struct {
		desc               string
		subnetName         string
		existingSubnetwork bool
	}{
		{
			desc:               "Specifying existing subnetwork should work as intended",
			subnetName:         "valid",
			existingSubnetwork: true,
		},
		{
			desc:               "Specifying non-existing subnetwork should return error marked as user one",
			subnetName:         "invalid",
			existingSubnetwork: false,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := test.NewL4ILBService(true, 8080)
			svc.Annotations[annotations.CustomSubnetAnnotationKey] = tc.subnetName
			l4 := mustSetupILBTestHandler(t, svc, nodeNames)

			if tc.existingSubnetwork {
				key := meta.RegionalKey(tc.subnetName, l4.cloud.Region())
				subnetToCreate := &ga.Subnetwork{}
				err := l4.cloud.Compute().(*cloud.MockGCE).Subnetworks().Insert(context.TODO(), key, subnetToCreate)
				if err != nil {
					t.Fatalf("failed to create subnet %v, error: %v", subnetToCreate, err)
				}
			}

			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if tc.existingSubnetwork {
				if result.Error != nil {
					t.Errorf("Unexpected error when existing subnet specified: %v", result.Error)
				}
			} else {
				if result.Error == nil {
					t.Fatalf("Expected error ensuring internal loadbalancer with non-existing subnet, got: %v", result.Error)
				}
				if !IsUserError(result.Error) {
					t.Errorf("Expected to get user error if non-existing subnet specified for internal loadbalancer, got %v", result.Error)
				}
				expectedError := fmt.Sprintf("Subnetwork \"%s\" can't be found for project %s", tc.subnetName, l4.cloud.ProjectID())
				if result.Error.Error() != expectedError {
					t.Errorf("Wrong error: \"%s\" expected, got \"%s\"", expectedError, result.Error.Error())
				}
			}
		})
	}
}

func TestEnsureInternalFirewallPortRanges(t *testing.T) {
	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	fwName := l4.namer.L4Backend(l4.Service.Namespace, l4.Service.Name)
	tc := struct {
		Input  []int
		Result []string
	}{
		Input: []int{15, 37, 900, 2002, 2003, 2003, 2004, 2004}, Result: []string{"15", "37", "900", "2002-2004"},
	}
	c := fakeGCE.Compute().(*cloud.MockGCE)
	c.MockFirewalls.InsertHook = nil
	c.MockFirewalls.PatchHook = nil

	nodeNames := []string{"test-node-1"}
	_, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName)
	if err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	c.MockFirewalls.InsertHook = nil
	c.MockFirewalls.PatchHook = nil

	fwrParams := firewalls.FirewallParams{
		Name:              fwName,
		SourceRanges:      []string{"10.0.0.0/20"},
		DestinationRanges: []string{"20.0.0.0/20"},
		Allowed: []*compute.FirewallAllowed{
			{
				IPProtocol: string(v1.ProtocolTCP),
				Ports:      utils.GetPortRanges(tc.Input),
			},
		},
		NodeNames: nodeNames,
		IP:        "1.2.3.4",
	}
	_, err = firewalls.EnsureL4FirewallRule(l4.cloud, utils.ServiceKeyFunc(svc.Namespace, svc.Name), &fwrParams /*sharedRule = */, false, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error %v when ensuring firewall rule %s for svc %+v", err, fwName, svc)
	}
	existingFirewall, err := l4.cloud.GetFirewall(fwName)
	if err != nil || existingFirewall == nil || len(existingFirewall.Allowed) == 0 {
		t.Errorf("Unexpected error %v when looking up firewall %s, Got firewall %+v", err, fwName, existingFirewall)
	}
	existingPorts := existingFirewall.Allowed[0].Ports
	if !reflect.DeepEqual(existingPorts, tc.Result) {
		t.Errorf("Expected firewall rule with ports %v,got %v", tc.Result, existingPorts)
	}
}

func TestEnsureInternalLoadBalancerModifyProtocol(t *testing.T) {
	t.Parallel()

	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	c := fakeGCE.Compute().(*cloud.MockGCE)
	nodeNames := []string{"test-node-1"}
	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	_, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName)
	if err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	// This function simulates the error where backend service protocol cannot be changed
	// before deleting the forwarding rule.
	c.MockRegionBackendServices.UpdateHook = func(ctx context.Context, key *meta.Key, be *compute.BackendService, m *cloud.MockRegionBackendServices, options ...cloud.Option) error {
		// Check FRnames with both protocols to make sure there is no leak or incorrect update.
		frNames := []string{l4.getFRNameWithProtocol("TCP"), l4.getFRNameWithProtocol("UDP")}
		for _, name := range frNames {
			key, err := composite.CreateKey(l4.cloud, name, meta.Regional)
			if err != nil {
				return fmt.Errorf("unexpected error when creating key - %v", err)
			}
			fr, err := c.MockForwardingRules.Get(ctx, key)
			if utils.IgnoreHTTPNotFound(err) != nil {
				return err
			}
			if fr != nil && fr.IPProtocol != be.Protocol {
				return fmt.Errorf("protocol mismatch between Forwarding Rule value %q and Backend service value %q", fr.IPProtocol, be.Protocol)
			}

		}
		return mock.UpdateRegionBackendServiceHook(ctx, key, be, m)
	}
	// Before deleting forwarding rule, check, that the address was reserved
	c.MockForwardingRules.DeleteHook = func(ctx context.Context, key *meta.Key, m *cloud.MockForwardingRules, options ...cloud.Option) (bool, error) {
		fr, err := c.MockForwardingRules.Get(ctx, key)
		// if forwarding rule not exists, don't need to check if address reserved
		if utils.IsNotFoundError(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}

		addr, err := l4.cloud.GetRegionAddressByIP(fr.Region, fr.IPAddress)
		if utils.IgnoreHTTPNotFound(err) != nil {
			return true, err
		}
		if addr == nil || utils.IsNotFoundError(err) {
			t.Errorf("Address not reserved before deleting forwarding rule +%v", fr)
		}

		return false, nil
	}

	frName := l4.getFRNameWithProtocol("TCP")
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)
	key, err := composite.CreateKey(l4.cloud, frName, meta.Regional)
	if err != nil {
		t.Errorf("Unexpected error when creating key - %v", err)
	}
	fwdRule, err := composite.GetForwardingRule(l4.cloud, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error when looking up forwarding rule - %v", err)
	}
	if fwdRule.IPProtocol != "TCP" {
		t.Errorf("Unexpected protocol value %s, expected TCP", fwdRule.IPProtocol)
	}
	// change the protocol to UDP
	svc.Spec.Ports[0].Protocol = v1.ProtocolUDP
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)
	// Make sure the old forwarding rule is deleted
	fwdRule, err = composite.GetForwardingRule(l4.cloud, key, meta.VersionGA, klog.TODO())
	if !utils.IsNotFoundError(err) {
		t.Errorf("Failed to delete ForwardingRule %s", frName)
	}
	frName = l4.getFRNameWithProtocol("UDP")
	if key, err = composite.CreateKey(l4.cloud, frName, meta.Regional); err != nil {
		t.Errorf("Unexpected error when creating key - %v", err)
	}
	if fwdRule, err = composite.GetForwardingRule(l4.cloud, key, meta.VersionGA, klog.TODO()); err != nil {
		t.Errorf("Unexpected error when looking up forwarding rule - %v", err)
	}
	if fwdRule.IPProtocol != "UDP" {
		t.Errorf("Unexpected protocol value %s, expected UDP", fwdRule.IPProtocol)
	}

	// on final deletion of Load Balancer we don't need to check if address was reserved (which was happening in the hook)
	c.MockForwardingRules.DeleteHook = nil
	// Delete the service
	result = l4.EnsureInternalLoadBalancerDeleted(svc)
	if err != nil {
		t.Errorf("Unexpected error %v", err)
	}
	assertILBResourcesDeleted(t, l4)
}

func TestDualStackInternalLoadBalancerModifyProtocol(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	testCases := []struct {
		desc       string
		ipFamilies []v1.IPFamily
	}{
		{
			desc:       "Test ipv4 ipv6 service protocol change",
			ipFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
		},
		{
			desc:       "Test ipv4 ipv6 local service protocol change",
			ipFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
		},
		{
			desc:       "Test ipv6 ipv4 service protocol change",
			ipFamilies: []v1.IPFamily{v1.IPv6Protocol, v1.IPv4Protocol},
		},
		{
			desc:       "Test ipv4 service protocol change",
			ipFamilies: []v1.IPFamily{v1.IPv4Protocol},
		},
		{
			desc:       "Test ipv6 service protocol change",
			ipFamilies: []v1.IPFamily{v1.IPv6Protocol},
		},
	}
	for _, tc := range testCases {
		tc := tc

		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := test.NewL4ILBDualStackService(8080, v1.ProtocolTCP, tc.ipFamilies, v1.ServiceExternalTrafficPolicyTypeCluster)
			l4 := mustSetupILBTestHandler(t, svc, nodeNames)
			vals := gce.DefaultTestClusterValues()

			// This function simulates the error where backend service protocol cannot be changed
			// before deleting the forwarding rule.
			c := l4.cloud.Compute().(*cloud.MockGCE)
			c.MockRegionBackendServices.UpdateHook = func(ctx context.Context, key *meta.Key, bs *compute.BackendService, m *cloud.MockRegionBackendServices, options ...cloud.Option) error {
				// Check FR names with both protocols to make sure there is no leak or incorrect update.
				frNames := []string{l4.getFRNameWithProtocol("TCP"), l4.getFRNameWithProtocol("UDP"), l4.getIPv6FRNameWithProtocol("TCP"), l4.getIPv6FRNameWithProtocol("UDP")}
				for _, name := range frNames {
					key, err := composite.CreateKey(l4.cloud, name, meta.Regional)
					if err != nil {
						return fmt.Errorf("unexpected error when creating key - %v", err)
					}
					fr, err := c.MockForwardingRules.Get(ctx, key)
					if utils.IgnoreHTTPNotFound(err) != nil {
						return err
					}
					if fr != nil && fr.IPProtocol != bs.Protocol {
						return fmt.Errorf("protocol mismatch between Forwarding Rule value %q and Backend service value %q", fr.IPProtocol, bs.Protocol)
					}

				}
				return mock.UpdateRegionBackendServiceHook(ctx, key, bs, m)
			}
			// Before deleting forwarding rule, check, that the address was reserved
			c.MockForwardingRules.DeleteHook = func(ctx context.Context, key *meta.Key, m *cloud.MockForwardingRules, options ...cloud.Option) (bool, error) {
				fr, err := c.MockForwardingRules.Get(ctx, key)
				// if forwarding rule not exists, don't need to check if address reserved
				if utils.IsNotFoundError(err) {
					return false, nil
				}
				if err != nil {
					return false, err
				}

				ipv6Address := net.ParseIP(fr.IPAddress).String()
				addr, err := l4.cloud.GetRegionAddressByIP(fr.Region, ipv6Address)
				if utils.IgnoreHTTPNotFound(err) != nil {
					return true, err
				}
				if addr == nil || utils.IsNotFoundError(err) {
					t.Errorf("Address not reserved before deleting forwarding rule +%v", fr)
				}

				return false, nil
			}

			if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
				t.Errorf("Unexpected error when adding nodes %v", err)
			}

			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			l4.Service.Annotations = result.Annotations
			assertDualStackILBResources(t, l4, nodeNames)

			// Change Protocol and trigger sync
			svc.Spec.Ports[0].Protocol = v1.ProtocolUDP
			result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			l4.Service.Annotations = result.Annotations
			assertDualStackILBResources(t, l4, nodeNames)

			c.MockForwardingRules.DeleteHook = nil
			l4.EnsureInternalLoadBalancerDeleted(l4.Service)
			assertDualStackILBResourcesDeleted(t, l4)
		})
	}
}

func TestDualStackInternalLoadBalancerModifyPorts(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	testCases := []struct {
		desc       string
		ipFamilies []v1.IPFamily
	}{
		{
			desc:       "Test ipv4 ipv6 service port change",
			ipFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
		},
		{
			desc:       "Test ipv4 ipv6 local service port change",
			ipFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
		},
		{
			desc:       "Test ipv6 ipv4 service port change",
			ipFamilies: []v1.IPFamily{v1.IPv6Protocol, v1.IPv4Protocol},
		},
		{
			desc:       "Test ipv4 service port change",
			ipFamilies: []v1.IPFamily{v1.IPv4Protocol},
		},
		{
			desc:       "Test ipv6 service port change",
			ipFamilies: []v1.IPFamily{v1.IPv6Protocol},
		},
	}
	for _, tc := range testCases {
		tc := tc

		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := test.NewL4ILBDualStackService(8080, v1.ProtocolTCP, tc.ipFamilies, v1.ServiceExternalTrafficPolicyTypeCluster)
			l4 := mustSetupILBTestHandler(t, svc, nodeNames)

			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			l4.Service.Annotations = result.Annotations
			assertDualStackILBResources(t, l4, nodeNames)

			// Change Protocol and trigger sync
			svc.Spec.Ports[0].Port = 80
			result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			l4.Service.Annotations = result.Annotations
			assertDualStackILBResources(t, l4, nodeNames)

			l4.EnsureInternalLoadBalancerDeleted(l4.Service)
			assertDualStackILBResourcesDeleted(t, l4)
		})
	}
}

func TestEnsureInternalLoadBalancerAllPorts(t *testing.T) {
	t.Parallel()

	vals := gce.DefaultTestClusterValues()
	fakeGCE := getFakeGCECloud(vals)

	nodeNames := []string{"test-node-1"}
	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Errorf("Unexpected error when adding nodes %v", err)
	}
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)
	frName := l4.getFRNameWithProtocol("TCP")
	key, err := composite.CreateKey(l4.cloud, frName, meta.Regional)
	if err != nil {
		t.Errorf("Unexpected error when creating key - %v", err)
	}
	fwdRule, err := composite.GetForwardingRule(l4.cloud, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error when looking up forwarding rule - %v", err)
	}
	if fwdRule.Ports[0] != "8080" {
		t.Errorf("Unexpected port value %v, expected '8080'", fwdRule.Ports)
	}
	// Add more than 5 ports to service spec
	svc.Spec.Ports = []v1.ServicePort{
		{Name: "testport", Port: int32(8080), Protocol: "TCP"},
		{Name: "testport", Port: int32(8090), Protocol: "TCP"},
		{Name: "testport", Port: int32(8100), Protocol: "TCP"},
		{Name: "testport", Port: int32(8200), Protocol: "TCP"},
		{Name: "testport", Port: int32(8300), Protocol: "TCP"},
		{Name: "testport", Port: int32(8400), Protocol: "TCP"},
	}
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)
	fwdRule, err = composite.GetForwardingRule(l4.cloud, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error when looking up forwarding rule - %v", err)
	}
	if !fwdRule.AllPorts {
		t.Errorf("Expected AllPorts field to be set in forwarding rule - %+v", fwdRule)
	}
	if len(fwdRule.Ports) != 0 {
		t.Errorf("Unexpected port value %v, expected empty list", fwdRule.Ports)
	}
	// Modify the service to use less than 5 ports
	svc.Spec.Ports = []v1.ServicePort{
		{Name: "testport", Port: int32(8090), Protocol: "TCP"},
		{Name: "testport", Port: int32(8100), Protocol: "TCP"},
		{Name: "testport", Port: int32(8300), Protocol: "TCP"},
		{Name: "testport", Port: int32(8400), Protocol: "TCP"},
	}
	expectPorts := []string{"8090", "8100", "8300", "8400"}
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	if len(result.Status.Ingress) == 0 {
		t.Errorf("Got empty loadBalancer status using handler %v", l4)
	}
	assertILBResources(t, l4, nodeNames, result.Annotations)
	fwdRule, err = composite.GetForwardingRule(l4.cloud, key, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error when looking up forwarding rule - %v", err)
	}
	if !utils.EqualStringSets(fwdRule.Ports, expectPorts) {
		t.Errorf("Unexpected port value %v, expected %v", fwdRule.Ports, expectPorts)
	}
	if fwdRule.AllPorts {
		t.Errorf("Expected AllPorts field to be unset in forwarding rule - %+v", fwdRule)
	}
	// Delete the service
	result = l4.EnsureInternalLoadBalancerDeleted(svc)
	if result.Error != nil {
		t.Errorf("Unexpected error %v", result.Error)
	}
	assertILBResourcesDeleted(t, l4)
}

func TestIPv6OnlyEnsureInternalLoadBalancerAllPorts(t *testing.T) {
	t.Parallel()

	nodeNames := []string{"test-node-1"}
	svc := test.NewL4ILBDualStackService(8080, v1.ProtocolTCP, []v1.IPFamily{v1.IPv6Protocol}, v1.ServiceExternalTrafficPolicyTypeCluster)
	l4 := mustSetupILBTestHandler(t, svc, nodeNames)

	// Initial creation with port 8080
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	l4.Service.Annotations = result.Annotations
	assertDualStackILBResources(t, l4, nodeNames)

	// Verify initial port on IPv6 FR
	frName := l4.getIPv6FRNameWithProtocol("TCP")
	frKey, err := composite.CreateKey(l4.cloud, frName, meta.Regional)
	if err != nil {
		t.Errorf("Unexpected error when creating key - %v", err)
	}
	fwdRule, err := composite.GetForwardingRule(l4.cloud, frKey, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error when looking up forwarding rule - %v", err)
	}
	if fwdRule.Ports[0] != "8080" {
		t.Errorf("Unexpected port value %v, expected '8080'", fwdRule.Ports)
	}

	// Add more than 5 ports to service spec
	svc.Spec.Ports = []v1.ServicePort{
		{Name: "testport", Port: int32(8080), Protocol: "TCP"},
		{Name: "testport", Port: int32(8090), Protocol: "TCP"},
		{Name: "testport", Port: int32(8100), Protocol: "TCP"},
		{Name: "testport", Port: int32(8200), Protocol: "TCP"},
		{Name: "testport", Port: int32(8300), Protocol: "TCP"},
		{Name: "testport", Port: int32(8400), Protocol: "TCP"},
	}
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	l4.Service.Annotations = result.Annotations
	assertDualStackILBResources(t, l4, nodeNames)

	fwdRule, err = composite.GetForwardingRule(l4.cloud, frKey, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error when looking up forwarding rule - %v", err)
	}
	if !fwdRule.AllPorts {
		t.Errorf("Expected AllPorts field to be set in forwarding rule - %+v", fwdRule)
	}
	if len(fwdRule.Ports) != 0 {
		t.Errorf("Unexpected port value %v, expected empty list", fwdRule.Ports)
	}

	// Modify the service to use less than 5 ports
	svc.Spec.Ports = []v1.ServicePort{
		{Name: "testport", Port: int32(8090), Protocol: "TCP"},
		{Name: "testport", Port: int32(8100), Protocol: "TCP"},
		{Name: "testport", Port: int32(8300), Protocol: "TCP"},
		{Name: "testport", Port: int32(8400), Protocol: "TCP"},
	}
	expectPorts := []string{"8090", "8100", "8300", "8400"}
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if result.Error != nil {
		t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
	}
	l4.Service.Annotations = result.Annotations
	assertDualStackILBResources(t, l4, nodeNames)

	fwdRule, err = composite.GetForwardingRule(l4.cloud, frKey, meta.VersionGA, klog.TODO())
	if err != nil {
		t.Errorf("Unexpected error when looking up forwarding rule - %v", err)
	}
	if !utils.EqualStringSets(fwdRule.Ports, expectPorts) {
		t.Errorf("Unexpected port value %v, expected %v", fwdRule.Ports, expectPorts)
	}
	if fwdRule.AllPorts {
		t.Errorf("Expected AllPorts field to be unset in forwarding rule - %+v", fwdRule)
	}
	// Delete the service
	result = l4.EnsureInternalLoadBalancerDeleted(svc)
	if result.Error != nil {
		t.Errorf("Unexpected error %v", result.Error)
	}
	assertDualStackILBResourcesDeleted(t, l4)
}

func TestEnsureInternalDualStackLoadBalancer(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	testCases := []struct {
		desc          string
		ipFamilies    []v1.IPFamily
		trafficPolicy v1.ServiceExternalTrafficPolicyType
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

			svc := test.NewL4ILBDualStackService(8080, v1.ProtocolTCP, tc.ipFamilies, tc.trafficPolicy)
			l4 := mustSetupILBTestHandler(t, svc, nodeNames)

			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			if len(result.Status.Ingress) == 0 {
				t.Errorf("Got empty loadBalancer status using handler %v", l4)
			}
			l4.Service.Annotations = result.Annotations
			assertDualStackILBResources(t, l4, nodeNames)

			l4.EnsureInternalLoadBalancerDeleted(l4.Service)
			assertDualStackILBResourcesDeleted(t, l4)
		})
	}
}

func TestEnsureIPv4Firewall4Nodes(t *testing.T) {
	t.Parallel()
	fakeGCE := getFakeGCECloud(gce.DefaultTestClusterValues())
	nodeNames := []string{"test-node-1"}
	// create a test VM so that target tags can be found
	createVMInstanceWithTag(t, fakeGCE, "test-node-1", "test-node-1")

	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	networkURL := "testNet"
	networkInfo := &network.NetworkInfo{NetworkURL: networkURL, SubnetworkURL: "testSubnet"}
	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(networkInfo),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.network = *networkInfo
	syncResult := &L4ILBSyncResult{
		Annotations: make(map[string]string),
	}

	l4.ensureIPv4NodesFirewall(nodeNames, "10.0.0.7", syncResult)
	if syncResult.Error != nil {
		t.Fatalf("ensureIPv4NodesFirewall() error %+v", syncResult)
	}

	firewallName := l4.namer.L4Firewall(l4.Service.Namespace, l4.Service.Name)
	firewall, err := fakeGCE.GetFirewall(firewallName)
	if err != nil {
		t.Fatalf("GetFirewall error %v", err)
	}
	if firewall.Name != firewallName {
		t.Errorf("Firewall.Name invalid, want=%s, got=%s", firewallName, firewall.Name)
	}
	if firewall.Network != networkURL {
		t.Errorf("Firewall.Network invalid, want=%s, got=%s", networkURL, firewall.Network)
	}
	if len(firewall.Allowed) != 1 {
		t.Errorf("Firewall.Allowed len unexpected, want=1, got=%d", len(firewall.Allowed))
	}
	expectedAllowed := &compute.FirewallAllowed{
		Ports:      []string{"8080"},
		IPProtocol: "TCP",
	}
	allowed := firewall.Allowed[0]
	if diff := cmp.Diff(expectedAllowed, allowed); diff != "" {
		t.Errorf("Firewall.Allowed invalid,  (-want +got):\n%s", diff)
	}
}

func TestEnsureIPv6Firewall4Nodes(t *testing.T) {
	t.Parallel()

	fakeGCE := getFakeGCECloud(gce.DefaultTestClusterValues())
	// create a test VM so that target tags can be found
	createVMInstanceWithTag(t, fakeGCE, "test-node-1", "test-node-1")
	nodeNames := []string{"test-node-1"}

	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	networkURL := "testNet"
	networkInfo := &network.NetworkInfo{NetworkURL: networkURL, SubnetworkURL: "testSubnet"}
	l4ilbParams := &L4ILBParams{
		Service:         svc,
		Cloud:           fakeGCE,
		Namer:           namer,
		Recorder:        record.NewFakeRecorder(100),
		NetworkResolver: network.NewFakeResolver(networkInfo),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.network = *networkInfo
	syncResult := &L4ILBSyncResult{
		Annotations: make(map[string]string),
	}

	l4.ensureIPv6NodesFirewall("2001:db8::ff00:42:8329", nodeNames, syncResult)
	if syncResult.Error != nil {
		t.Fatalf("ensureIPv6NodesFirewall() error %+v", syncResult)
	}
	firewallName := l4.namer.L4IPv6Firewall(l4.Service.Namespace, l4.Service.Name)
	firewall, err := fakeGCE.GetFirewall(firewallName)
	if err != nil {
		t.Fatalf("GetFirewall error %v", err)
	}
	if firewall.Name != firewallName {
		t.Errorf("Firewall.Name invalid, want=%s, got=%s", firewallName, firewall.Name)
	}
	if firewall.Network != networkURL {
		t.Errorf("Firewall.Network invalid, want=%s, got=%s", networkURL, firewall.Network)
	}
	if len(firewall.Allowed) != 1 {
		t.Errorf("Firewall.Allowed len unexpected, want=1, got=%d", len(firewall.Allowed))
	}
	expectedAllowed := &compute.FirewallAllowed{
		Ports:      []string{"8080"},
		IPProtocol: "TCP",
	}
	allowed := firewall.Allowed[0]
	if diff := cmp.Diff(expectedAllowed, allowed); diff != "" {
		t.Errorf("Firewall.Allowed invalid,  (-want +got):\n%s", diff)
	}
}

// This is exhaustive test that checks for all possible transitions of
// - ServiceExternalTrafficPolicy
// - Protocol
// - IPFamilies
// for dual-stack service. In total 400 combinations
func TestDualStackILBTransitions(t *testing.T) {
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
								desc:                 dualStackILBTransitionTestDesc(initialIPFamily, finalIPFamily, initialTrafficPolicy, finalTrafficPolicy, initialProtocol, finalProtocol),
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
			svc := test.NewL4ILBDualStackService(8080, tc.initialProtocol, tc.initialIPFamily, tc.initialTrafficPolicy)

			l4 := mustSetupILBTestHandler(t, svc, nodeNames)

			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			svc.Annotations = result.Annotations
			assertDualStackILBResources(t, l4, nodeNames)

			finalSvc := test.NewL4ILBDualStackService(8080, tc.finalProtocol, tc.finalIPFamily, tc.finalTrafficPolicy)
			finalSvc.Annotations = svc.Annotations
			l4.Service = finalSvc

			result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
			finalSvc.Annotations = result.Annotations
			assertDualStackILBResources(t, l4, nodeNames)

			l4.EnsureInternalLoadBalancerDeleted(l4.Service)
			assertDualStackILBResourcesDeleted(t, l4)
		})
	}
}

func dualStackILBTransitionTestDesc(initialIPFamily []v1.IPFamily, finalIPFamily []v1.IPFamily, initialTrafficPolicy v1.ServiceExternalTrafficPolicyType, finalTrafficPolicy v1.ServiceExternalTrafficPolicyType, initialProtocol v1.Protocol, finalProtocol v1.Protocol) string {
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

func TestDualStackILBSyncIgnoresNoAnnotationIPv6Resources(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}
	svc := test.NewL4ILBService(false, 8080)

	l4 := mustSetupILBTestHandler(t, svc, nodeNames)

	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	svc.Annotations = result.Annotations
	assertDualStackILBResources(t, l4, nodeNames)

	// Delete resources annotation
	annotationsToDelete := []string{annotations.TCPForwardingRuleIPv6Key, annotations.FirewallRuleIPv6Key, annotations.FirewallRuleForHealthcheckIPv6Key}
	for _, annotationToDelete := range annotationsToDelete {
		delete(svc.Annotations, annotationToDelete)
	}
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv4Protocol}

	// Run new sync. Controller should not delete resources, if they don't exist in annotation
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	svc.Annotations = result.Annotations

	ipv6FWName := l4.namer.L4IPv6Firewall(l4.Service.Namespace, l4.Service.Name)
	err := verifyFirewallNotExists(l4.cloud, ipv6FWName)
	if err == nil {
		t.Errorf("firewall rule %s was deleted, expected not", ipv6FWName)
	}

	// Verify IPv6 Forwarding Rule was not deleted
	ipv6FRName := l4.getIPv6FRName()
	err = verifyForwardingRuleNotExists(l4.cloud, ipv6FRName)
	if err == nil {
		t.Errorf("forwarding rule %s was deleted, expected not", ipv6FRName)
	}

	l4.EnsureInternalLoadBalancerDeleted(l4.Service)
	// After complete deletion, IPv6 and IPv4 resources should be cleaned up, even if the were leaked
	assertDualStackILBResourcesDeleted(t, l4)
}

func TestDualStackILBSyncIgnoresNoAnnotationIPv4Resources(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}
	svc := test.NewL4ILBService(false, 8080)

	l4 := mustSetupILBTestHandler(t, svc, nodeNames)

	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol, v1.IPv4Protocol}
	result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	svc.Annotations = result.Annotations
	assertDualStackILBResources(t, l4, nodeNames)

	// Delete resources annotation
	annotationsToDelete := []string{annotations.TCPForwardingRuleKey, annotations.FirewallRuleKey, annotations.FirewallRuleForHealthcheckKey}
	for _, annotationToDelete := range annotationsToDelete {
		delete(svc.Annotations, annotationToDelete)
	}
	svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol}

	// Run new sync. Controller should not delete resources, if they don't exist in annotation
	result = l4.EnsureInternalLoadBalancer(nodeNames, svc)
	svc.Annotations = result.Annotations

	// Verify IPv6 Firewall was not deleted
	backendServiceName := l4.namer.L4Backend(l4.Service.Namespace, l4.Service.Name)
	err := verifyFirewallNotExists(l4.cloud, backendServiceName)
	if err == nil {
		t.Errorf("firewall rule %s was deleted, expected not", backendServiceName)
	}

	// Verify IPv6 Forwarding Rule was not deleted
	ipv4FRName := l4.GetFRName()
	err = verifyForwardingRuleNotExists(l4.cloud, ipv4FRName)
	if err == nil {
		t.Errorf("forwarding rule %s was deleted, expected not", ipv4FRName)
	}

	l4.EnsureInternalLoadBalancerDeleted(l4.Service)
	// After complete deletion, IPv6 and IPv4 resources should be cleaned up, even if the were leaked
	assertDualStackILBResourcesDeleted(t, l4)
}

func TestDualStackILBStaticIPAnnotation(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	ipv4Address := &compute.Address{
		Name:        "ipv4-address",
		Address:     "111.111.111.111",
		AddressType: "INTERNAL",
	}
	ipv6Address := &compute.Address{
		Name:         "ipv6-address",
		Address:      "2::2",
		IpVersion:    "IPV6",
		AddressType:  "INTERNAL",
		PrefixLength: 96,
	}

	testCases := []struct {
		desc                          string
		staticAnnotationVal           string
		addressesToReserve            []*compute.Address
		expectedStaticLoadBalancerIPs []string
	}{
		{
			desc:                          "2 Reserved addresses",
			staticAnnotationVal:           "ipv4-address,ipv6-address",
			addressesToReserve:            []*compute.Address{ipv4Address, ipv6Address},
			expectedStaticLoadBalancerIPs: []string{"111.111.111.111", "2::2"},
		},
		{
			desc:                          "Addresses in annotation, but not reserved",
			staticAnnotationVal:           "ipv4-address,ipv6-address",
			addressesToReserve:            []*compute.Address{},
			expectedStaticLoadBalancerIPs: []string{},
		},
		{
			desc:                          "1 Reserved address, 1 random",
			staticAnnotationVal:           "ipv6-address",
			addressesToReserve:            []*compute.Address{ipv6Address},
			expectedStaticLoadBalancerIPs: []string{"2::2"},
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			svc := test.NewL4ILBService(false, 8080)
			l4 := mustSetupILBTestHandler(t, svc, nodeNames)

			for _, addr := range tc.addressesToReserve {
				err := l4.cloud.ReserveRegionAddress(addr, l4.cloud.Region())
				if err != nil {
					t.Fatal(err)
				}
			}
			svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = tc.staticAnnotationVal

			svc.Spec.IPFamilies = []v1.IPFamily{v1.IPv6Protocol, v1.IPv4Protocol}
			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			svc.Annotations = result.Annotations
			assertDualStackILBResources(t, l4, nodeNames)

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
			result = l4.EnsureInternalLoadBalancerDeleted(svc)
			if result.Error != nil {
				t.Errorf("Unexpected error deleting loadbalancer - err %v", result.Error)
			}
			assertDualStackILBResourcesDeleted(t, l4)

			// Verify user reserved addresses were not deleted
			for _, addr := range tc.addressesToReserve {
				cloudAddr, err := l4.cloud.GetRegionAddress(addr.Name, l4.cloud.Region())
				if err != nil || cloudAddr == nil {
					t.Errorf("Reserved address should exist after service deletion. Got addr: %v, err: %v", cloudAddr, err)
				}
			}
		})
	}
}

func TestIPv6OnlyILBStaticIPAnnotation(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	ipv6Address := &ga.Address{
		Name:             "ipv6-address",
		Address:          "2::2",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "INTERNAL",
		Ipv6EndpointType: "NETLB",
	}
	ipv6Address1 := &ga.Address{
		Name:             "ipv6-address1",
		Address:          "2::3",
		IpVersion:        "IPV6",
		PrefixLength:     96,
		AddressType:      "INTERNAL",
		Ipv6EndpointType: "NETLB",
	}

	testCases := []struct {
		desc                         string
		staticAnnotationVal          string
		addressesToReserve           []*compute.Address
		expectedStaticLoadBalancerIP string
	}{
		{
			desc:                         "Valid static IPv6 address",
			staticAnnotationVal:          "ipv6-address",
			addressesToReserve:           []*compute.Address{ipv6Address},
			expectedStaticLoadBalancerIP: "2::2",
		},
		{
			desc:                         "Annotation with two reserved IPv6 addresses",
			staticAnnotationVal:          "ipv6-address1,ipv6-address",
			addressesToReserve:           []*compute.Address{ipv6Address, ipv6Address1},
			expectedStaticLoadBalancerIP: "2::3",
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			svc := test.NewL4ILBDualStackService(8080, v1.ProtocolTCP, []v1.IPFamily{v1.IPv6Protocol}, v1.ServiceExternalTrafficPolicyTypeCluster)
			l4 := mustSetupILBTestHandler(t, svc, nodeNames)

			for _, addr := range tc.addressesToReserve {
				err := l4.cloud.ReserveRegionAddress(addr, l4.cloud.Region())
				if err != nil {
					t.Fatal(err)
				}
			}
			svc.Annotations[annotations.StaticL4AddressesAnnotationKey] = tc.staticAnnotationVal

			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Errorf("Failed to ensure loadBalancer, err %v", result.Error)
			}
			svc.Annotations = result.Annotations
			assertDualStackILBResources(t, l4, nodeNames)

			var gotIPs []string
			for _, ip := range result.Status.Ingress {
				gotIPs = append(gotIPs, ip.IP)
			}
			if len(gotIPs) != 1 {
				t.Errorf("Expected to get 1 address for SingleStack Service, got %v", gotIPs)
			} else if gotIPs[0] != tc.expectedStaticLoadBalancerIP {
				t.Errorf("Expected LoadBalancer IP to be %s, got %s", tc.expectedStaticLoadBalancerIP, gotIPs[0])
			}

			// Delete the loadbalancer
			result = l4.EnsureInternalLoadBalancerDeleted(svc)
			if result.Error != nil {
				t.Errorf("Unexpected error deleting loadbalancer - err %v", result.Error)
			}
			assertDualStackILBResourcesDeleted(t, l4)

			// Verify user reserved addresses were not deleted
			for _, addr := range tc.addressesToReserve {
				cloudAddr, err := l4.cloud.GetRegionAddress(addr.Name, l4.cloud.Region())
				if err != nil || cloudAddr == nil {
					t.Errorf("Reserved address should exist after service deletion. Got addr: %v, err: %v", cloudAddr, err)
				}
			}
		})
	}
}

func TestWeightedILB(t *testing.T) {
	t.Parallel()

	tests := []struct {
		desc                     string
		addAnnotationForWeighted bool
		weightedFlagEnabled      bool
		externalTrafficPolicy    v1.ServiceExternalTrafficPolicy
		wantLocalityLBPolicy     backends.LocalityLBPolicyType
	}{
		{
			desc:                     "Flag DISABLED, Service with weighted annotation, externalTrafficPolicy local",
			addAnnotationForWeighted: true,
			weightedFlagEnabled:      false,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeLocal,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyDefault,
		},
		{
			desc:                     "Flag DISABLED, Service with weighted annotation, externalTrafficPolicy cluster",
			addAnnotationForWeighted: true,
			weightedFlagEnabled:      false,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeCluster,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyDefault,
		},
		{
			desc:                     "Flag DISABLED, Service without weighted annotation, externalTrafficPolicy local",
			addAnnotationForWeighted: false,
			weightedFlagEnabled:      false,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeLocal,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyDefault,
		},
		{
			desc:                     "Flag DISABLED, Service without weighted annotation, externalTrafficPolicy cluster",
			addAnnotationForWeighted: false,
			weightedFlagEnabled:      false,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeCluster,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyDefault,
		},
		{
			desc:                     "Flag enabled, Service with weighted annotation, externalTrafficPolicy local",
			addAnnotationForWeighted: true,
			weightedFlagEnabled:      true,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeLocal,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyWeightedRendezvous,
		},
		{
			desc:                     "Flag enabled, Service with weighted annotation and externalTrafficPolicy CLUSTER",
			addAnnotationForWeighted: true,
			weightedFlagEnabled:      true,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeCluster,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyDefault,
		},
		{
			desc:                     "Flag enabled, NO weighted annotation, externalTrafficPolicy local",
			addAnnotationForWeighted: false,
			weightedFlagEnabled:      true,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeLocal,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyDefault,
		},
		{
			desc:                     "Flag enabled, NO weighted annotation, externalTrafficPolicy cluster",
			addAnnotationForWeighted: false,
			weightedFlagEnabled:      true,
			externalTrafficPolicy:    v1.ServiceExternalTrafficPolicyTypeCluster,
			wantLocalityLBPolicy:     backends.LocalityLBPolicyDefault,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := test.NewL4ILBService(false, 8080)
			svc.Spec.ExternalTrafficPolicy = tc.externalTrafficPolicy
			if tc.addAnnotationForWeighted {
				svc.Annotations[annotations.WeightedL4AnnotationKey] = annotations.WeightedL4AnnotationPodsPerNode
			}
			nodeNames := []string{"test-node-1"}
			vals := gce.DefaultTestClusterValues()
			fakeGCE := getFakeGCECloud(vals)

			namer := namer_util.NewL4Namer(kubeSystemUID, nil)

			networkInfo := network.DefaultNetwork(fakeGCE)

			l4ilbParams := &L4ILBParams{
				Service:          svc,
				Cloud:            fakeGCE,
				Namer:            namer,
				Recorder:         record.NewFakeRecorder(100),
				NetworkResolver:  network.NewFakeResolver(networkInfo),
				EnableWeightedLB: tc.weightedFlagEnabled,
			}
			l4 := NewL4Handler(l4ilbParams, klog.TODO())
			l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

			if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
				t.Errorf("Unexpected error when adding nodes %v", err)
			}

			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Fatalf("Failed to ensure internal loadBalancer, err %v", result.Error)
			}
			backendServiceName := l4.namer.L4Backend(l4.Service.Namespace, l4.Service.Name)
			key := meta.RegionalKey(backendServiceName, l4.cloud.Region())
			bs, err := composite.GetBackendService(l4.cloud, key, meta.VersionGA, klog.TODO())
			if err != nil {
				t.Fatalf("failed to read BackendService, %v", err)
			}

			if bs.LocalityLbPolicy != string(tc.wantLocalityLBPolicy) {
				t.Errorf("Unexpected BackendService LocalityLbPolicy value, got: %v, want: %v", bs.LocalityLbPolicy, tc.wantLocalityLBPolicy)
			}

			isWeightedLBPodsPerNode := l4.isWeightedLBPodsPerNode()
			if tc.weightedFlagEnabled && tc.addAnnotationForWeighted && tc.externalTrafficPolicy == v1.ServiceExternalTrafficPolicyTypeLocal && !isWeightedLBPodsPerNode {
				t.Errorf("Expected isWeightedLBPodsPerNode() to return true for Service with weighted load balancing enabled")
			}
		})
	}
}

func TestZonalAffinity(t *testing.T) {
	t.Parallel()

	zonalAffinityTrafficDistributionKeyDeprecated := "PreferClose"
	zonalAffinityTrafficDistributionKey := "PreferSameZone"

	tests := []struct {
		desc                            string
		addAnnotationForZonalAffinity   bool
		zonalAffinityFlagEnabled        bool
		trafficDistributionSpec         *string
		wantZonalAffinityEnabled        bool
		wantZonalAffinitySpilloverRatio float64
	}{
		{
			desc:                            "Flag enabled, Service with deprecated TrafficDistribution Spec",
			zonalAffinityFlagEnabled:        true,
			trafficDistributionSpec:         &zonalAffinityTrafficDistributionKeyDeprecated,
			wantZonalAffinityEnabled:        true,
			wantZonalAffinitySpilloverRatio: 0,
		},
		{
			desc:                            "Flag enabled, Service without TrafficDistribution Spec",
			zonalAffinityFlagEnabled:        true,
			trafficDistributionSpec:         nil,
			wantZonalAffinityEnabled:        false,
			wantZonalAffinitySpilloverRatio: 0,
		},
		{
			desc:                            "Flag DISABLED, Service with deprecated TrafficDistribution Spec",
			zonalAffinityFlagEnabled:        false,
			trafficDistributionSpec:         &zonalAffinityTrafficDistributionKeyDeprecated,
			wantZonalAffinityEnabled:        false,
			wantZonalAffinitySpilloverRatio: 0,
		},
		{
			desc:                            "Flag enabled, Service with TrafficDistribution Spec",
			zonalAffinityFlagEnabled:        true,
			trafficDistributionSpec:         &zonalAffinityTrafficDistributionKey,
			wantZonalAffinityEnabled:        true,
			wantZonalAffinitySpilloverRatio: 0,
		},
		{
			desc:                            "Flag DISABLED, Service with TrafficDistribution Spec",
			zonalAffinityFlagEnabled:        false,
			trafficDistributionSpec:         &zonalAffinityTrafficDistributionKey,
			wantZonalAffinityEnabled:        false,
			wantZonalAffinitySpilloverRatio: 0,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := test.NewL4ILBService(false, 8080)

			svc.Spec.TrafficDistribution = tc.trafficDistributionSpec

			nodeNames := []string{"test-node-1"}
			vals := gce.DefaultTestClusterValues()
			fakeGCE := getFakeGCECloud(vals)

			namer := namer_util.NewL4Namer(kubeSystemUID, nil)

			networkInfo := network.DefaultNetwork(fakeGCE)

			l4ilbParams := &L4ILBParams{
				Service:             svc,
				Cloud:               fakeGCE,
				Namer:               namer,
				Recorder:            record.NewFakeRecorder(100),
				NetworkResolver:     network.NewFakeResolver(networkInfo),
				EnableZonalAffinity: tc.zonalAffinityFlagEnabled,
			}
			l4 := NewL4Handler(l4ilbParams, klog.TODO())
			l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

			if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
				t.Errorf("Unexpected error when adding nodes %v", err)
			}

			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Fatalf("Failed to ensure internal loadBalancer, err %v", result.Error)
			}
			backendServiceName := l4.namer.L4Backend(l4.Service.Namespace, l4.Service.Name)
			key := meta.RegionalKey(backendServiceName, l4.cloud.Region())
			bs, err := composite.GetBackendService(l4.cloud, key, meta.VersionAlpha, klog.TODO())
			if err != nil {
				t.Fatalf("failed to read BackendService, %v", err)
			}

			if !tc.wantZonalAffinityEnabled && bs.NetworkPassThroughLbTrafficPolicy != nil && bs.NetworkPassThroughLbTrafficPolicy.ZonalAffinity != nil && bs.NetworkPassThroughLbTrafficPolicy.ZonalAffinity.Spillover != backends.ZonalAffinityDisabledSpillover {
				t.Fatalf("Unexpected BackendService ZonalAffinity, got value, wanted nil")
			}

			if tc.wantZonalAffinityEnabled {
				if bs.NetworkPassThroughLbTrafficPolicy == nil || bs.NetworkPassThroughLbTrafficPolicy.ZonalAffinity == nil {
					t.Fatalf("Unexpected BackendService ZonalAffinity, got nil")
				}

				if bs.NetworkPassThroughLbTrafficPolicy.ZonalAffinity.Spillover != backends.ZonalAffinityEnabledSpillover {
					t.Errorf("Unexpected BackendService ZonalAffinity Spillover: got %q, want %q", bs.NetworkPassThroughLbTrafficPolicy.ZonalAffinity.Spillover, backends.ZonalAffinityEnabledSpillover)
				}

				if bs.NetworkPassThroughLbTrafficPolicy.ZonalAffinity.SpilloverRatio != tc.wantZonalAffinitySpilloverRatio {
					t.Errorf("Unexpected BackendService ZonalAffinity SpilloverRatio: got %v, want %v", bs.NetworkPassThroughLbTrafficPolicy.ZonalAffinity.SpilloverRatio, tc.wantZonalAffinitySpilloverRatio)
				}
			}
		})
	}

}

func TestDisableILBIngressFirewall(t *testing.T) {
	t.Parallel()
	fakeGCE := getFakeGCECloud(gce.DefaultTestClusterValues())
	nodeNames := []string{"test-node-1"}
	// create a test VM so that target tags can be found
	createVMInstanceWithTag(t, fakeGCE, "test-node-1", "test-node-1")

	svc := test.NewL4ILBService(false, 8080)
	namer := namer_util.NewL4Namer(kubeSystemUID, nil)

	l4ilbParams := &L4ILBParams{
		Service:                          svc,
		Cloud:                            fakeGCE,
		Namer:                            namer,
		DisableNodesFirewallProvisioning: true,
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	syncResult := &L4ILBSyncResult{
		Annotations: make(map[string]string),
	}

	l4.ensureIPv4NodesFirewall(nodeNames, "10.0.0.7", syncResult)
	if syncResult.Error != nil {
		t.Fatalf("ensureIPv4NodesFirewall() error %+v", syncResult)
	}

	ipv4FirewallName := l4.namer.L4Firewall(l4.Service.Namespace, l4.Service.Name)
	err := verifyFirewallNotExists(l4.cloud, ipv4FirewallName)
	if err != nil {
		t.Errorf("verifyFirewallNotExists(_, %s) for IPv4 ILB firewall returned error %v, want nil", ipv4FirewallName, err)
	}

	l4.ensureIPv6NodesFirewall("2001:db8::ff00:42:8329", nodeNames, syncResult)
	if syncResult.Error != nil {
		t.Fatalf("ensureIPv6NodesFirewall() error %+v", syncResult)
	}
	ipv6firewallName := l4.namer.L4IPv6Firewall(l4.Service.Namespace, l4.Service.Name)
	err = verifyFirewallNotExists(l4.cloud, ipv6firewallName)
	if err != nil {
		t.Errorf("verifyFirewallNotExists(_, %s) for IPv6 ILB firewall returned error %v, want nil", ipv6firewallName, err)
	}
}

// TestEnsureInternalLoadBalancerReservesAddressOnlyWhenRulesChange verifies that the ILB
// addresses are only reserved (and released) by syncs that create a forwarding rule or
// delete one to re-create it, and that the IP is reserved whenever a rule is deleted.
func TestEnsureInternalLoadBalancerReservesAddressOnlyWhenRulesChange(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}

	testCases := []struct {
		desc       string
		ipFamilies []v1.IPFamily
		// wantMutations is the number of address inserts and of address deletes when the
		// rules are created or re-created: one reservation and release per IP family.
		wantMutations int
		// globalAccessMutations is the number of address inserts and of address deletes
		// when global access is enabled: the IPv4 rule is patched, the IPv6 rule re-created.
		globalAccessMutations int
	}{
		{desc: "ipv4", ipFamilies: []v1.IPFamily{v1.IPv4Protocol}, wantMutations: 1, globalAccessMutations: 0},
		{desc: "ipv6", ipFamilies: []v1.IPFamily{v1.IPv6Protocol}, wantMutations: 1, globalAccessMutations: 1},
		{desc: "ipv4 ipv6", ipFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}, wantMutations: 2, globalAccessMutations: 1},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			svc := test.NewL4ILBDualStackService(8080, v1.ProtocolTCP, tc.ipFamilies, v1.ServiceExternalTrafficPolicyTypeCluster)
			l4 := mustSetupILBTestHandler(t, svc, nodeNames)
			am := trackAddressMutations(l4.cloud)
			l4.cloud.Compute().(*cloud.MockGCE).MockForwardingRules.DeleteHook = assertForwardingRuleIPReservedOnDeleteHook(t, l4.cloud)

			ensure := func(step string, wantMutations int) *L4ILBSyncResult {
				t.Helper()
				am.reset()
				result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
				if result.Error != nil {
					t.Fatalf("EnsureInternalLoadBalancer() on %s returned error %v, want nil", step, result.Error)
				}
				if inserts, deletes := am.counts(); inserts != wantMutations || deletes != wantMutations {
					t.Errorf("EnsureInternalLoadBalancer() on %s made %d address inserts and %d address deletes, want %d and %d", step, inserts, deletes, wantMutations, wantMutations)
				}
				svc.Annotations = result.Annotations
				assertDualStackILBResources(t, l4, nodeNames)
				return result
			}

			ipsAfterCreate := ensure("create", tc.wantMutations).Status.Ingress
			// The status reports the IPs of the created rules, the ones the reservation picked.
			var ruleIPs []v1.LoadBalancerIngress
			for _, family := range tc.ipFamilies {
				frName := l4.GetFRName()
				if family == v1.IPv6Protocol {
					frName = l4.getIPv6FRName()
				}
				fr, err := l4.forwardingRules.Get(frName)
				if err != nil || fr == nil {
					t.Fatalf("forwardingRules.Get(%q) = %v, %v, want the created rule", frName, fr, err)
				}
				ruleIPs = append(ruleIPs, v1.LoadBalancerIngress{IP: strings.Split(fr.IPAddress, "/")[0]})
			}
			if !sameIngressIPs(ruleIPs, ipsAfterCreate) {
				t.Errorf("EnsureInternalLoadBalancer() on create reported the IPs %v, want the IPs of the rules %v", ipsAfterCreate, ruleIPs)
			}
			if result := ensure("resync", 0); result.ResourceUpdates.WereAnyResourcesModified() {
				t.Errorf("EnsureInternalLoadBalancer() on resync modified resources: %v, want none", result.ResourceUpdates.String())
			}
			svc.Annotations[gce.ServiceAnnotationILBAllowGlobalAccess] = "true"
			if result := ensure("global access change", tc.globalAccessMutations); !result.ResourceUpdates.WereAnyResourcesModified() {
				t.Errorf("EnsureInternalLoadBalancer() on global access change modified no resources, want forwarding rule update")
			}
			for _, family := range tc.ipFamilies {
				frName := l4.GetFRName()
				if family == v1.IPv6Protocol {
					frName = l4.getIPv6FRName()
				}
				fr, err := l4.forwardingRules.Get(frName)
				if err != nil || fr == nil || !fr.AllowGlobalAccess {
					t.Errorf("forwardingRules.Get(%q) = %v, %v, want AllowGlobalAccess = true", frName, fr, err)
				}
			}
			svc.Spec.Ports[0].Port = 8081
			ensure("ports change", tc.wantMutations)
			svc.Spec.Ports[0].Protocol = v1.ProtocolUDP
			result := ensure("protocol change", tc.wantMutations)

			if !sameIngressIPs(ipsAfterCreate, result.Status.Ingress) {
				t.Errorf("EnsureInternalLoadBalancer() changed the LoadBalancer IPs from %v to %v", ipsAfterCreate, result.Status.Ingress)
			}
		})
	}
}

// TestEnsureInternalLoadBalancerKeepsRulesWhenReservationFails verifies that a sync that
// has to re-create the forwarding rules leaves them in place when their IPs can't be
// reserved, and doesn't leave an address behind.
func TestEnsureInternalLoadBalancerKeepsRulesWhenReservationFails(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}
	changePorts := func(svc *v1.Service) { svc.Spec.Ports[0].Port = 8081 }
	changeProtocol := func(svc *v1.Service) { svc.Spec.Ports[0].Protocol = v1.ProtocolUDP }

	testCases := []struct {
		desc   string
		change func(svc *v1.Service)
		// ipv4Fails is whether the reservation of the IPv4 address fails too; the one of
		// the IPv6 address always fails.
		ipv4Fails bool
		// wantResource is the resource in error. ensureDualStackResources ensures both
		// families and reports the last error, while a protocol change stops at the first
		// failed reservation.
		wantResource string
	}{
		{
			desc:         "ports change, both reservations fail",
			change:       changePorts,
			ipv4Fails:    true,
			wantResource: annotations.ForwardingRuleIPv6Resource,
		},
		{
			desc:         "protocol change, both reservations fail",
			change:       changeProtocol,
			ipv4Fails:    true,
			wantResource: annotations.ForwardingRuleResource,
		},
		{
			// Both IPs are held before either rule is deleted: the IPv4 rule must be kept
			// although its IP could be reserved.
			desc:         "protocol change, only the IPv6 reservation fails",
			change:       changeProtocol,
			ipv4Fails:    false,
			wantResource: annotations.ForwardingRuleIPv6Resource,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			svc := test.NewL4ILBDualStackService(8080, v1.ProtocolTCP, []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}, v1.ServiceExternalTrafficPolicyTypeCluster)
			l4 := mustSetupILBTestHandler(t, svc, nodeNames)
			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Fatalf("EnsureInternalLoadBalancer() on create returned error %v, want nil", result.Error)
			}
			svc.Annotations = result.Annotations
			var wantRules []*composite.ForwardingRule
			for _, name := range []string{l4.GetFRName(), l4.getIPv6FRName()} {
				fr, err := l4.forwardingRules.Get(name)
				if err != nil || fr == nil {
					t.Fatalf("forwardingRules.Get(%q) = %v, %v, want the rule created", name, fr, err)
				}
				wantRules = append(wantRules, fr)
			}

			errInsert := &googleapi.Error{Code: http.StatusInternalServerError, Message: "injected address insert error"}
			mockGCE := l4.cloud.Compute().(*cloud.MockGCE)
			mockGCE.MockAddresses.InsertHook = func(ctx context.Context, key *meta.Key, obj *ga.Address, m *cloud.MockAddresses, options ...cloud.Option) (bool, error) {
				if tc.ipv4Fails || strings.Contains(obj.Address, ":") {
					return true, errInsert
				}
				return mock.InsertAddressHook(ctx, key, obj, m, options...)
			}
			tc.change(svc)
			result = l4.EnsureInternalLoadBalancer(nodeNames, svc)

			if !errors.Is(result.Error, errInsert) {
				t.Errorf("EnsureInternalLoadBalancer() returned error %v, want %v", result.Error, errInsert)
			}
			if result.GCEResourceInError != tc.wantResource {
				t.Errorf("EnsureInternalLoadBalancer() returned resource in error %q, want %q", result.GCEResourceInError, tc.wantResource)
			}
			for _, want := range wantRules {
				got, err := l4.forwardingRules.Get(want.Name)
				if err != nil {
					t.Errorf("forwardingRules.Get(%q) returned error %v, want nil", want.Name, err)
					continue
				}
				if diff := cmp.Diff(want, got); diff != "" {
					t.Errorf("forwarding rule %q changed (-want +got):\n%s", want.Name, diff)
				}
			}
			if addrs, err := mockGCE.MockAddresses.List(t.Context(), l4.cloud.Region(), filter.None); err != nil || len(addrs) != 0 {
				t.Errorf("addresses after the sync = %v, %v, want none", addrs, err)
			}
		})
	}
}

// addressMutations counts the calls that change addresses in a fake cloud:
// inserts, and deletes of addresses that exist. Deletes of addresses that
// don't exist (e.g. the cleanup of IPv4 resources of an IPv6 only Service)
// don't change anything and are not counted.
type addressMutations struct {
	inserts atomic.Int32
	deletes atomic.Int32
}

// trackAddressMutations installs hooks on the fake cloud that count address mutations.
// Inserts keep assigning IPs the same way getFakeGCECloud does.
func trackAddressMutations(fakeGCE *gce.Cloud) *addressMutations {
	am := &addressMutations{}
	mockGCE := fakeGCE.Compute().(*cloud.MockGCE)
	mockGCE.MockAddresses.InsertHook = func(ctx context.Context, key *meta.Key, obj *ga.Address, m *cloud.MockAddresses, options ...cloud.Option) (bool, error) {
		am.inserts.Add(1)
		return mock.InsertAddressHook(ctx, key, obj, m, options...)
	}
	mockGCE.MockAddresses.DeleteHook = func(ctx context.Context, key *meta.Key, m *cloud.MockAddresses, options ...cloud.Option) (bool, error) {
		m.Lock.Lock()
		_, exists := m.Objects[*key]
		m.Lock.Unlock()
		if exists {
			am.deletes.Add(1)
		}
		return false, nil
	}
	return am
}

func (am *addressMutations) reset() {
	am.inserts.Store(0)
	am.deletes.Store(0)
}

func (am *addressMutations) counts() (inserts, deletes int) {
	return int(am.inserts.Load()), int(am.deletes.Load())
}

// assertForwardingRuleIPReservedOnDeleteHook returns a forwarding rules DeleteHook that
// fails the test when a forwarding rule is deleted while its IP is not reserved by an
// address, for both IPv4 and IPv6 rules.
func assertForwardingRuleIPReservedOnDeleteHook(t *testing.T, fakeGCE *gce.Cloud) func(ctx context.Context, key *meta.Key, m *cloud.MockForwardingRules, options ...cloud.Option) (bool, error) {
	return func(ctx context.Context, key *meta.Key, m *cloud.MockForwardingRules, _ ...cloud.Option) (bool, error) {
		fr, err := m.Get(ctx, key)
		if utils.IsNotFoundError(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// IPv6 forwarding rules store the address in CIDR form.
		frIP := net.ParseIP(strings.Split(fr.IPAddress, "/")[0])
		if frIP == nil {
			t.Errorf("forwarding rule %s is deleted with unparsable IP %q", fr.Name, fr.IPAddress)
			return false, nil
		}
		addrs, err := fakeGCE.Compute().(*cloud.MockGCE).MockAddresses.List(ctx, fakeGCE.Region(), filter.None)
		if err != nil {
			return false, err
		}
		for _, addr := range addrs {
			if addrIP := net.ParseIP(addr.Address); addrIP != nil && addrIP.Equal(frIP) {
				return false, nil
			}
		}
		t.Errorf("forwarding rule %s is deleted while its IP %s is not reserved", fr.Name, fr.IPAddress)
		return false, nil
	}
}

// sameIngressIPs reports whether the two LoadBalancer statuses list the same IPs,
// regardless of the notation used for IPv6 addresses.
func sameIngressIPs(want, got []v1.LoadBalancerIngress) bool {
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		wantIP, gotIP := net.ParseIP(want[i].IP), net.ParseIP(got[i].IP)
		if wantIP == nil || gotIP == nil || !wantIP.Equal(gotIP) {
			return false
		}
	}
	return true
}

// unreservedHolder returns a Holder whose Hold returns ip without reserving an address,
// for tests that call the ensure functions directly.
func unreservedHolder(ip string) *address.Holder {
	return address.NewHolder(func() (address.HoldResult, error) {
		return address.HoldResult{IP: ip}, nil
	})
}

func mustSetupILBTestHandler(t *testing.T, svc *v1.Service, nodeNames []string) *L4 {
	vals := gce.DefaultTestClusterValues()

	namer := namer_util.NewL4Namer(kubeSystemUID, nil)
	fakeGCE := getFakeGCECloud(vals)

	l4ilbParams := &L4ILBParams{
		Service:          svc,
		Cloud:            fakeGCE,
		Namer:            namer,
		Recorder:         record.NewFakeRecorder(100),
		DualStackEnabled: true,
		NetworkResolver:  network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
	}
	l4 := NewL4Handler(l4ilbParams, klog.TODO())
	l4.healthChecks = healthchecks.Fake(fakeGCE, l4ilbParams.Recorder)

	if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
		t.Fatalf("Unexpected error when adding nodes %v", err)
	}

	// Create cluster subnet with Internal IPV6 range. Mock GCE uses subnet with empty string name.
	clusterSubnetName := ""
	key := meta.RegionalKey(clusterSubnetName, l4.cloud.Region())
	subnetToCreate := &compute.Subnetwork{
		Ipv6AccessType: subnetInternalIPv6AccessType,
		StackType:      "IPV4_IPV6",
	}
	err := fakeGCE.Compute().(*cloud.MockGCE).Subnetworks().Insert(context.TODO(), key, subnetToCreate)
	if err != nil {
		t.Fatalf("failed to create subnet %v, error: %v", subnetToCreate, err)
	}
	return l4
}

func assertILBResources(t *testing.T, l4 *L4, nodeNames []string, resourceAnnotations map[string]string) {
	t.Helper()
	assertILBResourcesWithCustomSubnet(t, l4, nodeNames, resourceAnnotations, l4.cloud.SubnetworkURL())
}

func assertILBResourcesWithCustomSubnet(t *testing.T, l4 *L4, nodeNames []string, resourceAnnotations map[string]string, expectedSubnet string) {
	t.Helper()

	err := verifyILBIPv4NodesFirewall(l4, nodeNames)
	if err != nil {
		t.Errorf("verifyILBIPv4NodesFirewall(_, %v) returned error %v, want nil", nodeNames, err)
	}

	err = verifyILBIPv4HealthCheckFirewall(l4, nodeNames)
	if err != nil {
		t.Errorf("verifyILBIPv4HealthCheckFirewall(_, %v) returned error %v, want nil", nodeNames, err)
	}

	healthCheck, err := getAndVerifyILBHealthCheck(l4)
	if err != nil {
		t.Errorf("getAndVerifyILBHealthCheck(_) returned error %v, want nil", err)
	}

	backendService, err := getAndVerifyILBBackendService(l4, healthCheck)
	if err != nil {
		t.Errorf("getAndVerifyILBBackendService(_, %v) returned error %v, want nil", healthCheck, err)
	}

	err = verifyILBIPv4ForwardingRule(l4, backendService.SelfLink, expectedSubnet)
	if err != nil {
		t.Errorf("getAndVerifyILBForwardingRule(_, %s) returned error %v, want nil", backendService.SelfLink, err)
	}

	expectedAnnotations := buildExpectedAnnotations(l4)
	if !reflect.DeepEqual(expectedAnnotations, resourceAnnotations) {
		t.Fatalf("Expected annotations %v, got %v", expectedAnnotations, resourceAnnotations)
	}
}

func assertDualStackILBResources(t *testing.T, l4 *L4, nodeNames []string) {
	t.Helper()

	assertDualStackILBResourcesWithCustomSubnet(t, l4, nodeNames, l4.cloud.SubnetworkURL())
}

func assertDualStackILBResourcesWithCustomSubnet(t *testing.T, l4 *L4, nodeNames []string, expectedSubnet string) {
	t.Helper()

	healthCheck, err := getAndVerifyILBHealthCheck(l4)
	if err != nil {
		t.Errorf("getAndVerifyHealthCheck(_) returned error %v, want nil", err)
	}

	backendService, err := getAndVerifyILBBackendService(l4, healthCheck)
	if err != nil {
		t.Errorf("getAndVerifyBackendService(_, %v) returned error %v, want nil", healthCheck, err)
	}

	if l4utils.NeedsIPv4(l4.Service) {
		err = verifyILBIPv4ForwardingRule(l4, backendService.SelfLink, expectedSubnet)
		if err != nil {
			t.Errorf("verifyILBIPv4ForwardingRule(_, %s) returned error %v, want nil", backendService.SelfLink, err)
		}

		err = verifyILBIPv4NodesFirewall(l4, nodeNames)
		if err != nil {
			t.Errorf("verifyILBIPv4NodesFirewall(_, %s) returned error %v, want nil", nodeNames, err)
		}

		err = verifyILBIPv4HealthCheckFirewall(l4, nodeNames)
		if err != nil {
			t.Errorf("verifyILBIPv4HealthCheckFirewall(_, %s) returned error %v, want nil", nodeNames, err)
		}
	} else {
		err = verifyILBIPv4ResourcesDeletedOnSync(l4)
		if err != nil {
			t.Errorf("verifyILBIPv4ResourcesDeletedOnSync(_) returned error %v, want nil", err)
		}
	}
	if l4utils.NeedsIPv6(l4.Service) {
		err = verifyILBIPv6ForwardingRule(l4, backendService.SelfLink, expectedSubnet)
		if err != nil {
			t.Errorf("verifyILBIPv6ForwardingRule(_, %s) returned error %v, want nil", backendService.SelfLink, err)
		}

		err = verifyILBIPv6NodesFirewall(l4, nodeNames)
		if err != nil {
			t.Errorf("verifyILBIPv6NodesFirewall(_, %v) returned error %v, want nil", nodeNames, err)
		}

		err = verifyILBIPv6HealthCheckFirewall(l4, nodeNames)
		if err != nil {
			t.Errorf("verifyILBIPv6HealthCheckFirewall(_, %v) returned error %v, want nil", nodeNames, err)
		}
	} else {
		err = verifyILBIPv6ResourcesDeletedOnSync(l4)
		if err != nil {
			t.Errorf("verifyILBIPv6ResourcesDeletedOnSync(_) returned error %v, want nil", err)
		}
	}

	expectedAnnotations := buildExpectedAnnotations(l4)
	if !reflect.DeepEqual(expectedAnnotations, l4.Service.Annotations) {
		diff := cmp.Diff(expectedAnnotations, l4.Service.Annotations)
		t.Errorf("Expected annotations %v, got %v, diff %v", expectedAnnotations, l4.Service.Annotations, diff)
	}
}

func buildExpectedAnnotations(l4 *L4) map[string]string {
	isSharedHC := !servicehelper.RequestsOnlyLocalTraffic(l4.Service)
	sharedHCFW := isSharedHC && l4.network.IsDefault
	proto := utils.GetProtocol(l4.Service.Spec.Ports)

	backendName := l4.namer.L4Backend(l4.Service.Namespace, l4.Service.Name)
	hcName := l4.namer.L4HealthCheck(l4.Service.Namespace, l4.Service.Name, isSharedHC)

	expectedAnnotations := map[string]string{
		annotations.BackendServiceKey: backendName,
		annotations.HealthcheckKey:    hcName,
	}

	if l4utils.NeedsIPv4(l4.Service) {
		hcFwName := l4.namer.L4HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, sharedHCFW)

		expectedAnnotations[annotations.FirewallRuleForHealthcheckKey] = hcFwName
		expectedAnnotations[annotations.FirewallRuleKey] = backendName

		ipv4FRName := l4.GetFRName()
		if proto == v1.ProtocolTCP {
			expectedAnnotations[annotations.TCPForwardingRuleKey] = ipv4FRName
		} else {
			expectedAnnotations[annotations.UDPForwardingRuleKey] = ipv4FRName
		}
	}
	if l4utils.NeedsIPv6(l4.Service) {
		ipv6hcFwName := l4.namer.L4IPv6HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, sharedHCFW)
		ipv6FirewallName := l4.namer.L4IPv6Firewall(l4.Service.Namespace, l4.Service.Name)

		expectedAnnotations[annotations.FirewallRuleForHealthcheckIPv6Key] = ipv6hcFwName
		expectedAnnotations[annotations.FirewallRuleIPv6Key] = ipv6FirewallName

		ipv6FRName := l4.getIPv6FRName()
		if proto == v1.ProtocolTCP {
			expectedAnnotations[annotations.TCPForwardingRuleIPv6Key] = ipv6FRName
		} else {
			expectedAnnotations[annotations.UDPForwardingRuleIPv6Key] = ipv6FRName
		}
	}
	return expectedAnnotations
}

func getAndVerifyILBHealthCheck(l4 *L4) (*composite.HealthCheck, error) {
	isSharedHC := !servicehelper.RequestsOnlyLocalTraffic(l4.Service)
	hcName := l4.namer.L4HealthCheck(l4.Service.Namespace, l4.Service.Name, isSharedHC)

	healthcheck, err := composite.GetHealthCheck(l4.cloud, meta.GlobalKey(hcName), meta.VersionGA, klog.TODO())
	if err != nil {
		return nil, fmt.Errorf("failed to fetch healthcheck %s - err %w", hcName, err)
	}

	if healthcheck.Name != hcName {
		return nil, fmt.Errorf("unexpected name for healthcheck '%s' - expected '%s'", healthcheck.Name, hcName)
	}

	expectedDesc, err := utils.MakeL4LBServiceDescription(utils.ServiceKeyFunc(l4.Service.Namespace, l4.Service.Name), "", meta.VersionGA, isSharedHC, utils.ILB)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate Health Check description")
	}
	if healthcheck.Description != expectedDesc {
		return nil, fmt.Errorf("unexpected description in healthcheck - Expected %s, Got %s", healthcheck.Description, expectedDesc)
	}
	return healthcheck, nil
}

func getAndVerifyILBBackendService(l4 *L4, healthCheck *composite.HealthCheck) (*composite.BackendService, error) {
	backendServiceName := l4.namer.L4Backend(l4.Service.Namespace, l4.Service.Name)
	key := meta.RegionalKey(backendServiceName, l4.cloud.Region())
	bs, err := composite.GetBackendService(l4.cloud, key, meta.VersionGA, klog.TODO())
	if err != nil {
		return nil, fmt.Errorf("failed to fetch backend service %s - err %w", backendServiceName, err)
	}
	proto := utils.GetProtocol(l4.Service.Spec.Ports)
	if bs.Protocol != string(proto) {
		return nil, fmt.Errorf("unexpected protocol '%s' for backend service %v", bs.Protocol, bs)
	}
	backendServiceLink := cloud.SelfLink(meta.VersionGA, l4.cloud.ProjectID(), "backendServices", key)
	if bs.SelfLink != backendServiceLink {
		return nil, fmt.Errorf("unexpected self link in backend service - Expected %s, Got %s", bs.SelfLink, backendServiceLink)
	}

	resourceDesc, err := utils.MakeL4LBServiceDescription(utils.ServiceKeyFunc(l4.Service.Namespace, l4.Service.Name), "", meta.VersionGA, false, utils.ILB)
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
	if bs.Network != l4.network.NetworkURL {
		return nil, fmt.Errorf("unexpected network in backend service - Expected %s, Got %s", l4.network.NetworkURL, bs.Network)
	}
	return bs, nil
}

func verifyILBIPv4ForwardingRule(l4 *L4, backendServiceLink, expectedSubnet string) error {
	frName := l4.GetFRName()
	return verifyILBForwardingRule(l4, frName, backendServiceLink, expectedSubnet, l4.network.NetworkURL)
}

func verifyILBIPv6ForwardingRule(l4 *L4, backendServiceLink, expectedSubnet string) error {
	ipv6FrName := l4.getIPv6FRName()
	return verifyILBForwardingRule(l4, ipv6FrName, backendServiceLink, expectedSubnet, l4.network.NetworkURL)
}

func verifyILBForwardingRule(l4 *L4, frName, backendServiceLink, expectedSubnet, expectedNetworkURL string) error {
	fwdRule, err := composite.GetForwardingRule(l4.cloud, meta.RegionalKey(frName, l4.cloud.Region()), meta.VersionGA, klog.TODO())
	if err != nil {
		return fmt.Errorf("failed to fetch forwarding rule %s - err %w", frName, err)
	}
	if fwdRule.Name != frName {
		return fmt.Errorf("unexpected name for forwarding rule '%s' - expected '%s'", fwdRule.Name, frName)
	}
	if fwdRule.LoadBalancingScheme != string(cloud.SchemeInternal) {
		return fmt.Errorf("unexpected LoadBalancingScheme for forwarding rule '%s' - expected '%s'", fwdRule.LoadBalancingScheme, cloud.SchemeInternal)
	}

	proto := utils.GetProtocol(l4.Service.Spec.Ports)
	if fwdRule.IPProtocol != string(proto) {
		return fmt.Errorf("unexpected protocol '%s' for forwarding rule %v", fwdRule.IPProtocol, fwdRule)
	}

	if fwdRule.BackendService != backendServiceLink {
		return fmt.Errorf("unexpected backend service link '%s' for forwarding rule, expected '%s'", fwdRule.BackendService, backendServiceLink)
	}

	if fwdRule.Network != expectedNetworkURL {
		return fmt.Errorf("unexpected network %q in forwarding rule, expected %q",
			fwdRule.Network, expectedNetworkURL)
	}
	if !strings.HasSuffix(fwdRule.Subnetwork, expectedSubnet) {
		return fmt.Errorf("unexpected subnetwork %q in forwarding rule, expected %q",
			fwdRule.Subnetwork, expectedSubnet)
	}

	addr, err := l4.cloud.GetRegionAddress(frName, l4.cloud.Region())
	if err == nil || addr != nil {
		return fmt.Errorf("expected error when looking up ephemeral address, got %v", addr)
	}
	return nil
}

func verifyILBIPv4NodesFirewall(l4 *L4, nodeNames []string) error {
	fwName := l4.namer.L4Firewall(l4.Service.Namespace, l4.Service.Name)
	fwDesc, err := utils.MakeL4LBServiceDescription(utils.ServiceKeyFunc(l4.Service.Namespace, l4.Service.Name), "", meta.VersionGA, false, utils.ILB)
	if err != nil {
		return fmt.Errorf("failed to create description for resources, err %w", err)
	}

	sourceRanges, err := l4utils.IPv4ServiceSourceRanges(l4.Service)
	if err != nil {
		return fmt.Errorf("l4utils.IPv4ServiceSourceRanges(%+v) returned error %v, want nil", l4.Service, err)
	}
	return verifyFirewall(l4.cloud, nodeNames, fwName, fwDesc, sourceRanges, l4.network.NetworkURL)
}

func verifyILBIPv6NodesFirewall(l4 *L4, nodeNames []string) error {
	ipv6FirewallName := l4.namer.L4IPv6Firewall(l4.Service.Namespace, l4.Service.Name)

	fwDesc, err := utils.MakeL4LBServiceDescription(utils.ServiceKeyFunc(l4.Service.Namespace, l4.Service.Name), "", meta.VersionGA, false, utils.ILB)
	if err != nil {
		return fmt.Errorf("failed to create description for resources, err %w", err)
	}

	sourceRanges, err := l4utils.IPv6ServiceSourceRanges(l4.Service)
	if err != nil {
		return fmt.Errorf("l4utils.IPv6ServiceSourceRanges(%+v) returned error %v, want nil", l4.Service, err)
	}
	return verifyFirewall(l4.cloud, nodeNames, ipv6FirewallName, fwDesc, sourceRanges, l4.network.NetworkURL)
}

func verifyILBIPv4HealthCheckFirewall(l4 *L4, nodeNames []string) error {
	isSharedHC := !servicehelper.RequestsOnlyLocalTraffic(l4.Service) && l4.network.IsDefault

	hcFwName := l4.namer.L4HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, isSharedHC)
	hcFwDesc, err := utils.MakeL4LBFirewallDescription(utils.ServiceKeyFunc(l4.Service.Namespace, l4.Service.Name), "", meta.VersionGA, isSharedHC)
	if err != nil {
		return fmt.Errorf("failed to calculate description for health check for service %v, error %v", l4.Service, err)
	}

	return verifyFirewall(l4.cloud, nodeNames, hcFwName, hcFwDesc, gce.L4LoadBalancerSrcRanges(), l4.network.NetworkURL)
}

func verifyILBIPv6HealthCheckFirewall(l4 *L4, nodeNames []string) error {
	isSharedHC := !servicehelper.RequestsOnlyLocalTraffic(l4.Service)

	ipv6hcFwName := l4.namer.L4IPv6HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, isSharedHC)
	hcFwDesc, err := utils.MakeL4LBFirewallDescription(utils.ServiceKeyFunc(l4.Service.Namespace, l4.Service.Name), "", meta.VersionGA, isSharedHC)
	if err != nil {
		return fmt.Errorf("failed to calculate decsription for health check for service %v, error %v", l4.Service, err)
	}

	expectedIPv6Ranges := []string{healthchecks.L4ILBIPv6HCRange}
	if isSharedHC {
		expectedIPv6Ranges = []string{healthchecks.L4ILBIPv6HCRange, healthchecks.L4NetLBIPv6HCRange}
	}
	return verifyFirewall(l4.cloud, nodeNames, ipv6hcFwName, hcFwDesc, expectedIPv6Ranges, l4.network.NetworkURL)
}

func assertILBResourcesDeleted(t *testing.T, l4 *L4) {
	t.Helper()

	nodesFwName := l4.namer.L4Firewall(l4.Service.Namespace, l4.Service.Name)
	hcFwNameShared := l4.namer.L4HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, true)
	hcFwNameNonShared := l4.namer.L4HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, false)

	fwNames := []string{
		nodesFwName,
		hcFwNameShared,
		hcFwNameNonShared,
	}

	for _, fwName := range fwNames {
		err := verifyFirewallNotExists(l4.cloud, fwName)
		if err != nil {
			t.Errorf("verifyFirewallNotExists(_, %s) returned error %v, want nil", fwName, err)
		}
	}

	frName := l4.GetFRName()
	err := verifyForwardingRuleNotExists(l4.cloud, frName)
	if err != nil {
		t.Errorf("verifyForwardingRuleNotExists(_, %s) returned error %v, want nil", frName, err)
	}

	hcNameShared := l4.namer.L4HealthCheck(l4.Service.Namespace, l4.Service.Name, true)
	err = verifyHealthCheckNotExists(l4.cloud, hcNameShared, meta.Global, klog.TODO())
	if err != nil {
		t.Errorf("verifyHealthCheckNotExists(_, %s)", hcNameShared)
	}

	hcNameNonShared := l4.namer.L4HealthCheck(l4.Service.Namespace, l4.Service.Name, false)
	err = verifyHealthCheckNotExists(l4.cloud, hcNameNonShared, meta.Global, klog.TODO())
	if err != nil {
		t.Errorf("verifyHealthCheckNotExists(_, %s)", hcNameNonShared)
	}

	err = verifyBackendServiceNotExists(l4.cloud, nodesFwName)
	if err != nil {
		t.Errorf("verifyBackendServiceNotExists(_, %s)", nodesFwName)
	}

	err = verifyAddressNotExists(l4.cloud, frName)
	if err != nil {
		t.Errorf("verifyAddressNotExists(_, %s)", frName)
	}
}

func assertDualStackILBResourcesDeleted(t *testing.T, l4 *L4) {
	t.Helper()

	err := verifyILBCommonDualStackResourcesDeleted(l4)
	if err != nil {
		t.Errorf("verifyCommonDualStackResourcesDeleted(_) returned erorr %v, want nil", err)
	}

	err = verifyILBIPv4ResourcesDeletedOnSync(l4)
	if err != nil {
		t.Errorf("verifyILBIPv4ResourcesDeletedOnSync(_) returned erorr %v, want nil", err)
	}

	err = verifyILBIPv6ResourcesDeletedOnSync(l4)
	if err != nil {
		t.Errorf("verifyILBIPv4ResourcesDeletedOnSync(_) returned erorr %v, want nil", err)
	}

	// Check health check firewalls separately, because we don't clean them on sync, only on final deletion
	ipv4HcFwNameShared := l4.namer.L4HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, true)
	ipv6HcFwNameShared := l4.namer.L4IPv6HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, true)
	ipv4HcFwNameNonShared := l4.namer.L4HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, false)
	ipv6HcFwNameNonShared := l4.namer.L4IPv6HealthCheckFirewall(l4.Service.Namespace, l4.Service.Name, false)

	fwNames := []string{
		ipv4HcFwNameShared,
		ipv4HcFwNameNonShared,
		ipv6HcFwNameShared,
		ipv6HcFwNameNonShared,
	}

	for _, fwName := range fwNames {
		err = verifyFirewallNotExists(l4.cloud, fwName)
		if err != nil {
			t.Errorf("verifyFirewallNotExists(_, %s) returned error %v, want nil", fwName, err)
		}
	}
}

func verifyILBCommonDualStackResourcesDeleted(l4 *L4) error {
	backendServiceName := l4.namer.L4Backend(l4.Service.Namespace, l4.Service.Name)

	err := verifyBackendServiceNotExists(l4.cloud, backendServiceName)
	if err != nil {
		return fmt.Errorf("verifyBackendServiceNotExists(_, %s)", backendServiceName)
	}

	hcNameShared := l4.namer.L4HealthCheck(l4.Service.Namespace, l4.Service.Name, true)
	err = verifyHealthCheckNotExists(l4.cloud, hcNameShared, meta.Global, klog.TODO())
	if err != nil {
		return fmt.Errorf("verifyHealthCheckNotExists(_, %s)", hcNameShared)
	}

	hcNameNonShared := l4.namer.L4HealthCheck(l4.Service.Namespace, l4.Service.Name, false)
	err = verifyHealthCheckNotExists(l4.cloud, hcNameNonShared, meta.Global, klog.TODO())
	if err != nil {
		return fmt.Errorf("verifyHealthCheckNotExists(_, %s)", hcNameNonShared)
	}

	err = verifyAddressNotExists(l4.cloud, backendServiceName)
	if err != nil {
		return fmt.Errorf("verifyAddressNotExists(_, %s)", backendServiceName)
	}
	return nil
}

// we don't delete ipv4 health check firewall on sync
func verifyILBIPv4ResourcesDeletedOnSync(l4 *L4) error {
	ipv4FwName := l4.namer.L4Backend(l4.Service.Namespace, l4.Service.Name)
	err := verifyFirewallNotExists(l4.cloud, ipv4FwName)
	if err != nil {
		return fmt.Errorf("verifyFirewallNotExists(_, %s) returned error %w, want nil", ipv4FwName, err)
	}

	ipv4FrName := l4.GetFRName()
	err = verifyForwardingRuleNotExists(l4.cloud, ipv4FrName)
	if err != nil {
		return fmt.Errorf("verifyForwardingRuleNotExists(_, %s) returned error %w, want nil", ipv4FrName, err)
	}

	addressName := ipv4FwName
	err = verifyAddressNotExists(l4.cloud, addressName)
	if err != nil {
		return fmt.Errorf("verifyAddressNotExists(_, %s)", addressName)
	}

	return nil
}

// we don't delete ipv6 health check firewall on sync
func verifyILBIPv6ResourcesDeletedOnSync(l4 *L4) error {
	ipv6FwName := l4.namer.L4IPv6Firewall(l4.Service.Namespace, l4.Service.Name)
	err := verifyFirewallNotExists(l4.cloud, ipv6FwName)
	if err != nil {
		return fmt.Errorf("verifyFirewallNotExists(_, %s) returned error %w, want nil", ipv6FwName, err)
	}

	ipv6FrName := l4.getIPv6FRName()
	err = verifyForwardingRuleNotExists(l4.cloud, ipv6FrName)
	if err != nil {
		return fmt.Errorf("verifyForwardingRuleNotExists(_, %s) returned error %w, want nil", ipv6FrName, err)
	}

	return nil
}

func createVMInstanceWithTag(t *testing.T, fakeGCE *gce.Cloud, name, tag string) {
	err := fakeGCE.Compute().Instances().Insert(context.Background(),
		meta.ZonalKey(tag, "us-central1-b"),
		&compute.Instance{
			Name: name,
			Zone: "us-central1-b",
			Tags: &compute.Tags{
				Items: []string{tag},
			},
		})
	if err != nil {
		t.Errorf("failed to create instance err=%v", err)
	}
}

func TestEnsureInternalLoadBalancer_L4LBConfigLogging(t *testing.T) {
	loggingEnabled := &composite.BackendServiceLogConfig{Enable: true, SampleRate: 1.0, OptionalMode: "EXCLUDE_ALL_OPTIONAL"}
	loggingDisabled := &composite.BackendServiceLogConfig{Enable: false}
	loggingEnabledWithCustomFields := &composite.BackendServiceLogConfig{
		Enable:         true,
		SampleRate:     0.5,
		OptionalMode:   "CUSTOM",
		OptionalFields: []string{"field1", "field2"},
	}

	enabledConfig := &l4lbconfigv1.LoggingConfig{Enabled: true}
	disabledConfig := &l4lbconfigv1.LoggingConfig{Enabled: false}
	complexConfig := &l4lbconfigv1.LoggingConfig{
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
		expectError       bool
		expectedGCEConfig *composite.BackendServiceLogConfig
	}{
		{
			desc:              "Flag OFF, Should ignore CRD and preserve GCE state",
			manageLoggingFlag: false,
			existingGCEConfig: loggingEnabled,
			crdLoggingConfig:  disabledConfig, // Attempt to disable
			hasAnnotation:     true,
			expectedGCEConfig: loggingEnabled, // Remains enabled
		},
		{
			desc:              "Flag ON, No Annotation: Preserve GCE state (Cease Management)",
			manageLoggingFlag: true,
			existingGCEConfig: loggingEnabled,
			hasAnnotation:     false,
			expectedGCEConfig: loggingEnabled,
		},
		{
			desc:              "Flag ON, CRD enables logging, Update GCE",
			manageLoggingFlag: true,
			existingGCEConfig: loggingDisabled,
			crdLoggingConfig:  enabledConfig,
			hasAnnotation:     true,
			expectedGCEConfig: loggingEnabled,
		},
		{
			desc:              "Flag ON, CRD field omitted, Preserve current state",
			manageLoggingFlag: true,
			existingGCEConfig: loggingEnabled,
			crdLoggingConfig:  nil, // Omitted top-level section
			hasAnnotation:     true,
			expectedGCEConfig: loggingEnabled, // Stays enabled
		},
		{
			desc:              "Complex Mapping, Verify SampleRate and OptionalFields",
			manageLoggingFlag: true,
			existingGCEConfig: loggingDisabled,
			crdLoggingConfig:  complexConfig,
			hasAnnotation:     true,
			expectedGCEConfig: loggingEnabledWithCustomFields,
		},
		{
			desc:              "Complex Mapping, From Complex to Simple",
			manageLoggingFlag: true,
			existingGCEConfig: loggingEnabledWithCustomFields,
			crdLoggingConfig:  enabledConfig,
			hasAnnotation:     true,
			expectedGCEConfig: loggingEnabled,
		},
		{
			desc:              "CRD Object Deleted, Preserve current state and issue warning",
			manageLoggingFlag: true,
			existingGCEConfig: loggingEnabled,
			crdLoggingConfig:  nil,
			hasAnnotation:     true,
			expectError:       true, // Trigger the "DoesNotExist" error path
			expectedGCEConfig: loggingEnabled,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			flags.F.ManageL4LBLogging = tc.manageLoggingFlag
			vals := gce.DefaultTestClusterValues()
			fakeGCE := getFakeGCECloud(vals)
			nodeNames := []string{"test-node-1"}
			svc := test.NewL4ILBService(false, 8080)

			configName := "l4-config"
			lister := cache.NewStore(cache.MetaNamespaceKeyFunc)

			if tc.hasAnnotation {
				svc.Annotations[annotations.L4LBConfigKey] = configName
				if tc.crdLoggingConfig != nil {
					lister.Add(&l4lbconfigv1.L4LBConfig{
						ObjectMeta: metav1.ObjectMeta{Name: configName, Namespace: svc.Namespace},
						Spec:       l4lbconfigv1.L4LBConfigSpec{Logging: tc.crdLoggingConfig},
					})
				}
				// If tc.expectError is true, we leave the lister empty to simulate missing CRD
			}

			// Setup existing state in GCE
			bsName := namer_util.NewL4Namer(kubeSystemUID, nil).L4Backend(svc.Namespace, svc.Name)
			if tc.existingGCEConfig != nil {
				key := meta.RegionalKey(bsName, vals.Region)
				existingBS := &composite.BackendService{
					Name:      bsName,
					LogConfig: tc.existingGCEConfig,
					Protocol:  "TCP",
				}
				if err := composite.CreateBackendService(fakeGCE, key, existingBS, klog.TODO()); err != nil {
					t.Errorf("Failed to create fake backend service %s, err %v", bsName, err)
				}
			}

			l4 := NewL4Handler(&L4ILBParams{
				Service:          svc,
				Cloud:            fakeGCE,
				Namer:            namer_util.NewL4Namer(kubeSystemUID, nil),
				Recorder:         record.NewFakeRecorder(100),
				NetworkResolver:  network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
				L4LBConfigLister: lister,
			}, klog.TODO())
			l4.healthChecks = healthchecks.Fake(fakeGCE, l4.recorder)

			if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
				t.Errorf("Unexpected error when adding nodes %v", err)
			}

			// Execute sync
			l4.EnsureInternalLoadBalancer(nodeNames, svc)

			// Verification
			key := meta.RegionalKey(bsName, fakeGCE.Region())
			finalBS, _ := composite.GetBackendService(fakeGCE, key, meta.VersionGA, klog.TODO())

			if diff := cmp.Diff(tc.expectedGCEConfig, finalBS.LogConfig); diff != "" {
				t.Errorf("BackendService LogConfig mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestEnsureInternalLoadBalancerIPCollectionError(t *testing.T) {
	flags.F.EnableBYOIPv6 = true
	defer func() { flags.F.EnableBYOIPv6 = false }()

	testCases := []struct {
		desc       string
		ipFamilies []v1.IPFamily
	}{
		{
			desc:       "IPv4 ILB service with ip-collection-v6",
			ipFamilies: []v1.IPFamily{v1.IPv4Protocol},
		},
		{
			desc:       "IPv6-only ILB service with ip-collection-v6",
			ipFamilies: []v1.IPFamily{v1.IPv6Protocol},
		},
		{
			desc:       "Dual-stack ILB service with ip-collection-v6",
			ipFamilies: []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			nodeNames := []string{"test-node-1"}
			vals := gce.DefaultTestClusterValues()
			fakeGCE := getFakeGCECloud(vals)

			key := meta.RegionalKey("", fakeGCE.Region())
			subnetToCreate := &compute.Subnetwork{
				Ipv6AccessType: subnetInternalIPv6AccessType,
				StackType:      "IPV4_IPV6",
			}
			if err := fakeGCE.Compute().(*cloud.MockGCE).Subnetworks().Insert(context.TODO(), key, subnetToCreate); err != nil {
				t.Fatalf("Failed to create mock cluster subnet: %v", err)
			}

			svc := test.NewL4ILBDualStackService(8080, v1.ProtocolTCP, tc.ipFamilies, v1.ServiceExternalTrafficPolicyTypeCluster)
			if svc.Annotations == nil {
				svc.Annotations = make(map[string]string)
			}
			svc.Annotations[annotations.IPCollectionV6AnnotationKey] = "my-collection"

			namer := namer_util.NewL4Namer(kubeSystemUID, namer_util.NewNamer(vals.ClusterName, "cluster-fw", klog.TODO()))

			l4Params := &L4ILBParams{
				Service:          svc,
				Cloud:            fakeGCE,
				Namer:            namer,
				Recorder:         record.NewFakeRecorder(100),
				NetworkResolver:  network.NewFakeResolver(network.DefaultNetwork(fakeGCE)),
				DualStackEnabled: true,
			}
			l4 := NewL4Handler(l4Params, klog.TODO())

			if _, err := test.CreateAndInsertNodes(l4.cloud, nodeNames, vals.ZoneName); err != nil {
				t.Errorf("Unexpected error when adding nodes %v", err)
			}

			result := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if result.Error != nil {
				t.Errorf("Expected no fatal error for unsupported annotation, but got %v", result.Error)
			}

			fakeRecorder := l4.recorder.(*record.FakeRecorder)
			warningFound := false
			for len(fakeRecorder.Events) > 0 {
				event := <-fakeRecorder.Events
				if strings.Contains(event, "Warning IPCollectionV6Error") {
					warningFound = true
					if !strings.Contains(event, "not supported for Internal LoadBalancers") {
						t.Errorf("Expected warning to mention not supported for Internal LoadBalancers, got: %s", event)
					}
					if !strings.Contains(event, annotations.CustomSubnetAnnotationKey) {
						t.Errorf("Expected warning to suggest %s annotation, got: %s", annotations.CustomSubnetAnnotationKey, event)
					}
					break
				}
			}
			if !warningFound {
				t.Errorf("Expected IPCollectionV6Error warning event, but got none")
			}
		})
	}
}

func TestEnsureInternalLoadBalancerOldForwardingRuleGetError(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		desc                string
		ipFamilies          []v1.IPFamily
		wantResourceInError string
	}{
		{
			desc:                "IPv4 forwarding rule get error",
			ipFamilies:          []v1.IPFamily{v1.IPv4Protocol},
			wantResourceInError: annotations.ForwardingRuleResource,
		},
		{
			desc:                "IPv6 forwarding rule get error",
			ipFamilies:          []v1.IPFamily{v1.IPv6Protocol},
			wantResourceInError: annotations.ForwardingRuleIPv6Resource,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			nodeNames := []string{"test-node-1"}
			svc := test.NewL4ILBDualStackService(8080, v1.ProtocolTCP, tc.ipFamilies, v1.ServiceExternalTrafficPolicyTypeCluster)
			l4 := mustSetupILBTestHandler(t, svc, nodeNames)

			mockGCE := l4.cloud.Compute().(*cloud.MockGCE)
			getErr := errors.New("transient forwarding rule get error")
			mockGCE.MockForwardingRules.GetHook = func(_ context.Context, _ *meta.Key, _ *cloud.MockForwardingRules, _ ...cloud.Option) (bool, *ga.ForwardingRule, error) {
				return true, nil, getErr
			}
			mockGCE.MockAddresses.InsertHook = func(_ context.Context, key *meta.Key, _ *ga.Address, _ *cloud.MockAddresses, _ ...cloud.Option) (bool, error) {
				t.Errorf("unexpected ReserveRegionAddress(%q) after forwarding rule Get error", key.Name)
				return false, nil
			}
			mockGCE.MockForwardingRules.InsertHook = func(_ context.Context, key *meta.Key, _ *ga.ForwardingRule, _ *cloud.MockForwardingRules, _ ...cloud.Option) (bool, error) {
				t.Errorf("unexpected CreateForwardingRule(%q) after forwarding rule Get error", key.Name)
				return false, nil
			}

			res := l4.EnsureInternalLoadBalancer(nodeNames, svc)
			if !errors.Is(res.Error, getErr) {
				t.Errorf("EnsureInternalLoadBalancer() err = %v, want %v", res.Error, getErr)
			}
			if res.GCEResourceInError != tc.wantResourceInError {
				t.Errorf("EnsureInternalLoadBalancer() GCEResourceInError = %q, want %q", res.GCEResourceInError, tc.wantResourceInError)
			}
			if res.Status != nil {
				t.Errorf("EnsureInternalLoadBalancer() Status = %v, want nil", res.Status)
			}
		})
	}
}

func TestEnsureInternalLoadBalancerDualStackIPv6GetErrorDoesNotReserveAddress(t *testing.T) {
	t.Parallel()
	nodeNames := []string{"test-node-1"}
	svc := test.NewL4ILBDualStackService(8080, v1.ProtocolTCP, []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol}, v1.ServiceExternalTrafficPolicyTypeCluster)
	l4 := mustSetupILBTestHandler(t, svc, nodeNames)

	mockGCE := l4.cloud.Compute().(*cloud.MockGCE)
	getErr := errors.New("ipv6 forwarding rule get error")
	ipv4FRName := l4.GetFRName()
	ipv6FRName := l4.getIPv6FRName()
	mockGCE.MockForwardingRules.GetHook = func(_ context.Context, key *meta.Key, _ *cloud.MockForwardingRules, _ ...cloud.Option) (bool, *ga.ForwardingRule, error) {
		if key.Name == ipv6FRName {
			return true, nil, getErr
		}
		return false, nil, nil
	}
	mockGCE.MockAddresses.InsertHook = func(_ context.Context, key *meta.Key, _ *ga.Address, _ *cloud.MockAddresses, _ ...cloud.Option) (bool, error) {
		t.Errorf("unexpected ReserveRegionAddress(%q) before forwarding rules are ensured", key.Name)
		return false, nil
	}

	res := l4.EnsureInternalLoadBalancer(nodeNames, svc)
	if !errors.Is(res.Error, getErr) {
		t.Errorf("EnsureInternalLoadBalancer() err = %v, want %v", res.Error, getErr)
	}
	if res.GCEResourceInError != annotations.ForwardingRuleIPv6Resource {
		t.Errorf("EnsureInternalLoadBalancer() GCEResourceInError = %q, want %q", res.GCEResourceInError, annotations.ForwardingRuleIPv6Resource)
	}
	if res.Status != nil {
		t.Errorf("EnsureInternalLoadBalancer() Status = %v, want nil", res.Status)
	}
	if addr, err := l4.cloud.GetRegionAddress(ipv4FRName, l4.cloud.Region()); !utils.IsNotFoundError(err) || addr != nil {
		t.Errorf("unexpected temporary IPv4 address %q after early return: addr=%v, err=%v", ipv4FRName, addr, err)
	}
}
