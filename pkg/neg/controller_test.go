/*
Copyright 2017 The Kubernetes Authors.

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

package neg

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	networkv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/network/v1"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"github.com/google/go-cmp/cmp"
	apiv1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/ingress-gce/pkg/annotations"
	negbindingv1beta1 "k8s.io/ingress-gce/pkg/apis/negbinding/v1beta1"
	svcnegv1beta1 "k8s.io/ingress-gce/pkg/apis/svcneg/v1beta1"
	"k8s.io/ingress-gce/pkg/flags"
	l4annotations "k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/neg/metrics/metricscollector"
	"k8s.io/ingress-gce/pkg/neg/syncers/labels"
	negtypes "k8s.io/ingress-gce/pkg/neg/types"
	"k8s.io/ingress-gce/pkg/negannotation"
	negbindingfake "k8s.io/ingress-gce/pkg/negbinding/client/clientset/versioned/fake"
	informernegbinding "k8s.io/ingress-gce/pkg/negbinding/client/informers/externalversions/negbinding/v1beta1"
	"k8s.io/ingress-gce/pkg/network"
	svcnegclient "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/ingress-gce/pkg/utils/common"
	"k8s.io/ingress-gce/pkg/utils/zonegetter"
	"k8s.io/klog/v2"
)

const (
	testServiceNamespace    = "test-ns"
	testServiceName         = "test-Name"
	testNamedPort           = "named-Port"
	testNamedPortWithNumber = "80"
)

var (
	defaultBackend = utils.ServicePort{
		ID: utils.ServicePortID{
			Service: types.NamespacedName{
				Name:      "default-http-backend",
				Namespace: "kube-system",
			},
			Port: networkingv1.ServiceBackendPort{Name: "http"},
		},
		Port:       80,
		TargetPort: intstr.FromInt(9376)}

	defaultBackendService = &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "kube-system",
			Name:      "default-http-backend",
		},
		Spec: v1.ServiceSpec{
			ClusterIP: "1.2.3.4",
			Type:      v1.ServiceTypeNodePort,
			Ports: []v1.ServicePort{
				{
					Name:       "http",
					Port:       80,
					TargetPort: intstr.FromInt(9376),
					NodePort:   30001,
				},
			},
		},
	}

	defaultBackendServiceWithNeg = &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "kube-system",
			Name:      "default-http-backend",
			Annotations: map[string]string{
				negannotation.NEGAnnotationKey: "{\"ingress\":true}",
			},
		},
		Spec: v1.ServiceSpec{
			ClusterIP: "1.2.3.4",
			Type:      v1.ServiceTypeNodePort,
			Ports: []v1.ServicePort{
				{
					Name:       "http",
					Port:       80,
					TargetPort: intstr.FromInt(9376),
					NodePort:   30001,
				},
			},
		},
	}

	defaultNetwork = &network.NetworkInfo{
		IsDefault:  true,
		K8sNetwork: "default",
	}
)

func TestMain(m *testing.M) {
	flags.F.GKEClusterName = gce.DefaultTestClusterValues().ClusterName
	os.Exit(m.Run())
}

func newTestControllerWithParamsAndContext(kubeClient kubernetes.Interface, testContext *negtypes.TestContext, runL4 bool, readOnlyMode bool) (*Controller, error) {
	if err := negtypes.MockContainerService(testContext.Cloud); err != nil {
		return nil, err
	}
	nodeInformer := zonegetter.FakeNodeInformer()
	zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
	zoneGetter, err := zonegetter.NewFakeZoneGetter(nodeInformer, zonegetter.FakeNodeTopologyInformer(), defaultTestSubnetURL, false)
	if err != nil {
		return nil, err
	}

	return NewController(
		kubeClient,
		testContext.SvcNegClient,
		nil,
		kubeClient,
		testContext.KubeSystemUID,
		testContext.IngressInformer,
		testContext.ServiceInformer,
		testContext.PodInformer,
		testContext.NodeInformer,
		testContext.EndpointSliceInformer,
		testContext.SvcNegInformer,
		nil,
		testContext.NetworkInformer,
		testContext.GKENetworkParamSetInformer,
		testContext.NodeTopologyInformer,
		func() bool { return true },
		testContext.L4Namer,
		defaultBackend,
		negtypes.NewAdapter(testContext.Cloud, testContext.NegMetrics),
		zoneGetter,
		testContext.NegNamer,
		testContext.ResyncPeriod,
		testContext.ResyncPeriod,
		testContext.NumGCWorkers,
		// TODO(freehan): enable readiness reflector for unit tests
		false, // enableReadinessReflector
		runL4, //runL4Controller
		false, //enableNonGcpMode
		testContext.EnableDualStackNEG,
		testContext.EnableIPv6NodeNEGEndpoints,
		labels.PodLabelPropagationConfig{},
		true,
		false,
		false,
		readOnlyMode,
		true,  // enableNEGsForIngress
		false, // enableNEGBinding
		false, // includeDrainNodesL4Local
		make(<-chan struct{}),
		klog.TODO(),
		testContext.NegMetrics,
		metricscollector.FakeSyncerMetrics(),
	)
}

func newTestController(kubeClient kubernetes.Interface) (*Controller, error) {
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	return newTestControllerWithParamsAndContext(kubeClient, testContext, false, false)
}

func newTestReadOnlyController(kubeClient kubernetes.Interface) (*Controller, error) {
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	return newTestControllerWithParamsAndContext(kubeClient, testContext, false, true)
}

func TestIsHealthy(t *testing.T) {
	kubeClient := fake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	testCases := []struct {
		enableEndpointSlices bool
		desc                 string
	}{
		{
			enableEndpointSlices: true,
			desc:                 "Controller with endpoint slices enabled",
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			controller, err := newTestControllerWithParamsAndContext(kubeClient, testContext, false, false)
			if err != nil {
				t.Fatalf("failed to create test controller %s", err)
			}
			defer controller.stop()

			err = controller.IsHealthy()
			if err != nil {
				t.Errorf("Expect controller to be healthy initially: %v", err)
			}

			timestamp := time.Now().Add(-61 * time.Minute)
			controller.syncTracker.Set(timestamp)
			err = controller.IsHealthy()
			if err == nil {
				t.Errorf("Expect controller to NOT be healthy")
			}

			controller.syncTracker.Track()
			err = controller.IsHealthy()
			if err != nil {
				t.Errorf("Expect controller to be healthy: %v", err)
			}
		})
	}
}

func TestNewNonNEGService(t *testing.T) {
	t.Parallel()

	controller, err := newTestController(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	defer controller.stop()
	controller.serviceLister.Add(newTestService(controller, false, []int32{}))
	controller.ingressLister.Add(newTestIngress(testServiceName))
	err = controller.processService(utils.ServiceKeyFunc(testServiceNamespace, testServiceName))
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}

	validateSyncers(t, controller, 0, true)
}

func TestNewNEGService(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		exposedPorts   []int32
		ingress        bool
		expectNegPorts []int32
		readOnlyMode   bool
		desc           string
	}{
		{
			[]int32{80, 443, 8081, 8080},
			true,
			[]int32{80, 443, 8081, 8080},
			false,
			"With ingress, 3 ports same as in ingress, 1 new port",
		},
		{
			[]int32{80, 443, 8081, 8080, 1234, 5678},
			true,
			[]int32{80, 443, 8081, 8080, 1234, 5678},
			false,
			"With ingress, 3 ports same as ingress and 3 new ports",
		},
		{
			[]int32{80, 1234, 5678},
			true,
			[]int32{80, 443, 8081, 1234, 5678},
			false,
			"With ingress, 1 port same as ingress and 2 new ports",
		},
		{
			[]int32{},
			true,
			[]int32{80, 443, 8081},
			false,
			"With ingress, no additional ports",
		},
		{
			[]int32{80, 443, 8081, 8080},
			false,
			[]int32{80, 443, 8081, 8080},
			false,
			"No ingress, 4 ports",
		},
		{
			[]int32{80},
			false,
			[]int32{80},
			false,
			"No ingress, 1 port",
		},
		{
			[]int32{},
			false,
			[]int32{},
			false,
			"No ingress, no ports",
		},
		{
			[]int32{80, 443, 8081, 8080},
			true,
			[]int32{},
			true,
			"[ReadOnly] With ingress, 3 ports same as in ingress, 1 new port",
		},
		{
			[]int32{80, 443, 8081, 8080, 1234, 5678},
			true,
			[]int32{},
			true,
			"[ReadOnly] With ingress, 3 ports same as ingress and 3 new ports",
		},
		{
			[]int32{80, 1234, 5678},
			true,
			[]int32{},
			true,
			"[ReadOnly] With ingress, 1 port same as ingress and 2 new ports",
		},
		{
			[]int32{},
			true,
			[]int32{},
			true,
			"[ReadOnly] With ingress, no additional ports",
		},
		{
			[]int32{80, 443, 8081, 8080},
			false,
			[]int32{},
			true,
			"[ReadOnly] No ingress, 4 ports",
		},
		{
			[]int32{80},
			false,
			[]int32{},
			true,
			"[ReadOnly] No ingress, 1 port",
		},
		{
			[]int32{},
			false,
			[]int32{},
			true,
			"[ReadOnly] No ingress, no ports",
		},
	}

	testIngressPorts := sets.NewString([]string{"80", "443", "8081"}...)

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			controller, err := newTestController(fake.NewSimpleClientset())
			if tc.readOnlyMode {
				controller, err = newTestReadOnlyController(fake.NewSimpleClientset())
			}
			if err != nil {
				t.Fatalf("failed to create test controller %s", err)
			}
			defer controller.stop()
			svcKey := utils.ServiceKeyFunc(testServiceNamespace, testServiceName)
			testService := newTestService(controller, tc.ingress, tc.exposedPorts)
			controller.serviceLister.Add(testService)

			if tc.ingress {
				controller.ingressLister.Add(newTestIngress(testServiceName))
			}

			err = controller.processService(svcKey)
			if err != nil {
				t.Fatalf("Failed to process service: %v", err)
			}

			expectedSyncers := len(tc.exposedPorts)
			if tc.ingress {
				svcPorts := sets.NewString()
				for _, port := range tc.exposedPorts {
					svcPorts.Insert(fmt.Sprintf("%v", port))
				}
				expectedSyncers = len(svcPorts.Union(testIngressPorts))
			}

			if tc.readOnlyMode {
				expectedSyncers = 0
			}

			validateSyncers(t, controller, expectedSyncers, false)
			svcClient := controller.client.CoreV1().Services(testServiceNamespace)
			svc, err := svcClient.Get(context.TODO(), testServiceName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Service was not created successfully, err: %v", err)
			}

			if tc.readOnlyMode {
				if diff := cmp.Diff(testService, svc); diff != "" {
					t.Fatalf("Service was modified by the controller when readOnlyMode was enabled. Diff (-old +new):\n%s", diff)
				}
			} else {
				validateServiceStateAnnotation(t, svc, tc.expectNegPorts, controller.namer)
			}
		})
	}
}

func TestEnableNEGServiceWithIngress(t *testing.T) {
	t.Parallel()

	controller, err := newTestController(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	defer controller.stop()
	controller.serviceLister.Add(newTestService(controller, false, []int32{}))
	controller.ingressLister.Add(newTestIngress(testServiceName))
	svcClient := controller.client.CoreV1().Services(testServiceNamespace)
	svcKey := utils.ServiceKeyFunc(testServiceNamespace, testServiceName)
	err = controller.processService(svcKey)
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}
	validateSyncers(t, controller, 0, true)
	svc, err := svcClient.Get(context.TODO(), testServiceName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Service was not created.(*apiv1.Service) successfully, err: %v", err)
	}

	controller.serviceLister.Update(newTestService(controller, true, []int32{}))
	err = controller.processService(svcKey)
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}
	validateSyncers(t, controller, 3, false)
	svc, err = svcClient.Get(context.TODO(), testServiceName, metav1.GetOptions{})
	svcPorts := []int32{80, 8081, 443}
	if err != nil {
		t.Fatalf("Service was not created successfully, err: %v", err)
	}
	validateServiceStateAnnotation(t, svc, svcPorts, controller.namer)
}

// TestEnableNEGSeviceWithL4ILB tests L4 ILB service with NEGs enabled.
// Also verifies that modifying the TrafficPolicy on the service will
// take effect.
func TestEnableNEGServiceWithL4ILB(t *testing.T) {
	kubeClient := fake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	controller, err := newTestControllerWithParamsAndContext(kubeClient, testContext, true, false)
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	manager := controller.manager.(*syncerManager)
	// L4 ILB NEGs will be created in zones with ready and unready nodes. Zones with upgrading nodes will be skipped.
	expectZones := []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3}
	defer controller.stop()
	var prevSyncerKey, updatedSyncerKey negtypes.NegSyncerKey
	t.Logf("Creating L4 ILB service with ExternalTrafficPolicy:Cluster")
	controller.serviceLister.Add(newTestILBService(controller, false, 80))
	svcClient := controller.client.CoreV1().Services(testServiceNamespace)
	svcKey := utils.ServiceKeyFunc(testServiceNamespace, testServiceName)
	err = controller.processService(svcKey)
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}
	svc, err := svcClient.Get(context.TODO(), testServiceName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Service was not created.(*apiv1.Service) successfully, err: %v", err)
	}
	// No syncers created yet, because the service does not have the v2 finalizer.
	validateSyncers(t, controller, 0, true)
	svc.Finalizers = []string{gce.ILBFinalizerV2}
	if svc, err = controller.client.CoreV1().Services(svc.Namespace).Update(context.TODO(), svc, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Failed to update test L4 ILB service with V2 finalizer: %v", err)
	}
	if err = controller.serviceLister.Update(svc); err != nil {
		t.Fatalf("Failed to update service lister: %v", err)
	}
	if err = controller.processService(svcKey); err != nil {
		t.Fatalf("Failed to process updated L4 ILB service with finalizer: %v", err)
	}
	// GET the service with the latest annotations.
	svc, err = svcClient.Get(context.TODO(), testServiceName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Service was not created.(*apiv1.Service) successfully, err: %v", err)
	}
	expectedPortInfoMap := negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, false, "", defaultNetwork, negtypes.L4InternalLB)
	// There will be only one entry in the map
	for key, val := range expectedPortInfoMap {
		prevSyncerKey = manager.getSyncerKey(testServiceNamespace, testServiceName, key, val)
	}
	ValidateSyncerByKey(t, controller, 1, prevSyncerKey, false)
	validateSyncerManagerWithPortInfoMap(t, controller, testServiceNamespace, testServiceName, expectedPortInfoMap)
	validateServiceAnnotationWithPortInfoMap(t, svc, expectedPortInfoMap, expectZones)
	// Now Update the service to change the TrafficPolicy
	t.Logf("Updating L4 ILB service from ExternalTrafficPolicy:Cluster to Local")
	svc.Spec.ExternalTrafficPolicy = apiv1.ServiceExternalTrafficPolicyTypeLocal
	if svc, err = controller.client.CoreV1().Services(svc.Namespace).Update(context.TODO(), svc, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Failed to update test L4 ILB service with Local trafficPolicy: %v", err)
	}
	if err = controller.serviceLister.Update(svc); err != nil {
		t.Fatalf("Failed to update service lister: %v", err)
	}
	rebuildSvcNegCache(t, manager, manager.svcNegClient, testServiceNamespace)
	if err = controller.processService(svcKey); err != nil {
		t.Fatalf("Failed to process updated L4 ILB service: %v", err)
	}
	expectedPortInfoMap = negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, true, "", defaultNetwork, negtypes.L4InternalLB)
	// There will be only one entry in the map
	for key, val := range expectedPortInfoMap {
		updatedSyncerKey = manager.getSyncerKey(testServiceNamespace, testServiceName, key, val)
	}
	// there should only be 2 syncers - one stopped and one running.
	ValidateSyncerByKey(t, controller, 2, updatedSyncerKey, false)
	ValidateSyncerByKey(t, controller, 2, prevSyncerKey, true)
	time.Sleep(1 * time.Second)
	controller.manager.(*syncerManager).GC()
	// check the port info map after all stale syncers have been deleted.
	validateSyncerManagerWithPortInfoMap(t, controller, testServiceNamespace, testServiceName, expectedPortInfoMap)
	validateServiceAnnotationWithPortInfoMap(t, svc, expectedPortInfoMap, expectZones)
}

func TestEnqueueNodeWithILBSubsetting(t *testing.T) {
	kubeClient := fake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	controller, err := newTestControllerWithParamsAndContext(kubeClient, testContext, true, false)
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	stopChan := make(chan struct{}, 1)
	// start the informer directly, without starting the entire controller.
	go testContext.NodeInformer.Run(stopChan)
	defer func() {
		close(stopChan)
		controller.stop()
	}()
	ctx := context.Background()
	nodeClient := controller.client.CoreV1().Nodes()
	node, err := nodeClient.Create(ctx, newTestNode("node1", true), metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Failed to create test node, error - %v", err)
	}
	nodeKey, err := cache.DeletionHandlingMetaNamespaceKeyFunc(node)
	if err != nil {
		t.Fatalf("Failed to create node key for test node %v, error - %v", node, err)
	}
	// sleep for the Informer store to pick this up.
	time.Sleep(5 * time.Second)
	if list := testContext.NodeInformer.GetIndexer().List(); len(list) != 1 {
		t.Errorf("Got nodes list - %v of size %d, want 1 element", list, len(list))
	}
	t.Logf("Checking for enqueue of node create event")
	ensureNodeEnqueue(t, nodeKey, controller)
	//mimic node moving to ready status.
	node.Spec.Unschedulable = false
	node.Status.Conditions = []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}}
	if _, err = nodeClient.Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Failed to update test node, error - %v", err)
	}
	t.Logf("Checking for enqueue of node update event")
	ensureNodeEnqueue(t, nodeKey, controller)
}

func TestEnqueueNodeWhenProviderIDPopulated(t *testing.T) {
	kubeClient := fake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	controller, err := newTestControllerWithParamsAndContext(kubeClient, testContext, true, false)
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	stopChan := make(chan struct{}, 1)
	// start the informer directly, without starting the entire controller.
	go testContext.NodeInformer.Run(stopChan)
	defer func() {
		close(stopChan)
		controller.stop()
	}()
	ctx := context.Background()
	nodeClient := controller.client.CoreV1().Nodes()

	// Add a node without providerID
	node, err := nodeClient.Create(ctx,
		&apiv1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-node",
			},
		}, metav1.CreateOptions{},
	)
	if err != nil {
		t.Fatalf("Failed to create test node, error - %v", err)
	}
	nodeKey, err := cache.DeletionHandlingMetaNamespaceKeyFunc(node)
	if err != nil {
		t.Fatalf("Failed to create node key for test node %v, error - %v", node, err)
	}
	// sleep for the Informer store to pick this up.
	time.Sleep(1 * time.Second)
	if list := testContext.NodeInformer.GetIndexer().List(); len(list) != 1 {
		t.Errorf("Got nodes list - %v of size %d, want 1 element", list, len(list))
	}
	t.Logf("Checking for enqueue of node create event")
	ensureNodeEnqueue(t, nodeKey, controller)

	// Update the node with providerID
	node.Spec.ProviderID = "gce://foo-project/zone1/test-node"
	if _, err = nodeClient.Update(ctx, node, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Failed to update test node, error - %v", err)
	}

	t.Logf("Checking for enqueue of node update event")
	ensureNodeEnqueue(t, nodeKey, controller)
}

// TestEnableNEGServiceWithILBIngress tests ILB service with NEG enabled
func TestEnableNEGServiceWithILBIngress(t *testing.T) {
	t.Parallel()

	controller, err := newTestController(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	defer controller.stop()
	controller.serviceLister.Add(newTestService(controller, false, []int32{}))
	ing := newTestIngress("ilb-ingress")
	ing.Annotations = map[string]string{annotations.IngressClassKey: annotations.GceL7ILBIngressClass}

	controller.ingressLister.Add(ing)
	svcClient := controller.client.CoreV1().Services(testServiceNamespace)
	svcKey := utils.ServiceKeyFunc(testServiceNamespace, testServiceName)
	err = controller.processService(svcKey)
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}
	validateSyncers(t, controller, 0, true)
	svc, err := svcClient.Get(context.TODO(), testServiceName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Service was not created.(*apiv1.Service) successfully, err: %v", err)
	}

	controller.serviceLister.Update(newTestService(controller, true, []int32{}))
	err = controller.processService(svcKey)
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}
	validateSyncers(t, controller, 3, false)
	svc, err = svcClient.Get(context.TODO(), testServiceName, metav1.GetOptions{})
	svcPorts := []int32{80, 8081, 443}
	if err != nil {
		t.Fatalf("Service was not created successfully, err: %v", err)
	}
	validateServiceStateAnnotation(t, svc, svcPorts, controller.namer)
}

func TestDisableNEGServiceWithIngress(t *testing.T) {
	t.Parallel()

	controller, err := newTestController(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	defer controller.stop()
	controller.serviceLister.Add(newTestService(controller, true, []int32{}))
	controller.ingressLister.Add(newTestIngress(testServiceName))
	err = controller.processService(utils.ServiceKeyFunc(testServiceNamespace, testServiceName))
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}
	validateSyncers(t, controller, 3, false)

	controller.serviceLister.Update(newTestService(controller, false, []int32{}))
	err = controller.processService(utils.ServiceKeyFunc(testServiceNamespace, testServiceName))
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}
	validateSyncers(t, controller, 3, true)
}

func TestGatherPortMappingUsedByIngress(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		ings   []networkingv1.Ingress
		expect []int32
		desc   string
	}{
		{
			[]networkingv1.Ingress{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testServiceName,
					Namespace: testServiceNamespace,
				},
				Spec: networkingv1.IngressSpec{
					DefaultBackend: &networkingv1.IngressBackend{
						Service: &networkingv1.IngressServiceBackend{
							Name: "nonExists",
							Port: networkingv1.ServiceBackendPort{
								Name: testNamedPort,
							},
						},
					},
				},
			}},
			[]int32{},
			"no match",
		},
		{
			[]networkingv1.Ingress{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testServiceName,
					Namespace: testServiceNamespace,
				},
				Spec: networkingv1.IngressSpec{
					DefaultBackend: &networkingv1.IngressBackend{
						Service: &networkingv1.IngressServiceBackend{
							Name: testServiceName,
							Port: networkingv1.ServiceBackendPort{
								Name: "NonExisted",
							},
						},
					},
				},
			}},
			[]int32{},
			"ingress spec point to non-existed service port",
		},
		{
			[]networkingv1.Ingress{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testServiceName,
					Namespace: testServiceNamespace,
				},
				Spec: networkingv1.IngressSpec{
					Rules: []networkingv1.IngressRule{
						{
							IngressRuleValue: networkingv1.IngressRuleValue{
								HTTP: &networkingv1.HTTPIngressRuleValue{
									Paths: []networkingv1.HTTPIngressPath{
										{
											Path: "/path1",
											Backend: networkingv1.IngressBackend{
												Service: &networkingv1.IngressServiceBackend{
													Name: testServiceName,
													Port: networkingv1.ServiceBackendPort{
														Number: 80,
													},
												},
											},
										},
										{
											Path: "/path2",
											Backend: networkingv1.IngressBackend{
												Service: &networkingv1.IngressServiceBackend{
													Name: "nonExisted",
													Port: networkingv1.ServiceBackendPort{
														Number: 443,
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			}},
			[]int32{80},
			"ingress point to multiple services",
		},
		{
			[]networkingv1.Ingress{*newTestIngress(testServiceName), *newTestIngress(testServiceName)},
			[]int32{80, 443, 8081},
			"two ingresses with multiple different references to service",
		},
		{
			[]networkingv1.Ingress{*newTestIngress(testServiceName)},
			[]int32{80, 443, 8081},
			"one ingress with multiple different references to service",
		},
		{
			[]networkingv1.Ingress{{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testServiceName,
					Namespace: testServiceNamespace,
				},
				Spec: networkingv1.IngressSpec{
					Rules: []networkingv1.IngressRule{
						{
							IngressRuleValue: networkingv1.IngressRuleValue{
								HTTP: &networkingv1.HTTPIngressRuleValue{
									Paths: []networkingv1.HTTPIngressPath{
										{
											Path: "/path1",
											Backend: networkingv1.IngressBackend{
												Service: &networkingv1.IngressServiceBackend{

													Name: testServiceName,
													Port: networkingv1.ServiceBackendPort{
														Name: testNamedPortWithNumber,
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			}},
			[]int32{8881},
			"ingress reference service with service port name with number",
		},
	}

	for _, tc := range testCases {
		controller, err := newTestController(fake.NewSimpleClientset())
		if err != nil {
			t.Fatalf("failed to create test controller %s", err)
		}
		defer controller.stop()
		portTupleSet := gatherPortMappingUsedByIngress(tc.ings, newTestService(controller, true, []int32{}), klog.TODO())
		if len(portTupleSet) != len(tc.expect) {
			t.Errorf("For test case %q, expect %d ports, but got %d.", tc.desc, len(tc.expect), len(portTupleSet))
		}

		for _, exp := range tc.expect {
			found := false
			for tuple := range portTupleSet {
				if tuple.Port == exp {
					found = true
					if !reflect.DeepEqual(getTestSvcPortTuple(exp), tuple) {
						t.Errorf("For test case %q, expect tuple %v, but got %v", tc.desc, getTestSvcPortTuple(exp), tuple)
					}
				}
			}
			if !found {
				t.Errorf("For test case %q, expect ports to include %v.", tc.desc, exp)
			}
		}
	}
}

func TestSyncNegAnnotation(t *testing.T) {
	t.Parallel()
	// TODO: test that c.serviceLister.Update is called whenever the annotation
	// is changed. When there is no change, Update should not be called.
	controller, err := newTestController(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	defer controller.stop()
	svcClient := controller.client.CoreV1().Services(testServiceNamespace)
	svc := newTestService(controller, false, []int32{})
	namespace := testServiceNamespace
	name := testServiceName
	namer := controller.namer
	testCases := []struct {
		desc            string
		previousPortMap negtypes.PortInfoMap
		portMap         negtypes.PortInfoMap
	}{
		{
			desc:    "apply new annotation with no previous annotation",
			portMap: negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 80, TargetPort: "named_port"}, negtypes.SvcPortTuple{Port: 443, TargetPort: "other_port"}), namer, false, nil, defaultNetwork),
		},
		{
			desc:            "same annotation applied twice",
			previousPortMap: negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 80, TargetPort: "named_port"}, negtypes.SvcPortTuple{Port: 4040, TargetPort: "other_port"}), namer, false, nil, defaultNetwork),
			portMap:         negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 80, TargetPort: "named_port"}, negtypes.SvcPortTuple{Port: 4040, TargetPort: "other_port"}), namer, false, nil, defaultNetwork),
		},
		{
			desc:            "apply new annotation and override previous annotation",
			previousPortMap: negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 80, TargetPort: "named_port"}, negtypes.SvcPortTuple{Port: 4040, TargetPort: "other_port"}), namer, false, nil, defaultNetwork),
			portMap:         negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 3000, TargetPort: "6000"}, negtypes.SvcPortTuple{Port: 4000, TargetPort: "8000"}), namer, false, nil, defaultNetwork),
		},
		{
			desc:            "remove previous annotation",
			previousPortMap: negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 80, TargetPort: "named_port"}, negtypes.SvcPortTuple{Port: 4040, TargetPort: "other_port"}), namer, false, nil, defaultNetwork),
		},
		{
			desc: "remove annotation with no previous annotation",
		},
		{
			desc:            "readiness gate makes no difference 1",
			previousPortMap: negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 80, TargetPort: "named_port"}, negtypes.SvcPortTuple{Port: 4040, TargetPort: "other_port"}), namer, false, nil, defaultNetwork),
			portMap:         negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 3000, TargetPort: "6000"}, negtypes.SvcPortTuple{Port: 4000, TargetPort: "8000"}), namer, true, nil, defaultNetwork),
		},
		{
			desc:            "readiness gate makes no difference 2",
			previousPortMap: negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 80, TargetPort: "named_port"}, negtypes.SvcPortTuple{Port: 4040, TargetPort: "other_port"}), namer, true, nil, defaultNetwork),
			portMap:         negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 80, TargetPort: "named_port"}, negtypes.SvcPortTuple{Port: 4040, TargetPort: "other_port"}), namer, false, nil, defaultNetwork),
		},
		{
			desc:            "no difference with port name",
			previousPortMap: negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 80, TargetPort: "named_port"}, negtypes.SvcPortTuple{Port: 4040, TargetPort: "other_port"}), namer, true, nil, defaultNetwork),
			portMap:         negtypes.NewPortInfoMap(namespace, name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 80, Name: "foo", TargetPort: "named_port"}, negtypes.SvcPortTuple{Port: 4040, Name: "bar", TargetPort: "other_port"}), namer, false, nil, defaultNetwork),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			controller.serviceLister.Add(svc)
			controller.syncNegStatusAnnotation(namespace, name, tc.previousPortMap)
			svc, _ := svcClient.Get(context.TODO(), name, metav1.GetOptions{})

			var oldSvcPorts []int32
			for port := range tc.previousPortMap {
				oldSvcPorts = append(oldSvcPorts, port.ServicePort)
			}
			validateServiceStateAnnotation(t, svc, oldSvcPorts, controller.namer)

			// Mimic any Update calls to the API Server by manually updating the
			// informer cache.
			controller.serviceLister.Update(svc)

			controller.syncNegStatusAnnotation(namespace, name, tc.portMap)
			svc, _ = svcClient.Get(context.TODO(), name, metav1.GetOptions{})

			var svcPorts []int32
			for port := range tc.portMap {
				svcPorts = append(svcPorts, port.ServicePort)
			}
			validateServiceStateAnnotation(t, svc, svcPorts, controller.namer)

			// Reset state of controller for the next test run.
			controller.serviceLister.Delete(svc)
		})
	}
}

func TestDefaultBackendServicePortInfoMapForL7ILB(t *testing.T) {
	// Not using t.Parallel() since we are sharing the controller
	controller, err := newTestController(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	defer controller.stop()
	newTestService(controller, false, []int32{})

	testCases := []struct {
		desc    string
		ingName string
		// forIlb sets the annotation for Ilb
		forIlb bool
		// defaultOverride sets backend to nil
		defaultOverride                  bool
		defaultBackendServiceServicePort utils.ServicePort
		want                             negtypes.PortInfoMap
	}{
		{
			desc:            "ingress with backend",
			ingName:         "ingress-name-1",
			forIlb:          false,
			defaultOverride: false,
			want:            negtypes.PortInfoMap{},
		},
		{
			desc:                             "ingress without backend",
			ingName:                          "ingress-name-2",
			forIlb:                           false,
			defaultOverride:                  true,
			defaultBackendServiceServicePort: defaultBackend,
			want:                             negtypes.PortInfoMap{},
		},
		{
			desc:            "ingress with backend with ILB",
			ingName:         "ingress-name-3",
			forIlb:          true,
			defaultOverride: false,
			want:            negtypes.PortInfoMap{},
		},
		{
			desc:                             "ingress without backend with ILB",
			ingName:                          "ingress-name-4",
			forIlb:                           true,
			defaultOverride:                  true,
			defaultBackendServiceServicePort: defaultBackend,
			want:                             negtypes.NewPortInfoMap(defaultBackend.ID.Service.Namespace, defaultBackend.ID.Service.Name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Name: "http", Port: 80, TargetPort: defaultBackend.TargetPort.String()}), controller.namer, false, nil, defaultNetwork),
		},
		{
			desc:            "User default backend with different port",
			ingName:         "ingress-name-5",
			forIlb:          true,
			defaultOverride: true,
			defaultBackendServiceServicePort: utils.ServicePort{
				ID: utils.ServicePortID{
					Service: types.NamespacedName{
						Namespace: testServiceNamespace, Name: "newDefaultBackend",
					},
					// Default Backend Service Port is always referenced by name
					Port: networkingv1.ServiceBackendPort{Name: "80"},
				},
				Port:       80,
				TargetPort: intstr.FromInt(8888),
			},
			want: negtypes.NewPortInfoMap(testServiceNamespace, "newDefaultBackend", negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Name: "80", Port: 80, TargetPort: "8888"}), controller.namer, false, nil, defaultNetwork),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			ing := newTestIngress(tc.ingName)

			if tc.forIlb {
				ing.Annotations = map[string]string{annotations.IngressClassKey: annotations.GceL7ILBIngressClass}
			}

			if tc.defaultOverride {
				// Override backend service
				controller.defaultBackendService = tc.defaultBackendServiceServicePort
				ing.Spec.DefaultBackend = nil
			}

			newIng, err := controller.client.NetworkingV1().Ingresses(testServiceNamespace).Create(context.TODO(), ing, metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}

			// Add to cache directly since the cache doesn't get updated
			if err := controller.ingressLister.Add(newIng); err != nil {
				t.Fatal(err)
			}
			result := make(negtypes.PortInfoMap)
			controller.mergeDefaultBackendServicePortInfoMap(controller.defaultBackendService.ID.Service.String(), defaultBackendService, result, defaultNetwork)
			if !reflect.DeepEqual(tc.want, result) {
				t.Fatalf("got %+v, want %+v", result, tc.want)
			}
		})
	}
}

func TestDefaultBackendServicePortInfoMapForL7RXLB(t *testing.T) {
	// Not using t.Parallel() since we are sharing the controller
	controller, err := newTestController(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	controller.enableIngressRegionalExternal = true
	defer controller.stop()
	newTestService(controller, false, []int32{})

	testCases := []struct {
		desc    string
		ingName string
		// forXLBRegional sets the annotation for RXLB
		forXLBRegional bool
		// defaultOverride sets backend to nil
		defaultOverride                  bool
		defaultBackendServiceServicePort utils.ServicePort
		want                             negtypes.PortInfoMap
	}{
		{
			desc:            "ingress with backend",
			ingName:         "ingress-name-1",
			forXLBRegional:  false,
			defaultOverride: false,
			want:            negtypes.PortInfoMap{},
		},
		{
			desc:                             "ingress without backend",
			ingName:                          "ingress-name-2",
			forXLBRegional:                   false,
			defaultOverride:                  true,
			defaultBackendServiceServicePort: defaultBackend,
			want:                             negtypes.PortInfoMap{},
		},
		{
			desc:            "ingress with backend with RXLB",
			ingName:         "ingress-name-3",
			forXLBRegional:  true,
			defaultOverride: false,
			want:            negtypes.PortInfoMap{},
		},
		{
			desc:                             "ingress without backend with RXLB",
			ingName:                          "ingress-name-4",
			forXLBRegional:                   true,
			defaultOverride:                  true,
			defaultBackendServiceServicePort: defaultBackend,
			want:                             negtypes.NewPortInfoMap(defaultBackend.ID.Service.Namespace, defaultBackend.ID.Service.Name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Name: "http", Port: 80, TargetPort: defaultBackend.TargetPort.String()}), controller.namer, false, nil, defaultNetwork),
		},
		{
			desc:            "User default backend with different port",
			ingName:         "ingress-name-5",
			forXLBRegional:  true,
			defaultOverride: true,
			defaultBackendServiceServicePort: utils.ServicePort{
				ID: utils.ServicePortID{
					Service: types.NamespacedName{
						Namespace: testServiceNamespace, Name: "newDefaultBackend",
					},
					// Default Backend Service Port is always referenced by name
					Port: networkingv1.ServiceBackendPort{Name: "80"},
				},
				Port:       80,
				TargetPort: intstr.FromInt(8888),
			},
			want: negtypes.NewPortInfoMap(testServiceNamespace, "newDefaultBackend", negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Name: "80", Port: 80, TargetPort: "8888"}), controller.namer, false, nil, defaultNetwork),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			ing := newTestIngress(tc.ingName)

			if tc.forXLBRegional {
				ing.Annotations = map[string]string{annotations.IngressClassKey: annotations.GceL7XLBRegionalIngressClass}
			}

			if tc.defaultOverride {
				// Override backend service
				controller.defaultBackendService = tc.defaultBackendServiceServicePort
				ing.Spec.DefaultBackend = nil
			}

			newIng, err := controller.client.NetworkingV1().Ingresses(testServiceNamespace).Create(context.TODO(), ing, metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}

			// Add to cache directly since the cache doesn't get updated
			if err := controller.ingressLister.Add(newIng); err != nil {
				t.Fatal(err)
			}
			result := make(negtypes.PortInfoMap)
			err = controller.mergeDefaultBackendServicePortInfoMap(controller.defaultBackendService.ID.Service.String(), defaultBackendService, result, defaultNetwork)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(tc.want, result) {
				t.Fatalf("got %+v, want %+v", result, tc.want)
			}
		})
	}
}

func TestMergeDefaultBackendServicePortInfoMap(t *testing.T) {
	defaultBackendServiceKey := defaultBackend.ID.Service.String()

	for _, tc := range []struct {
		desc                          string
		getIngress                    func() *networkingv1.Ingress
		defaultService                *v1.Service
		enableIngressRegionalExternal bool
		expectNeg                     bool
	}{
		{
			desc:           "no ingress",
			getIngress:     func() *networkingv1.Ingress { return nil },
			defaultService: defaultBackendService,
			expectNeg:      false,
		},
		{
			desc:           "no ingress and default backend service has NEG annotation",
			getIngress:     func() *networkingv1.Ingress { return nil },
			defaultService: defaultBackendServiceWithNeg,
			expectNeg:      false,
		},
		{
			desc: "ing1 has backend and default backend service does not have NEG annotation",
			getIngress: func() *networkingv1.Ingress {
				ing := newTestIngress("ing1")
				ing.Spec.DefaultBackend = &networkingv1.IngressBackend{
					Service: &networkingv1.IngressServiceBackend{
						Name: "svc1",
					},
				}
				return ing
			},
			defaultService: defaultBackendService,
			expectNeg:      false,
		},
		{
			desc:           "ing1 has backend and default backend service has NEG annotation",
			getIngress:     func() *networkingv1.Ingress { return nil },
			defaultService: defaultBackendServiceWithNeg,
			expectNeg:      false,
		},
		{
			desc: "ing2 does not have backend and default backend service does not have NEG annotation",
			getIngress: func() *networkingv1.Ingress {
				ing := newTestIngress("ing2")
				ing.Spec.DefaultBackend = nil
				return ing
			},
			defaultService: defaultBackendService,
			expectNeg:      false,
		},
		{
			desc: "ing2 does not have backend and default backend service has NEG annotation",
			getIngress: func() *networkingv1.Ingress {
				ing := newTestIngress("ing2")
				ing.Spec.DefaultBackend = nil
				return ing
			},
			defaultService: defaultBackendServiceWithNeg,
			expectNeg:      true,
		},
		{
			desc: "ing3 is L7 ILB, has backend and default backend service does not have NEG annotation",
			getIngress: func() *networkingv1.Ingress {
				ing := newTestIngress("ing3")
				ing.Annotations = map[string]string{annotations.IngressClassKey: annotations.GceL7ILBIngressClass}
				return ing
			},
			defaultService: defaultBackendService,
			expectNeg:      false,
		},
		{
			desc: "ing31 is L7 Regional XLB, has backend and default backend service does not have NEG annotation",
			getIngress: func() *networkingv1.Ingress {
				ing := newTestIngress("ing31")
				ing.Annotations = map[string]string{annotations.IngressClassKey: annotations.GceL7XLBRegionalIngressClass}
				return ing
			},
			defaultService: defaultBackendService,
			expectNeg:      false,
		},
		{
			desc: "L7ILB is enabled, ing4 is L7 ILB, does not has backend and default backend service does not have NEG annotation",
			getIngress: func() *networkingv1.Ingress {
				ing := newTestIngress("ing4")
				ing.Annotations = map[string]string{annotations.IngressClassKey: annotations.GceL7ILBIngressClass}
				ing.Spec.DefaultBackend = nil
				return ing
			},
			defaultService: defaultBackendService,
			expectNeg:      true,
		},
		{
			desc: "L7 Regional XLB is disabled, ing41 is L7 Regional XLB, does not has backend and default backend service does not have NEG annotation",
			getIngress: func() *networkingv1.Ingress {
				ing := newTestIngress("ing41")
				ing.Annotations = map[string]string{annotations.IngressClassKey: annotations.GceL7XLBRegionalIngressClass}
				ing.Spec.DefaultBackend = nil
				return ing
			},
			defaultService:                defaultBackendService,
			enableIngressRegionalExternal: false,
			expectNeg:                     false,
		},
		{
			desc: "L7 Regional XLB is enabled, ing42 is L7 Regional XLB, does not has backend and default backend service does not have NEG annotation",
			getIngress: func() *networkingv1.Ingress {
				ing := newTestIngress("ing42")
				ing.Annotations = map[string]string{annotations.IngressClassKey: annotations.GceL7XLBRegionalIngressClass}
				ing.Spec.DefaultBackend = nil
				return ing
			},
			defaultService:                defaultBackendService,
			enableIngressRegionalExternal: true,
			expectNeg:                     true,
		},
	} {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			controller, err := newTestController(fake.NewSimpleClientset())
			if err != nil {
				t.Fatalf("failed to create test controller %s", err)
			}
			controller.enableIngressRegionalExternal = tc.enableIngressRegionalExternal
			controller.defaultBackendService = defaultBackend
			newTestService(controller, false, []int32{})

			ing := tc.getIngress()
			if ing != nil {
				if err := controller.ingressLister.Add(ing); err != nil {
					t.Fatal(err)
				}
			}

			portMap := make(negtypes.PortInfoMap)
			if err := controller.mergeDefaultBackendServicePortInfoMap(defaultBackendServiceKey, tc.defaultService, portMap, defaultNetwork); err != nil {
				t.Errorf("for test case %q, expect err == nil; but got %v", tc.desc, err)
			}

			if tc.expectNeg {
				expectPortMap := negtypes.NewPortInfoMap(defaultBackend.ID.Service.Namespace, defaultBackend.ID.Service.Name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Name: "http", Port: 80, TargetPort: defaultBackend.TargetPort.String()}), controller.namer, false, nil, defaultNetwork)
				if !reflect.DeepEqual(portMap, expectPortMap) {
					t.Errorf("for test case %q, expect port map == \n%+v, but got \n%+v", tc.desc, expectPortMap, portMap)
				}
			} else {
				expectEmptyPortmap := make(negtypes.PortInfoMap)
				if !reflect.DeepEqual(portMap, expectEmptyPortmap) {
					t.Errorf("for test case %q, expect port map == %v, but got %v", tc.desc, expectEmptyPortmap, portMap)
				}
			}
		})
	}
}

func TestMergeVmIpNEGsPortInfo(t *testing.T) {
	oldEnableL4StandaloneNEGs := flags.F.EnableL4StandaloneNEGs

	flags.F.EnableL4StandaloneNEGs = true
	defer func() {
		flags.F.EnableL4StandaloneNEGs = oldEnableL4StandaloneNEGs
	}()

	controller, err := newTestController(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	secondaryNetwork := &network.NetworkInfo{
		IsDefault:  false,
		K8sNetwork: "secondaryNetwork",
	}
	serviceILBWithFinalizer := newTestILBService(controller, false, 80)
	serviceILBWithFinalizer.Finalizers = append(serviceILBWithFinalizer.Finalizers, common.ILBFinalizerV2)

	serviceCustomLoadBalancerClass := newTestILBService(controller, false, 80)
	testLBClass := "testClass"
	serviceCustomLoadBalancerClass.Spec.LoadBalancerClass = &testLBClass
	serviceCustomLoadBalancerClass.Finalizers = append(serviceILBWithFinalizer.Finalizers, common.ILBFinalizerV2)

	serviceExternalLoadBalancerClass := newL4LBServiceWithLoadBalancerClass(controller, l4annotations.RegionalExternalLoadBalancerClass)
	serviceExternalLoadBalancerClass.Finalizers = append(serviceExternalLoadBalancerClass.Finalizers, common.NetLBFinalizerV3)

	serviceInternalLoadBalancerClass := newL4LBServiceWithLoadBalancerClass(controller, l4annotations.RegionalInternalLoadBalancerClass)
	serviceInternalLoadBalancerClass.Finalizers = append(serviceInternalLoadBalancerClass.Finalizers, common.ILBFinalizerV2)

	serviceCustomNegLBInternal := newL4LBServiceWithLoadBalancerClass(controller, l4annotations.StandalonePassthroughNegLoadBalancerClass)
	serviceCustomNegLBInternal.Annotations[l4annotations.ServiceAnnotationLoadBalancerType] = string(l4annotations.LBTypeInternal)

	serviceCustomNegLBExternal := newL4LBServiceWithLoadBalancerClass(controller, l4annotations.StandalonePassthroughNegLoadBalancerClass)
	serviceCustomNegLBExternal.Annotations[l4annotations.ServiceAnnotationLoadBalancerType] = string(l4annotations.LBTypeExternal)

	serviceCustomNegLBExternalWithoutAnnotation := newL4LBServiceWithLoadBalancerClass(controller, l4annotations.StandalonePassthroughNegLoadBalancerClass)
	delete(serviceCustomNegLBExternalWithoutAnnotation.Annotations, l4annotations.ServiceAnnotationLoadBalancerType)

	serviceCustomNegNonLB := newL4LBServiceWithLoadBalancerClass(controller, l4annotations.StandalonePassthroughNegLoadBalancerClass)
	serviceCustomNegNonLB.Spec.Type = apiv1.ServiceTypeClusterIP

	testCases := []struct {
		desc           string
		svc            *apiv1.Service
		networkInfo    *network.NetworkInfo
		runL4ILB       bool
		runL4NetLB     bool
		wantSvcPortMap negtypes.PortInfoMap
	}{
		{
			desc:           "ILB subsetting service",
			svc:            serviceILBWithFinalizer,
			networkInfo:    defaultNetwork,
			runL4ILB:       true,
			wantSvcPortMap: negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, false, "", defaultNetwork, negtypes.L4InternalLB),
		},
		{
			desc:           "ILB legacy service",
			svc:            newTestILBService(controller, false, 80),
			networkInfo:    defaultNetwork,
			wantSvcPortMap: nil,
		},
		{
			desc:           "RBS Multinet Service",
			svc:            newTestRBSMultinetService(controller, true, 80),
			networkInfo:    secondaryNetwork,
			wantSvcPortMap: negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, true, "", secondaryNetwork, negtypes.L4ExternalLB),
		},
		{
			desc:           "RBS non-multinet Service",
			svc:            newTestRBSService(controller, true, 80, common.NetLBFinalizerV2),
			networkInfo:    defaultNetwork,
			wantSvcPortMap: nil,
		},
		{
			desc:           "RBS non-multinet Service with NEG",
			svc:            newTestRBSService(controller, true, 80, common.NetLBFinalizerV3),
			networkInfo:    defaultNetwork,
			runL4NetLB:     true,
			wantSvcPortMap: negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, true, "", defaultNetwork, negtypes.L4ExternalLB),
		},
		{
			desc:           "RBS non-multinet Service with NEG without RBS annotations",
			svc:            svcWithAnnotations(newTestRBSService(controller, true, 80, common.NetLBFinalizerV3), nil),
			networkInfo:    defaultNetwork,
			runL4NetLB:     true,
			wantSvcPortMap: negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, true, "", defaultNetwork, negtypes.L4ExternalLB),
		},
		{
			desc:           "RBS non-multinet Service with NEG but NEGs not enabled for NetLB",
			svc:            newTestRBSService(controller, true, 80, common.NetLBFinalizerV3),
			networkInfo:    defaultNetwork,
			runL4NetLB:     false,
			wantSvcPortMap: nil,
		},
		{
			desc:           "Service with load balancer class",
			svc:            serviceCustomLoadBalancerClass,
			networkInfo:    defaultNetwork,
			runL4ILB:       true,
			runL4NetLB:     true,
			wantSvcPortMap: nil,
		},
		{
			desc:           "Service with NetLB loadBalancerClass",
			svc:            serviceExternalLoadBalancerClass,
			networkInfo:    defaultNetwork,
			runL4NetLB:     true,
			wantSvcPortMap: negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, true, "", defaultNetwork, negtypes.L4ExternalLB),
		},
		{
			desc:           "Service with ILB loadBalancerClass",
			svc:            serviceInternalLoadBalancerClass,
			networkInfo:    defaultNetwork,
			runL4ILB:       true,
			wantSvcPortMap: negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, true, "", defaultNetwork, negtypes.L4InternalLB),
		},
		{
			desc:           "Service with custom-neg-load-balancer loadBalancerClass (internal)",
			svc:            serviceCustomNegLBInternal,
			networkInfo:    defaultNetwork,
			wantSvcPortMap: negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, true, "", defaultNetwork, negtypes.L4ExternalLB),
		},
		{
			desc:           "Service with custom-neg-load-balancer loadBalancerClass (external)",
			svc:            serviceCustomNegLBExternal,
			networkInfo:    defaultNetwork,
			wantSvcPortMap: negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, true, "", defaultNetwork, negtypes.L4ExternalLB),
		},
		{
			desc:           "Service with custom-neg-load-balancer loadBalancerClass (external without annotation)",
			svc:            serviceCustomNegLBExternalWithoutAnnotation,
			networkInfo:    defaultNetwork,
			wantSvcPortMap: negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, true, "", defaultNetwork, negtypes.L4ExternalLB),
		},
		{
			desc:           "Non-LoadBalancer service with standalone loadBalancerClass is ignored",
			svc:            serviceCustomNegNonLB,
			networkInfo:    defaultNetwork,
			wantSvcPortMap: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			controller.runL4ForNetLB = tc.runL4NetLB
			controller.runL4ForILB = tc.runL4ILB
			portInfoMap := make(negtypes.PortInfoMap)
			negUsage := metricscollector.NegServiceState{}
			controller.mergeVmIpNEGsPortInfo(tc.svc, types.NamespacedName{Namespace: tc.svc.Namespace, Name: tc.svc.Name}, portInfoMap, &negUsage, tc.networkInfo, true)
			if tc.wantSvcPortMap == nil && len(portInfoMap) > 0 {
				t.Errorf("expected no new data in PortInfoMap but got %+v", portInfoMap)
			}
			if tc.wantSvcPortMap != nil && !reflect.DeepEqual(tc.wantSvcPortMap, portInfoMap) {
				t.Fatalf("Wrong services PortInfoMap, got %+v, want %+v", portInfoMap, tc.wantSvcPortMap)
			}
		})
	}
}

// TestMergeVmIpNEGsPortInfoCustomStandaloneNEGName verifies that the custom NEG name annotation
// is only honored for services with the StandalonePassthroughNegLoadBalancerClass.
func TestMergeVmIpNEGsPortInfoCustomStandaloneNEGName(t *testing.T) {
	oldEnableL4StandaloneNEGs := flags.F.EnableL4StandaloneNEGs
	oldEnableL4CustomStandaloneNEGNames := flags.F.EnableL4CustomStandaloneNEGNames
	flags.F.EnableL4StandaloneNEGs = true
	defer func() {
		flags.F.EnableL4StandaloneNEGs = oldEnableL4StandaloneNEGs
		flags.F.EnableL4CustomStandaloneNEGNames = oldEnableL4CustomStandaloneNEGNames
	}()

	controller, err := newTestController(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	defer controller.stop()
	controller.runL4ForILB = true
	controller.runL4ForNetLB = true

	const customName = "my-custom-neg"
	withAnnotation := func(svc *apiv1.Service, key, value string) *apiv1.Service {
		svc.Annotations[key] = value
		return svc
	}
	standaloneSvc := func(key, value string) *apiv1.Service {
		return withAnnotation(newL4LBServiceWithLoadBalancerClass(controller, l4annotations.StandalonePassthroughNegLoadBalancerClass), key, value)
	}
	ilbSvc := withAnnotation(newL4LBServiceWithLoadBalancerClass(controller, l4annotations.RegionalInternalLoadBalancerClass), l4annotations.StandalonePassthroughLBNegNameKey, customName)
	ilbSvc.Finalizers = append(ilbSvc.Finalizers, common.ILBFinalizerV2)
	netLBSvc := withAnnotation(newL4LBServiceWithLoadBalancerClass(controller, l4annotations.RegionalExternalLoadBalancerClass), l4annotations.StandalonePassthroughLBNegNameKey, customName)
	netLBSvc.Finalizers = append(netLBSvc.Finalizers, common.NetLBFinalizerV3)

	testCases := []struct {
		desc             string
		svc              *apiv1.Service
		enableCustomName bool
		wantNEGName      string
		wantCustomName   bool
		wantErr          bool
	}{
		{
			desc:             "standalone service with the annotation",
			svc:              standaloneSvc(l4annotations.StandalonePassthroughLBNegNameKey, customName),
			enableCustomName: true,
			wantNEGName:      customName,
			wantCustomName:   true,
		},
		{
			desc:             "standalone service with the annotation, feature disabled",
			svc:              standaloneSvc(l4annotations.StandalonePassthroughLBNegNameKey, customName),
			enableCustomName: false,
			wantNEGName:      controller.l4Namer.L4Backend(testServiceNamespace, testServiceName),
		},
		{
			desc:             "standalone service with the old annotation key",
			svc:              standaloneSvc("networking.gke.io/standalone-neg-name", customName),
			enableCustomName: true,
			wantNEGName:      controller.l4Namer.L4Backend(testServiceNamespace, testServiceName),
		},
		{
			desc:             "standalone service with an invalid name",
			svc:              standaloneSvc(l4annotations.StandalonePassthroughLBNegNameKey, "Invalid_Name"),
			enableCustomName: true,
			wantErr:          true,
		},
		{
			// The shared test service name is not a valid DNS-1035 label, so a valid one is used here.
			desc: "standalone service with the generated name in the annotation is not custom named",
			svc: func() *apiv1.Service {
				svc := standaloneSvc(l4annotations.StandalonePassthroughLBNegNameKey, controller.l4Namer.L4Backend(testServiceNamespace, "test-svc"))
				svc.Name = "test-svc"
				return svc
			}(),
			enableCustomName: true,
			wantNEGName:      controller.l4Namer.L4Backend(testServiceNamespace, "test-svc"),
		},
		{
			desc:             "ILB service with the annotation",
			svc:              ilbSvc,
			enableCustomName: true,
			wantNEGName:      controller.l4Namer.L4Backend(testServiceNamespace, testServiceName),
		},
		{
			desc:             "NetLB service with the annotation",
			svc:              netLBSvc,
			enableCustomName: true,
			wantNEGName:      controller.l4Namer.L4Backend(testServiceNamespace, testServiceName),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			flags.F.EnableL4CustomStandaloneNEGNames = tc.enableCustomName
			portInfoMap := make(negtypes.PortInfoMap)
			negUsage := metricscollector.NegServiceState{}
			err := controller.mergeVmIpNEGsPortInfo(tc.svc, types.NamespacedName{Namespace: tc.svc.Namespace, Name: tc.svc.Name}, portInfoMap, &negUsage, defaultNetwork, true)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("mergeVmIpNEGsPortInfo() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr {
				return
			}
			if len(portInfoMap) != 1 {
				t.Fatalf("mergeVmIpNEGsPortInfo() returned %d ports, want 1: %+v", len(portInfoMap), portInfoMap)
			}
			for _, portInfo := range portInfoMap {
				if portInfo.NegName != tc.wantNEGName || portInfo.CustomName != tc.wantCustomName {
					t.Errorf("got NEG name %q (custom: %v), want %q (custom: %v)", portInfo.NegName, portInfo.CustomName, tc.wantNEGName, tc.wantCustomName)
				}
			}
			wantCustomNamedNeg := 0
			if tc.wantCustomName {
				wantCustomNamedNeg = 1
			}
			if negUsage.CustomNamedNeg != wantCustomNamedNeg {
				t.Errorf("negUsage.CustomNamedNeg = %d, want %d", negUsage.CustomNamedNeg, wantCustomNamedNeg)
			}
		})
	}
}

// TestMergeVmIpNEGsPortInfoILBWithoutFinalizer verifies that an ILB Service
// without the ILBFinalizerV2 finalizer gets no NEG ports and a Normal event.
func TestMergeVmIpNEGsPortInfoILBWithoutFinalizer(t *testing.T) {
	controller, err := newTestController(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	defer controller.stop()
	controller.runL4ForILB = true
	recorder := record.NewFakeRecorder(10)
	controller.recorder = recorder
	svc := newTestILBService(controller, false, 80)

	portInfoMap := make(negtypes.PortInfoMap)
	negUsage := metricscollector.NegServiceState{}
	if err := controller.mergeVmIpNEGsPortInfo(svc, types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}, portInfoMap, &negUsage, defaultNetwork, true); err != nil {
		t.Fatalf("mergeVmIpNEGsPortInfo() returned error: %v", err)
	}

	if len(portInfoMap) != 0 {
		t.Errorf("mergeVmIpNEGsPortInfo() added ports %+v, want none", portInfoMap)
	}
	wantPrefix := apiv1.EventTypeNormal + " ProcessServiceSkipped "
	select {
	case got := <-recorder.Events:
		if !strings.HasPrefix(got, wantPrefix) {
			t.Errorf("mergeVmIpNEGsPortInfo() recorded event %q, want prefix %q", got, wantPrefix)
		}
	default:
		t.Errorf("mergeVmIpNEGsPortInfo() recorded no event, want one with prefix %q", wantPrefix)
	}
}

func TestEnableNegCRD(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		desc             string
		exposedPortNames map[int32]string
		expectNegPorts   []int32
		ingress          bool
		expectErr        bool
	}{
		{
			desc:             "No ingress, multiple ports all custom names",
			exposedPortNames: map[int32]string{80: "neg-1", 443: "neg-2", 8081: "neg-3", 8080: "neg-4"},
			expectNegPorts:   []int32{80, 443, 8081, 8080},
		},
		{
			desc:             "No ingress, multiple ports, mix of custom names",
			exposedPortNames: map[int32]string{80: "neg-1", 443: "", 8081: "neg-3"},
			expectNegPorts:   []int32{80, 443, 8081},
		},
		{
			desc:             "No ingress, one port, custom name",
			exposedPortNames: map[int32]string{80: "neg-1"},
			expectNegPorts:   []int32{80},
		},
		{
			desc:             "ingress, one port, custom name, neg crd is enabled",
			exposedPortNames: map[int32]string{80: "neg-1"},
			expectNegPorts:   []int32{80},
			ingress:          true,
			expectErr:        true,
		},
		{
			desc:             "ingress, one port, neg crd is enabled",
			exposedPortNames: map[int32]string{80: ""},
			expectNegPorts:   []int32{80},
			ingress:          true,
			expectErr:        false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			controller, err := newTestController(fake.NewSimpleClientset())
			if err != nil {
				t.Fatalf("failed to create test controller %s", err)
			}
			svcNegClient := controller.manager.(*syncerManager).svcNegClient
			manager := controller.manager.(*syncerManager)
			defer controller.stop()
			svcKey := utils.ServiceKeyFunc(testServiceNamespace, testServiceName)
			service := newTestServiceCustomNamedNeg(controller, tc.exposedPortNames, tc.ingress)
			controller.serviceLister.Add(service)

			err = controller.processService(svcKey)
			if !tc.expectErr && err != nil {
				t.Fatalf("Failed to process service: %v", err)
			} else if tc.expectErr && err == nil {
				t.Fatalf("Expected an error when processing service")
			} else if tc.expectErr && err != nil {
				// ensure no leaked goroutines
				controller.serviceLister.Delete(service)
				err = controller.processService(svcKey)
				if err != nil {
					t.Fatalf("Failed to process service: %v", err)
				}
				return
			}

			expectedSyncers := len(tc.exposedPortNames)
			validateSyncers(t, controller, expectedSyncers, false)
			svcClient := controller.client.CoreV1().Services(testServiceNamespace)
			svc, err := svcClient.Get(context.TODO(), testServiceName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Service was not created successfully, err: %v", err)
			}
			if !tc.ingress {
				validateServiceStateAnnotationWithPortNameMap(t, svc, tc.expectNegPorts, controller.namer, tc.exposedPortNames)
				validateNegCRs(t, svc, svcNegClient, controller.namer, tc.exposedPortNames)

			} else {
				validateServiceStateAnnotation(t, svc, tc.expectNegPorts, controller.namer)
			}

			// Populate manager's ServiceNetworkEndpointGroup Cache
			negs, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svc.Namespace).List(context.TODO(), metav1.ListOptions{})
			if err != nil {
				t.Errorf("failed to retrieve negs")
			}

			for _, neg := range negs.Items {
				n := neg
				manager.svcNegLister.Add(&n)
			}

			controller.serviceLister.Delete(service)
			err = controller.processService(svcKey)
			if err != nil {
				t.Fatalf("Failed to process service: %v", err)
			}

			validateSyncers(t, controller, expectedSyncers, true)
		})
	}
}

func TestEnqueueEndpoints(t *testing.T) {
	namespace := "nmspc"
	service := "svc"
	t.Parallel()
	testCases := []struct {
		desc          string
		endpoints     *v1.Endpoints
		endpointSlice *discovery.EndpointSlice
		expectedKey   string
	}{
		{
			desc: "Enqueue endpoint slices",
			endpointSlice: &discovery.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      service + "-1",
					Namespace: namespace,
					Labels:    map[string]string{discovery.LabelServiceName: service},
				},
			},
			expectedKey: fmt.Sprintf("%s/%s", namespace, service),
		},
		{
			desc: "Enqueue malformed endpoint slices",
			endpointSlice: &discovery.EndpointSlice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      service + "-1",
					Namespace: namespace,
					Labels:    map[string]string{discovery.LabelServiceName: "a/b/c/d"},
				},
			},
			expectedKey: fmt.Sprintf("%s/%s", namespace, "a/b/c/d"),
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			kubeClient := fake.NewSimpleClientset()
			testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
			controller, err := newTestControllerWithParamsAndContext(kubeClient, testContext, false, false)
			if err != nil {
				t.Fatalf("failed to create test controller %s", err)
			}
			stopChan := make(chan struct{}, 1)
			// start the informer directly, without starting the entire controller.
			go testContext.EndpointSliceInformer.Run(stopChan)
			defer func() {
				close(stopChan)
				controller.stop()
			}()
			ctx := context.Background()
			var informer cache.SharedIndexInformer
			endpointSliceClient := controller.client.DiscoveryV1().EndpointSlices(namespace)
			_, err = endpointSliceClient.Create(ctx, tc.endpointSlice, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Failed to create test endpoint slice, error - %v", err)
			}
			informer = testContext.EndpointSliceInformer
			time.Sleep(5 * time.Second)
			if list := informer.GetIndexer().List(); len(list) != 1 {
				t.Errorf("Got list - %v of size %d, want 1 element", list, len(list))
			}
			t.Logf("Checking for enqueue of endpoint create event")
			ensureEndpointEnqueue(t, tc.expectedKey, controller)
		})
	}
}

// TestEnqueueEndpointSliceBatchPeriod verifies that EndpointSlice events are
// queued immediately without a batch period and held back with one.
func TestEnqueueEndpointSliceBatchPeriod(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		desc   string
		period time.Duration
		// wantQueueLen is the queue length right after the events are enqueued.
		wantQueueLen int
	}{
		{
			desc:         "no batch period",
			period:       0,
			wantQueueLen: 1,
		},
		{
			// The period is long enough to never elapse during the test.
			desc:         "batch period",
			period:       time.Hour,
			wantQueueLen: 0,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			controller := newTestControllerWithBatchPeriod(t, tc.period)
			enqueueTestEndpointSlices(controller, 5)
			if got := controller.endpointQueue.Len(); got != tc.wantQueueLen {
				t.Errorf("endpointQueue.Len() right after enqueue with batch period %v = %d, want %d", tc.period, got, tc.wantQueueLen)
			}
		})
	}
}

// TestEnqueueEndpointSliceCoalescing verifies that EndpointSlice events for
// one Service within the batch period result in a single queue item.
func TestEnqueueEndpointSliceCoalescing(t *testing.T) {
	t.Parallel()
	controller := newTestControllerWithBatchPeriod(t, 100*time.Millisecond)
	enqueueTestEndpointSlices(controller, 5)

	ensureEndpointEnqueue(t, "default/svc", controller)
	if got := controller.endpointQueue.Len(); got != 0 {
		t.Errorf("endpointQueue.Len() after popping coalesced item = %d, want 0", got)
	}
}

func newTestControllerWithBatchPeriod(t *testing.T, period time.Duration) *Controller {
	t.Helper()
	kubeClient := fake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	controller, err := newTestControllerWithParamsAndContext(kubeClient, testContext, false, false)
	if err != nil {
		t.Fatalf("failed to create test controller: %v", err)
	}
	t.Cleanup(controller.stop)
	controller.endpointSyncBatchPeriod = period
	return controller
}

// enqueueTestEndpointSlices enqueues n EndpointSlices of the Service default/svc.
func enqueueTestEndpointSlices(controller *Controller, n int) {
	for i := range n {
		controller.enqueueEndpointSlice(&discovery.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("svc-%d", i),
				Namespace: "default",
				Labels:    map[string]string{discovery.LabelServiceName: "svc"},
			},
		})
	}
}

func TestServiceIPFamilies(t *testing.T) {
	// Not parallel: the test cases set flags.F.EnableIPV6OnlyNEG, which the
	// controllers of the parallel tests of this package read.
	singleStack := apiv1.IPFamilyPolicySingleStack
	preferDualStack := apiv1.IPFamilyPolicyPreferDualStack
	requireDualStack := apiv1.IPFamilyPolicyRequireDualStack
	testCases := []struct {
		desc              string
		serviceType       v1.ServiceType
		ipFamilies        []v1.IPFamily
		ipFamilyPolicy    *apiv1.IPFamilyPolicy
		expectNil         bool
		enableIPV6OnlyNEG bool
	}{
		{
			desc:           "ipv6 only service with l7 load balancer, ipFamilyPolicy is singleStack",
			serviceType:    v1.ServiceTypeClusterIP,
			ipFamilies:     []v1.IPFamily{v1.IPv6Protocol},
			ipFamilyPolicy: &singleStack,
			expectNil:      false,
		},
		{
			desc:              "ipv6 only service with l7 load balancer, ipFamilyPolicy is singleStack, ipv6 neg enabled",
			serviceType:       v1.ServiceTypeClusterIP,
			ipFamilies:        []v1.IPFamily{v1.IPv6Protocol},
			ipFamilyPolicy:    &singleStack,
			expectNil:         true,
			enableIPV6OnlyNEG: true,
		},
		{
			desc:           "ipv4 only service with l7 load balancer, ipFamilyPolicy is singleStack",
			serviceType:    v1.ServiceTypeClusterIP,
			ipFamilies:     []v1.IPFamily{v1.IPv4Protocol},
			ipFamilyPolicy: &singleStack,
			expectNil:      true,
		},
		{
			desc:           "ipv4 service with l7 load balancer, ipFamilyPolicy is preferDualStack",
			serviceType:    v1.ServiceTypeClusterIP,
			ipFamilies:     []v1.IPFamily{v1.IPv4Protocol},
			ipFamilyPolicy: &preferDualStack,
			expectNil:      true,
		},
		{
			desc:           "dual stack service with l7 load balancer, ipFamilyPolicy is preferDualStack",
			serviceType:    v1.ServiceTypeClusterIP,
			ipFamilies:     []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			ipFamilyPolicy: &preferDualStack,
			expectNil:      true,
		},
		{
			desc:           "dual stack service with l7 load balancer, ipFamilyPolicy is requiredDualStack",
			serviceType:    v1.ServiceTypeClusterIP,
			ipFamilies:     []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			ipFamilyPolicy: &requireDualStack,
			expectNil:      true,
		},
		{
			desc:           "ipv6 only service with l4 load balancer, ipFamilyPolicy is singleStack",
			serviceType:    v1.ServiceTypeLoadBalancer,
			ipFamilies:     []v1.IPFamily{v1.IPv6Protocol},
			ipFamilyPolicy: &singleStack, // single stack ipv6 is supported for l4 load balancer
			expectNil:      true,
		},
		{
			desc:           "ipv4 only service with l4 load balancer, ipFamilyPolicy is singleStack",
			serviceType:    v1.ServiceTypeLoadBalancer,
			ipFamilies:     []v1.IPFamily{v1.IPv4Protocol},
			ipFamilyPolicy: &singleStack,
			expectNil:      true,
		},
		{
			desc:           "ipv4 only service with l4 load balancer, ipFamilyPolicy is preferDualStack",
			serviceType:    v1.ServiceTypeLoadBalancer,
			ipFamilies:     []v1.IPFamily{v1.IPv4Protocol},
			ipFamilyPolicy: &preferDualStack,
			expectNil:      true,
		},
		{
			desc:           "dual stack service with l4 load balancer, ipFamilyPolicy is preferDualStack",
			serviceType:    v1.ServiceTypeLoadBalancer,
			ipFamilies:     []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			ipFamilyPolicy: &preferDualStack,
			expectNil:      true,
		},
		{
			desc:           "dual stack service with l4 load balancer, ipFamilyPolicy is requireDualStack",
			serviceType:    v1.ServiceTypeLoadBalancer,
			ipFamilies:     []v1.IPFamily{v1.IPv4Protocol, v1.IPv6Protocol},
			ipFamilyPolicy: &requireDualStack,
			expectNil:      true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if tc.enableIPV6OnlyNEG {
				origEnableIPV6OnlyNEG := flags.F.EnableIPV6OnlyNEG
				flags.F.EnableIPV6OnlyNEG = true
				defer func() {
					flags.F.EnableIPV6OnlyNEG = origEnableIPV6OnlyNEG
				}()
			}
			controller, err := newTestController(fake.NewSimpleClientset())
			if err != nil {
				t.Fatalf("failed to create test controller %s", err)
			}
			defer controller.stop()
			testService := newTestService(controller, false, []int32{80})
			testService.Spec.Type = tc.serviceType
			testService.Spec.IPFamilies = tc.ipFamilies
			testService.Spec.IPFamilyPolicy = tc.ipFamilyPolicy
			controller.serviceLister.Add(testService)
			controller.ingressLister.Add(newTestIngress(testServiceName))
			svcKey := utils.ServiceKeyFunc(testServiceNamespace, testServiceName)
			err = controller.processService(svcKey)
			if tc.expectNil && err != nil {
				t.Fatalf("Expecting nil when processing type %v service with ipFamily %v, got error %v", tc.serviceType, tc.ipFamilies, err)
			}
			if !tc.expectNil && err == nil {
				t.Fatalf("Expecting error when processing type %v service with ipFamily %v, got nil", tc.serviceType, tc.ipFamilies)
			}
		})
	}

}

// TestEnableNEGServiceWithL4NetLB tests L4 NetLB service with NEGs enabled (only for multinetworked services).
func TestEnableNEGServiceWithL4NetLB(t *testing.T) {
	kubeClient := fake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	controller, err := newTestControllerWithParamsAndContext(kubeClient, testContext, true, false)
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	manager := controller.manager.(*syncerManager)
	// L4 ILB NEGs will be created in zones with ready and unready nodes. Zones with upgrading nodes will be skipped.
	expectZones := []string{negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3}
	defer controller.stop()
	var prevSyncerKey negtypes.NegSyncerKey
	t.Logf("Creating L4 NetLB service with ExternalTrafficPolicy:Cluster")
	networkInfo := &network.NetworkInfo{
		IsDefault:     false,
		K8sNetwork:    "blue-net",
		NetworkURL:    "blue-vpc",
		SubnetworkURL: "blue-subnet",
	}
	controller.networkResolver = network.NewFakeResolver(networkInfo)
	testSvc := newTestRBSMultinetService(controller, true, 80)
	controller.serviceLister.Add(testSvc)
	svcClient := controller.client.CoreV1().Services(testServiceNamespace)
	svcKey := utils.ServiceKeyFunc(testServiceNamespace, testServiceName)
	err = controller.processService(svcKey)
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}
	svc, err := svcClient.Get(context.TODO(), testServiceName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Service was not created.(*apiv1.Service) successfully, err: %v", err)
	}
	expectedPortInfoMap := negtypes.NewPortInfoMapForVMIPNEG(testServiceNamespace, testServiceName, controller.l4Namer, true, "", networkInfo, negtypes.L4ExternalLB)
	// There will be only one entry in the map
	for key, val := range expectedPortInfoMap {
		prevSyncerKey = manager.getSyncerKey(testServiceNamespace, testServiceName, key, val)
	}
	ValidateSyncerByKey(t, controller, 1, prevSyncerKey, false)
	validateSyncerManagerWithPortInfoMap(t, controller, testServiceNamespace, testServiceName, expectedPortInfoMap)
	validateServiceAnnotationWithPortInfoMap(t, svc, expectedPortInfoMap, expectZones)

	time.Sleep(1 * time.Second)
	controller.manager.(*syncerManager).GC()
	// check the port info map after all stale syncers have been deleted.
	validateSyncerManagerWithPortInfoMap(t, controller, testServiceNamespace, testServiceName, expectedPortInfoMap)
	validateServiceAnnotationWithPortInfoMap(t, svc, expectedPortInfoMap, expectZones)
}

func getEvent(eventChan chan string, queue *workqueue.RateLimitingInterface) {
	item, quit := (*queue).Get()
	if quit {
		return
	}
	// mark the item as done so that future enqueues will work.
	(*queue).Done(item)
	eventChan <- item.(string)
}

func ensureEnqueue(t *testing.T, wantedKey string, queue *workqueue.RateLimitingInterface) {
	t.Helper()
	eventChan := make(chan string)
	go getEvent(eventChan, queue)
	for {
		select {
		case gotKey := <-eventChan:
			if gotKey != wantedKey {
				t.Errorf("Got key %q, want %q", gotKey, wantedKey)
			} else {
				t.Logf("Got expected key %s", wantedKey)
				return
			}
		case <-time.After(5 * time.Second):
			t.Errorf("Timed out waiting for enqueue of key %s", wantedKey)
			return
		}
	}
}

func ensureNodeEnqueue(t *testing.T, nodeKey string, controller *Controller) {
	ensureEnqueue(t, nodeKey, &controller.nodeQueue)
}

func ensureEndpointEnqueue(t *testing.T, endpointKey string, controller *Controller) {
	ensureEnqueue(t, endpointKey, &controller.endpointQueue)
}

func validateNegCRs(t *testing.T, svc *v1.Service, svcNegClient svcnegclient.Interface, namer negtypes.NetworkEndpointGroupNamer, negPortNameMap map[int32]string) {
	t.Helper()

	for port, expectedName := range negPortNameMap {
		name := expectedName
		if name == "" {
			name = namer.NEG(svc.Namespace, svc.Name, port)
		}
		neg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svc.Namespace).Get(context.TODO(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("neg cr was not created successfully: err: %s", err)
		}

		ownerReferences := neg.GetOwnerReferences()
		if len(ownerReferences) != 1 {
			t.Fatalf("neg cr should only have 1 owner reference, has %d", len(ownerReferences))
		}

		if ownerReferences[0].UID != svc.UID {
			t.Fatalf("neg cr owner reference does not point to service %s/%s", svc.Namespace, svc.Name)
		}
	}
}

func validateSyncers(t *testing.T, controller *Controller, num int, stopped bool) {
	t.Helper()
	if len(controller.manager.(*syncerManager).syncerMap) != num {
		t.Errorf("got %v syncer, want %v.", len(controller.manager.(*syncerManager).syncerMap), num)
	}
	for key, syncer := range controller.manager.(*syncerManager).syncerMap {
		if syncer.IsStopped() != stopped {
			t.Errorf("got syncer %q IsStopped() == %v, want %v.", key, syncer.IsStopped(), stopped)
		}
	}
}

func ValidateSyncerByKey(t *testing.T, controller *Controller, num int, expectedKey negtypes.NegSyncerKey, stopped bool) {
	t.Helper()
	if len(controller.manager.(*syncerManager).syncerMap) != num {
		t.Errorf("got %v syncer, want %v.", len(controller.manager.(*syncerManager).syncerMap), num)
	}
	if syncer, ok := controller.manager.(*syncerManager).syncerMap[expectedKey]; ok {
		if syncer.IsStopped() == stopped {
			return
		}
		t.Errorf("got syncer %q IsStopped() == %v, want %v.", expectedKey, syncer.IsStopped(), stopped)
	}
	t.Errorf("got %v syncer map, want syncer key %q", controller.manager.(*syncerManager).syncerMap, expectedKey)
}

func validateSyncerManagerWithPortInfoMap(t *testing.T, controller *Controller, namespace, svcName string, expectedPortInfoMap negtypes.PortInfoMap) {
	t.Helper()
	if len(controller.manager.(*syncerManager).syncerMap) != len(expectedPortInfoMap) {
		t.Errorf("got %v syncer, want %v.", len(controller.manager.(*syncerManager).syncerMap), len(expectedPortInfoMap))
	}
	portInfoMap, ok := controller.manager.(*syncerManager).svcPortMap[serviceKey{namespace: namespace, name: svcName}]
	if !ok {
		t.Errorf("SyncerManager don't have PortInfoMap for namespace: %v, serviceName: %v", namespace, svcName)
	}
	if !reflect.DeepEqual(portInfoMap, expectedPortInfoMap) {
		t.Errorf("Controller manager gives a different PortInoMap, got %v, want: %v", controller.manager.(*syncerManager).svcPortMap, expectedPortInfoMap)
	}
}

func validateServiceAnnotationWithPortInfoMap(t *testing.T, svc *apiv1.Service, portInfoMap negtypes.PortInfoMap, expectZones []string) {
	v, ok := svc.Annotations[negannotation.NEGStatusKey]
	if !ok {
		t.Fatalf("Failed to apply the NEG service state annotation, got %+v", svc.Annotations)
	}

	nodeInformer := zonegetter.FakeNodeInformer()
	zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
	zoneGetter, err := zonegetter.NewFakeZoneGetter(nodeInformer, zonegetter.FakeNodeTopologyInformer(), defaultTestSubnetURL, false)
	if err != nil {
		t.Fatalf("Failed to initialize zone getter: %s", err)
	}
	zones, _ := zoneGetter.ListZones(negtypes.NodeFilterForEndpointCalculatorMode(portInfoMap.EndpointsCalculatorMode(), false), klog.TODO())
	if !sets.NewString(expectZones...).Equal(sets.NewString(zones...)) {
		t.Errorf("Unexpected zones listed by the predicate function, got %v, want %v", zones, expectZones)
	}

	// negStatus validation
	negStatus, err := negannotation.ParseNegStatus(v)
	if err != nil {
		t.Fatalf("Failed to parse neg status annotation %q: %v", v, err)
	}
	if !sets.NewString(negStatus.Zones...).Equal(sets.NewString(zones...)) {
		t.Errorf("Unexpected zones in NEG service state annotation, got %v, want %v", negStatus.Zones, zones)
	}

	wantNegStatus := negannotation.NewNegStatus(zones, portInfoMap.ToPortNegMap())
	if !reflect.DeepEqual(negStatus.NetworkEndpointGroups, wantNegStatus.NetworkEndpointGroups) {
		t.Errorf("Failed to validate the service annotation, got %v, want %v", negStatus, wantNegStatus)
	}
}

// validateServiceStateAnnotationWithPortNameMap validates all aspects of the service annotation
// and also checks for custom names if specified in given portNameMap
func validateServiceStateAnnotationWithPortNameMap(t *testing.T, svc *apiv1.Service, svcPorts []int32, namer negtypes.NetworkEndpointGroupNamer, portNameMap map[int32]string) {

	negStatus := validateServiceStateAnnotationExceptNames(t, svc, svcPorts)
	for svcPort, name := range portNameMap {
		negName, ok := negStatus.NetworkEndpointGroups[strconv.Itoa(int(svcPort))]
		if !ok {
			t.Fatalf("NEG for port %d was not found", svcPort)
		}
		var expectName = name
		if name == "" {
			expectName = namer.NEG(svc.Namespace, svc.Name, svcPort)
		}
		if negName != expectName {
			t.Fatalf("Expect NEG name of service port %d to be %q, but got %q", svcPort, expectName, negName)
		}
	}
}

func validateServiceStateAnnotation(t *testing.T, svc *apiv1.Service, svcPorts []int32, namer negtypes.NetworkEndpointGroupNamer) {
	t.Helper()

	negStatus := validateServiceStateAnnotationExceptNames(t, svc, svcPorts)
	for _, svcPort := range svcPorts {
		negName, ok := negStatus.NetworkEndpointGroups[strconv.Itoa(int(svcPort))]
		if !ok {
			t.Fatalf("NEG for port %d was not found", svcPort)
		}
		expectName := namer.NEG(svc.Namespace, svc.Name, svcPort)
		if negName != expectName {
			t.Fatalf("Expect NEG name of service port %d to be %q, but got %q", svcPort, expectName, negName)
		}
	}
}

// validateServiceStateAnnotationExceptNames will validate all aspects of the status annotation except for the name
func validateServiceStateAnnotationExceptNames(t *testing.T, svc *apiv1.Service, svcPorts []int32) negannotation.NegStatus {
	t.Helper()
	if len(svcPorts) == 0 {
		v, ok := svc.Annotations[negannotation.NEGStatusKey]
		if ok {
			t.Fatalf("Expected no NEG service state annotation when there are no servicePorts, got: %v", v)
		}
		return negannotation.NegStatus{}
	}

	v, ok := svc.Annotations[negannotation.NEGStatusKey]
	if !ok {
		t.Fatalf("Failed to apply the NEG service state annotation, got %+v", svc.Annotations)
	}

	// plain text validation
	for _, port := range svcPorts {
		if !strings.Contains(v, fmt.Sprintf("%v", port)) {
			t.Fatalf("Expected NEG service state annotation to contain port %v, got %v", port, v)
		}
	}
	nodeInformer := zonegetter.FakeNodeInformer()
	zonegetter.PopulateFakeNodeInformer(nodeInformer, false)
	zoneGetter, err := zonegetter.NewFakeZoneGetter(nodeInformer, zonegetter.FakeNodeTopologyInformer(), defaultTestSubnetURL, false)
	if err != nil {
		t.Fatalf("Failed to initialize zone getter: %v", err)
	}
	// This routine is called from tests verifying L7 NEGs.
	zones, _ := zoneGetter.ListZones(negtypes.NodeFilterForEndpointCalculatorMode(negtypes.L7Mode, false), klog.TODO())

	// negStatus validation
	negStatus, err := negannotation.ParseNegStatus(v)
	if err != nil {
		t.Fatalf("Failed to parse neg status annotation %q: %v", v, err)
	}
	if !sets.NewString(negStatus.Zones...).Equal(sets.NewString(zones...)) {
		t.Errorf("Unexpected zones in NEG service state annotation, got %v, want %v", negStatus.Zones, zones)
	}

	if len(negStatus.NetworkEndpointGroups) != len(svcPorts) {
		t.Fatalf("Expect # of NEG to be %d, but got %d", len(svcPorts), len(negStatus.NetworkEndpointGroups))
	}

	zoneInStatus := sets.NewString(negStatus.Zones...)
	expectedZones := sets.NewString(zones...)

	if !zoneInStatus.Equal(expectedZones) {
		t.Fatalf("Expect Zone %v, but got %v", expectedZones.List(), zoneInStatus.List())
	}
	return negStatus
}

func generateNegAnnotation(ingress bool, svcPorts []int32) string {
	var annotation negannotation.NegAnnotation
	enabledPorts := make(map[int32]negannotation.NegAttributes)
	for _, port := range svcPorts {
		enabledPorts[port] = negannotation.NegAttributes{}
	}

	annotation.Ingress = ingress
	annotation.ExposedPorts = enabledPorts
	formattedAnnotation, _ := json.Marshal(annotation)
	return string(formattedAnnotation)
}

func generateCustomNamedNegAnnotation(ingress bool, svcPorts map[int32]string) string {
	var annotation negannotation.NegAnnotation
	enabledPorts := make(map[int32]negannotation.NegAttributes)
	for port, name := range svcPorts {
		if name != "" {
			enabledPorts[port] = negannotation.NegAttributes{Name: name}
		} else {
			enabledPorts[port] = negannotation.NegAttributes{}
		}
	}

	annotation.Ingress = ingress
	annotation.ExposedPorts = enabledPorts
	formattedAnnotation, _ := json.Marshal(annotation)
	return string(formattedAnnotation)
}

func newTestIngress(name string) *networkingv1.Ingress {
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testServiceNamespace,
		},
		Spec: networkingv1.IngressSpec{
			DefaultBackend: &networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{
					Name: testServiceName,
					Port: networkingv1.ServiceBackendPort{
						Name: testNamedPort,
					},
				},
			},
			Rules: []networkingv1.IngressRule{
				{
					IngressRuleValue: networkingv1.IngressRuleValue{
						HTTP: &networkingv1.HTTPIngressRuleValue{
							Paths: []networkingv1.HTTPIngressPath{
								{
									Path: "/path1",
									Backend: networkingv1.IngressBackend{
										Service: &networkingv1.IngressServiceBackend{
											Name: testServiceName,
											Port: networkingv1.ServiceBackendPort{
												Number: 80,
											},
										},
									},
								},
								{
									Path: "/path2",
									Backend: networkingv1.IngressBackend{
										Service: &networkingv1.IngressServiceBackend{
											Name: testServiceName,
											Port: networkingv1.ServiceBackendPort{
												Number: 443,
											},
										},
									},
								},
								{
									Path: "/path3",
									Backend: networkingv1.IngressBackend{
										Service: &networkingv1.IngressServiceBackend{
											Name: testServiceName,
											Port: networkingv1.ServiceBackendPort{
												Name: testNamedPort,
											},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func servicePorts() []apiv1.ServicePort {
	return []apiv1.ServicePort{
		{
			Port:       80,
			TargetPort: intstr.FromInt(8080),
		},
		{
			Port:       443,
			TargetPort: intstr.FromString(testNamedPort),
		},
		{
			Name:       testNamedPort,
			Port:       8081,
			TargetPort: intstr.FromInt(8081),
		},
		{
			Port:       8888,
			TargetPort: intstr.FromInt(8888),
		},
		{
			Name:       testNamedPortWithNumber,
			Port:       8881,
			TargetPort: intstr.FromInt(8882),
		},
	}
}

func getTestSvcPortTuple(svcPort int32) negtypes.SvcPortTuple {
	ports := servicePorts()
	for _, port := range ports {
		if port.Port == svcPort {
			return negtypes.SvcPortTuple{
				Name:       port.Name,
				Port:       port.Port,
				TargetPort: port.TargetPort.String(),
			}
		}
	}
	return negtypes.SvcPortTuple{}
}

func newTestILBService(c *Controller, onlyLocal bool, port int) *apiv1.Service {
	svc := &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testServiceName,
			Namespace:   testServiceNamespace,
			Annotations: map[string]string{gce.ServiceAnnotationLoadBalancerType: string(gce.LBTypeInternal)},
		},
		Spec: apiv1.ServiceSpec{
			Type: apiv1.ServiceTypeLoadBalancer,
			Ports: []apiv1.ServicePort{
				{Name: "testport", Port: int32(port)},
			},
		},
	}
	if onlyLocal {
		svc.Spec.ExternalTrafficPolicy = apiv1.ServiceExternalTrafficPolicyTypeLocal
	}

	c.client.CoreV1().Services(testServiceNamespace).Create(context.TODO(), svc, metav1.CreateOptions{})
	return svc
}

func newTestRBSMultinetService(c *Controller, onlyLocal bool, port int) *apiv1.Service {
	svc := &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testServiceName,
			Namespace:   testServiceNamespace,
			Annotations: map[string]string{l4annotations.RBSAnnotationKey: l4annotations.RBSEnabled},
		},
		Spec: apiv1.ServiceSpec{
			Type: apiv1.ServiceTypeLoadBalancer,
			Ports: []apiv1.ServicePort{
				{Name: "testport", Port: int32(port)},
			},
			Selector: map[string]string{networkv1.NetworkAnnotationKey: "blue-net"},
		},
	}
	if onlyLocal {
		svc.Spec.ExternalTrafficPolicy = apiv1.ServiceExternalTrafficPolicyTypeLocal
	}

	c.client.CoreV1().Services(testServiceNamespace).Create(context.TODO(), svc, metav1.CreateOptions{})
	return svc
}

func newTestRBSService(c *Controller, onlyLocal bool, port int, finalizer string) *apiv1.Service {
	svc := &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testServiceName,
			Namespace:   testServiceNamespace,
			Annotations: map[string]string{l4annotations.RBSAnnotationKey: l4annotations.RBSEnabled},
			Finalizers:  []string{finalizer},
		},
		Spec: apiv1.ServiceSpec{
			Type: apiv1.ServiceTypeLoadBalancer,
			Ports: []apiv1.ServicePort{
				{Name: "testport", Port: int32(port)},
			},
		},
	}
	if onlyLocal {
		svc.Spec.ExternalTrafficPolicy = apiv1.ServiceExternalTrafficPolicyTypeLocal
	}

	c.client.CoreV1().Services(testServiceNamespace).Create(context.TODO(), svc, metav1.CreateOptions{})
	return svc
}

func svcWithAnnotations(svc *apiv1.Service, annotations map[string]string) *apiv1.Service {
	svc.Annotations = annotations
	return svc
}

func newTestService(c *Controller, negIngress bool, negSvcPorts []int32) *apiv1.Service {
	svcAnnotations := map[string]string{}
	if negIngress || len(negSvcPorts) > 0 {
		svcAnnotations[negannotation.NEGAnnotationKey] = generateNegAnnotation(negIngress, negSvcPorts)
	}

	// append additional ports if the service does not contain the service port
	ports := servicePorts()
	for _, port := range negSvcPorts {
		exists := false

		for _, svcPort := range ports {
			if svcPort.Port == port {
				exists = true
				break
			}
		}

		if !exists {
			ports = append(
				ports,
				apiv1.ServicePort{
					Name:       fmt.Sprintf("port%v", port),
					Port:       port,
					TargetPort: intstr.FromString(fmt.Sprintf("%v", port)),
				},
			)
		}
	}

	svc := &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testServiceName,
			Namespace:   testServiceNamespace,
			Annotations: svcAnnotations,
		},
		Spec: apiv1.ServiceSpec{
			Ports: ports,
		},
	}

	c.client.CoreV1().Services(testServiceNamespace).Create(context.TODO(), svc, metav1.CreateOptions{})
	return svc
}

// newL4LBServiceWithLoadBalancerClass creates a Service of type LoadBalancer with a given loadBalancerClass
func newL4LBServiceWithLoadBalancerClass(c *Controller, lbClass string) *apiv1.Service {
	svc := &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testServiceName,
			Namespace: testServiceNamespace,
			// Internal lb annotation should be ignored since loadBalancerClass has precedence
			Annotations: map[string]string{gce.ServiceAnnotationLoadBalancerType: string(gce.LBTypeInternal)},
		},
		Spec: apiv1.ServiceSpec{
			LoadBalancerClass:     &lbClass,
			Type:                  apiv1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy: apiv1.ServiceExternalTrafficPolicyTypeLocal,
			Ports: []apiv1.ServicePort{
				{Name: "testport", Port: int32(8080), Protocol: "TCP"},
			},
		},
	}
	c.client.CoreV1().Services(testServiceNamespace).Create(context.TODO(), svc, metav1.CreateOptions{})
	return svc
}

func newTestNode(name string, unschedulable bool) *apiv1.Node {
	return &apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: apiv1.NodeSpec{
			PodCIDR:       "10.100.1.0/24",
			Unschedulable: unschedulable,
		},
	}

}

func newTestServiceCustomNamedNeg(c *Controller, negSvcPorts map[int32]string, ingress bool) *apiv1.Service {
	svcAnnotations := map[string]string{}
	if len(negSvcPorts) > 0 {
		svcAnnotations[negannotation.NEGAnnotationKey] = generateCustomNamedNegAnnotation(ingress, negSvcPorts)
	}

	// append additional ports if the service does not contain the service port
	ports := servicePorts()
	for port := range negSvcPorts {
		exists := false

		for _, svcPort := range ports {
			if svcPort.Port == port {
				exists = true
				break
			}
		}

		if !exists {
			ports = append(
				ports,
				apiv1.ServicePort{
					Name:       fmt.Sprintf("port%v", port),
					Port:       port,
					TargetPort: intstr.FromString(fmt.Sprintf("%v", port)),
				},
			)
		}
	}

	svc := &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testServiceName,
			Namespace:   testServiceNamespace,
			Annotations: svcAnnotations,
		},
		Spec: apiv1.ServiceSpec{
			Ports: ports,
		},
	}

	c.client.CoreV1().Services(testServiceNamespace).Create(context.TODO(), svc, metav1.CreateOptions{})
	return svc
}

func TestDefaultBackendServiceIgnoredWhenIngressControllerIsDisabled(t *testing.T) {
	t.Parallel()
	kubeClient := fake.NewSimpleClientset()
	controller, err := newTestController(kubeClient)
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	controller.defaultBackendService = utils.ServicePort{}
	defer controller.stop()

	// Create the default backend service
	_, err = kubeClient.CoreV1().Services(defaultBackend.ID.Service.Namespace).Create(context.TODO(), defaultBackendService, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Failed to create default backend service: %v", err)
	}

	// Add an Ingress without a default backend to trigger the processing logic
	ing := newTestIngress("test-ingress")
	ing.Annotations = map[string]string{annotations.IngressClassKey: annotations.GceL7ILBIngressClass}
	ing.Spec.DefaultBackend = nil
	newIng, err := controller.client.NetworkingV1().Ingresses(testServiceNamespace).Create(context.TODO(), ing, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Add to cache directly since the cache doesn't get updated
	if err := controller.ingressLister.Add(newIng); err != nil {
		t.Fatal(err)
	}

	svcKey := utils.ServiceKeyFunc(defaultBackend.ID.Service.Namespace, defaultBackend.ID.Service.Name)
	portMap := make(negtypes.PortInfoMap)
	err = controller.mergeDefaultBackendServicePortInfoMap(svcKey, defaultBackendService, portMap, defaultNetwork)
	if err != nil {
		t.Fatal(err)
	}
	expectEmptyPortmap := make(negtypes.PortInfoMap)
	if !reflect.DeepEqual(expectEmptyPortmap, portMap) {
		t.Fatalf("got %+v, want %+v", portMap, expectEmptyPortmap)
	}

	// Add the default backend service to the service lister, even though it's empty in the controller's config
	controller.serviceLister.Add(defaultBackendService)

	// Process the default backend service
	err = controller.processService(svcKey)
	if err != nil {
		t.Errorf("Expected no error when processing the default backend service, but got: %v", err)
	}

	// Verify that no syncers were created
	validateSyncers(t, controller, 0, true)

	// Verify that the service does not have the NEGStatusKey annotation
	svc, err := kubeClient.CoreV1().Services(defaultBackend.ID.Service.Namespace).Get(context.TODO(), defaultBackend.ID.Service.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get default backend service: %v", err)
	}
	if _, ok := svc.Annotations[negannotation.NEGStatusKey]; ok {
		t.Errorf("Expected no NEG status annotation, but found one: %v", svc.Annotations[negannotation.NEGStatusKey])
	}
}

func TestIngressNEGsDisabled(t *testing.T) {
	t.Parallel()

	controller, err := newTestController(fake.NewSimpleClientset())
	if err != nil {
		t.Fatalf("failed to create test controller %s", err)
	}
	// Disable NEGs for Ingress
	controller.enableNEGsForIngress = false
	defer controller.stop()

	// Verify no syncers are created when NEGs for Ingress are disabled.
	controller.serviceLister.Add(newTestService(controller, true, []int32{}))
	controller.ingressLister.Add(newTestIngress(testServiceName))
	err = controller.processService(utils.ServiceKeyFunc(testServiceNamespace, testServiceName))
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}
	validateSyncers(t, controller, 0, false)

	// Verify syncers are created after enabling the feature flag
	controller.enableNEGsForIngress = true
	controller.serviceLister.Update(newTestService(controller, true, []int32{}))
	err = controller.processService(utils.ServiceKeyFunc(testServiceNamespace, testServiceName))
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}
	validateSyncers(t, controller, 3, false)

	// Verify syncers are stopped after the service is updated
	controller.serviceLister.Update(newTestService(controller, false, []int32{}))
	err = controller.processService(utils.ServiceKeyFunc(testServiceNamespace, testServiceName))
	if err != nil {
		t.Fatalf("Failed to process service: %v", err)
	}
	validateSyncers(t, controller, 3, true)
}

func TestMergeDefaultBackendServiceWithNEGsForIngressDisabled(t *testing.T) {
	defaultBackendServiceKey := defaultBackend.ID.Service.String()

	for _, tc := range []struct {
		desc           string
		getIngress     func() *networkingv1.Ingress
		defaultService *v1.Service
	}{
		{
			desc: "ing does not have backend and default backend service has NEG annotation",
			getIngress: func() *networkingv1.Ingress {
				ing := newTestIngress("ing2")
				ing.Spec.DefaultBackend = nil
				return ing
			},
			defaultService: defaultBackendServiceWithNeg,
		},
		{
			desc: "L7 ILB ing, does not has backend and default backend service does not have NEG annotation",
			getIngress: func() *networkingv1.Ingress {
				ing := newTestIngress("ing4")
				ing.Annotations = map[string]string{annotations.IngressClassKey: annotations.GceL7ILBIngressClass}
				ing.Spec.DefaultBackend = nil
				return ing
			},
			defaultService: defaultBackendService,
		},
		{
			desc: "L7 Regional XLB ing, does not has backend and default backend service does not have NEG annotation",
			getIngress: func() *networkingv1.Ingress {
				ing := newTestIngress("ing42")
				ing.Annotations = map[string]string{annotations.IngressClassKey: annotations.GceL7XLBRegionalIngressClass}
				ing.Spec.DefaultBackend = nil
				return ing
			},
			defaultService: defaultBackendService,
		},
	} {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()

			controller, err := newTestController(fake.NewSimpleClientset())
			if err != nil {
				t.Fatalf("failed to create test controller %s", err)
			}
			// Disable NEGs for Ingress
			controller.enableNEGsForIngress = false
			controller.enableIngressRegionalExternal = true
			controller.defaultBackendService = defaultBackend
			newTestService(controller, false, []int32{})

			ing := tc.getIngress()
			if ing != nil {
				if err := controller.ingressLister.Add(ing); err != nil {
					t.Fatal(err)
				}
			}

			portMap := make(negtypes.PortInfoMap)
			if err := controller.mergeDefaultBackendServicePortInfoMap(defaultBackendServiceKey, tc.defaultService, portMap, defaultNetwork); err != nil {
				t.Errorf("for test case %q, expect err == nil; but got %v", tc.desc, err)
			}

			expectEmptyPortmap := make(negtypes.PortInfoMap)
			if !reflect.DeepEqual(portMap, expectEmptyPortmap) {
				t.Errorf("for test case %q, expect port map == %v, but got %v", tc.desc, expectEmptyPortmap, portMap)
			}
		})
	}
}

func TestNodeInformerFilterWithIncludeDrainNodesL4Local(t *testing.T) {
	t.Parallel()
	kubeClient := fake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	if err := negtypes.MockContainerService(testContext.Cloud); err != nil {
		t.Fatalf("failed to mock container service: %v", err)
	}

	// Populate initially with some nodes, but we will add the test node manually.
	zoneGetter, err := zonegetter.NewFakeZoneGetter(testContext.NodeInformer, zonegetter.FakeNodeTopologyInformer(), defaultTestSubnetURL, false)
	if err != nil {
		t.Fatalf("failed to create fake zone getter: %v", err)
	}

	// Create controller with includeDrainNodesL4Local = true
	controller, err := NewController(
		kubeClient,
		testContext.SvcNegClient,
		nil,
		kubeClient,
		testContext.KubeSystemUID,
		testContext.IngressInformer,
		testContext.ServiceInformer,
		testContext.PodInformer,
		testContext.NodeInformer, // use the testContext node informer
		testContext.EndpointSliceInformer,
		testContext.SvcNegInformer,
		nil,
		testContext.NetworkInformer,
		testContext.GKENetworkParamSetInformer,
		testContext.NodeTopologyInformer,
		func() bool { return true },
		testContext.L4Namer,
		defaultBackend,
		negtypes.NewAdapter(testContext.Cloud, testContext.NegMetrics),
		zoneGetter,
		testContext.NegNamer,
		testContext.ResyncPeriod,
		testContext.ResyncPeriod,
		testContext.NumGCWorkers,
		false, // enableReadinessReflector
		true,  // runL4Controller
		false, // enableNonGcpMode
		testContext.EnableDualStackNEG,
		testContext.EnableIPv6NodeNEGEndpoints,
		labels.PodLabelPropagationConfig{},
		true,
		false,
		false,
		false, // readOnlyMode
		true,  // enableNEGsForIngress
		false, // enableNEGBinding
		true,  // includeDrainNodesL4Local = true
		make(<-chan struct{}),
		klog.TODO(),
		testContext.NegMetrics,
		metricscollector.FakeSyncerMetrics(),
	)
	if err != nil {
		t.Fatalf("failed to create test controller: %v", err)
	}
	defer controller.stop()

	stopChan := make(chan struct{}, 1)
	go testContext.NodeInformer.Run(stopChan)
	defer func() {
		close(stopChan)
	}()
	if !cache.WaitForCacheSync(stopChan, testContext.NodeInformer.HasSynced) {
		t.Fatal("timed out waiting for node informer to sync")
	}

	// We will create a node that is initially upgrading
	upgradingNode := &apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "upgrading-node",
			Labels: map[string]string{
				utils.GKECurrentOperationLabel: utils.NodeDrain,
				utils.LabelNodeSubnet:          "default",
			},
		},
		Spec: apiv1.NodeSpec{
			ProviderID: "gce://foo-project/zone1/upgrading-node",
			PodCIDR:    "10.100.1.0/24",
		},
		Status: apiv1.NodeStatus{
			Conditions: []apiv1.NodeCondition{
				{
					Type:   apiv1.NodeReady,
					Status: apiv1.ConditionTrue,
				},
			},
		},
	}

	ctx := context.Background()
	// Create the node in fake client / informer
	_, err = kubeClient.CoreV1().Nodes().Create(ctx, upgradingNode, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create node: %v", err)
	}

	// Wait for the add event to propagate and clear it from the queue
	ensureNodeEnqueue(t, "upgrading-node", controller)

	// Now update the node to remove the drain label (so it becomes ready)
	readyNode := upgradingNode.DeepCopy()
	delete(readyNode.Labels, utils.GKECurrentOperationLabel)

	_, err = kubeClient.CoreV1().Nodes().Update(ctx, readyNode, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("failed to update node: %v", err)
	}

	// This update transitions the node from:
	// - CandidateAndUnreadyNodesFilter: Selected=False -> Selected=True (Change!)
	// - CandidateNodesFilter: Selected=True -> Selected=True (No Change)
	// Since includeDrainNodesL4Local is true, if we only check CandidateNodesFilter,
	// we will not enqueue this node update.
	// We want to verify that the node IS enqueued (because we also check CandidateAndUnreadyNodesFilter).
	ensureNodeEnqueue(t, "upgrading-node", controller)

	// Second scenario: verify CandidateAndDrainingNodesFilter detects a change
	// that CandidateAndUnreadyNodesFilter misses.
	//
	// A node carrying both the drain label and the exclude-from-external-load-balancers
	// label is rejected by every filter (drain exclusion and balancer exclusion both
	// apply). When the exclude-balancer label is removed while the drain label is kept:
	//   - CandidateAndUnreadyNodesFilter: false → false (drain label still blocks it)
	//   - CandidateAndDrainingNodesFilter: false → true  (exclude-balancer gone; drain tolerated)
	// Only CandidateAndDrainingNodesFilter detects the change, so removing it from
	// the filter set would cause this enqueue to be missed.
	drainExcludedNode := &apiv1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "drain-excluded-node",
			Labels: map[string]string{
				utils.GKECurrentOperationLabel:     utils.NodeDrain,
				utils.LabelNodeRoleExcludeBalancer: "true",
				utils.LabelNodeSubnet:              "default",
			},
		},
		Spec: apiv1.NodeSpec{
			ProviderID: "gce://foo-project/zone1/drain-excluded-node",
			PodCIDR:    "10.100.2.0/24",
		},
		Status: apiv1.NodeStatus{
			Conditions: []apiv1.NodeCondition{
				{Type: apiv1.NodeReady, Status: apiv1.ConditionTrue},
			},
		},
	}
	_, err = kubeClient.CoreV1().Nodes().Create(ctx, drainExcludedNode, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create drain-excluded-node: %v", err)
	}
	ensureNodeEnqueue(t, "drain-excluded-node", controller)

	// Remove only the exclude-balancer label; keep the drain label.
	drainOnlyNode := drainExcludedNode.DeepCopy()
	delete(drainOnlyNode.Labels, utils.LabelNodeRoleExcludeBalancer)
	_, err = kubeClient.CoreV1().Nodes().Update(ctx, drainOnlyNode, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("failed to update drain-excluded-node: %v", err)
	}
	// CandidateAndDrainingNodesFilter sees false→true; CandidateAndUnreadyNodesFilter
	// stays false→false (drain label still present). The enqueue must happen via the
	// drain filter — if that filter were missing from the set the queue would stay empty.
	ensureNodeEnqueue(t, "drain-excluded-node", controller)
}

func TestControllerNEGBinding(t *testing.T) {
	oldFlag := flags.F.EnableMultiSubnetClusterPhase1
	flags.F.EnableMultiSubnetClusterPhase1 = true
	defer func() { flags.F.EnableMultiSubnetClusterPhase1 = oldFlag }()

	kubeClient := fake.NewSimpleClientset()
	fakeNBClient := negbindingfake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	if err := negtypes.MockContainerService(testContext.Cloud); err != nil {
		t.Fatalf("failed to mock container service: %v", err)
	}

	negBindingInformer := informernegbinding.NewNetworkEndpointGroupBindingInformer(fakeNBClient, "", 0, utils.NewNamespaceIndexer())
	_ = negBindingInformer.AddIndexers(cache.Indexers{ServiceKeyIndex: ServiceKeyIndexFunc})

	zoneGetter, err := zonegetter.NewFakeZoneGetter(testContext.NodeInformer, zonegetter.FakeNodeTopologyInformer(), defaultTestSubnetURL, false)
	if err != nil {
		t.Fatalf("failed to create fake zone getter: %v", err)
	}

	controller, err := NewController(
		kubeClient,
		testContext.SvcNegClient,
		fakeNBClient,
		kubeClient,
		testContext.KubeSystemUID,
		testContext.IngressInformer,
		testContext.ServiceInformer,
		testContext.PodInformer,
		testContext.NodeInformer,
		testContext.EndpointSliceInformer,
		testContext.SvcNegInformer,
		negBindingInformer,
		testContext.NetworkInformer,
		testContext.GKENetworkParamSetInformer,
		testContext.NodeTopologyInformer,
		func() bool { return true },
		testContext.L4Namer,
		defaultBackend,
		negtypes.NewAdapterWithNetwork(testContext.Cloud, "default-network", defaultTestSubnetURL, testContext.NegMetrics),
		zoneGetter,
		testContext.NegNamer,
		testContext.ResyncPeriod,
		testContext.ResyncPeriod,
		testContext.NumGCWorkers,
		false, false, false,
		testContext.EnableDualStackNEG,
		testContext.EnableIPv6NodeNEGEndpoints,
		labels.PodLabelPropagationConfig{},
		true, false, false, false, true, true, false,
		make(<-chan struct{}),
		klog.TODO(),
		testContext.NegMetrics,
		metricscollector.FakeSyncerMetrics(),
	)
	if err != nil {
		t.Fatalf("failed to create test controller: %v", err)
	}

	expectedClusterURL := "https://container.googleapis.com/v1/projects/test-project/locations/us-central1-b/clusters/Test-Cluster-Name"
	if got := controller.manager.(*syncerManager).clusterURL; got != expectedClusterURL {
		t.Errorf("syncerManager.clusterURL = %q, want %q", got, expectedClusterURL)
	}
	if got := controller.negBindingManager.clusterURL; got != expectedClusterURL {
		t.Errorf("negBindingManager.clusterURL = %q, want %q", got, expectedClusterURL)
	}

	svc := &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "svc1"},
		Spec: apiv1.ServiceSpec{
			Ports: []apiv1.ServicePort{{Port: 80, TargetPort: intstr.FromInt(8080)}},
		},
	}
	_ = testContext.ServiceInformer.GetIndexer().Add(svc)
	_, _ = kubeClient.CoreV1().Services("ns1").Create(context.Background(), svc, metav1.CreateOptions{})

	binding := &negbindingv1beta1.NetworkEndpointGroupBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "binding1"},
		Spec: negbindingv1beta1.NetworkEndpointGroupBindingSpec{
			BackendRef: &negbindingv1beta1.BackendRefConfig{
				Kind: negbindingv1beta1.ServiceKind,
				Name: "svc1",
				Port: 80,
			},
			NetworkEndpointGroups: []negbindingv1beta1.SpecNegRef{
				{Name: "neg-1", Subnet: "default", Zones: []string{"us-central1-a"}},
			},
		},
	}
	_ = negBindingInformer.GetIndexer().Add(binding)
	_, err = fakeNBClient.NetworkingV1beta1().NetworkEndpointGroupBindings("ns1").Create(context.Background(), binding, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create binding in fake client: %v", err)
	}

	err = controller.processNEGBinding("ns1/binding1")
	if err != nil {
		t.Fatalf("processNEGBinding failed: %v", err)
	}

	if controller.negBindingManager == nil {
		t.Fatalf("expected negBindingManager to be initialized")
	}

	controller.negBindingManager.mu.Lock()
	syncerCount := len(controller.negBindingManager.syncerMap)
	controller.negBindingManager.mu.Unlock()

	if syncerCount != 1 {
		t.Errorf("expected 1 syncer in negBindingManager, got %d", syncerCount)
	}

	// Update service to have standalone NEG annotations and process service update
	svcWithNEG := &apiv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "ns1",
			Name:        "svc1",
			Annotations: map[string]string{negannotation.NEGAnnotationKey: `{"exposed_ports":{"80":{}}}`},
		},
		Spec: apiv1.ServiceSpec{
			Ports: []apiv1.ServicePort{{Port: 80, TargetPort: intstr.FromInt(8080)}},
		},
	}
	_ = testContext.ServiceInformer.GetIndexer().Update(svcWithNEG)
	_, _ = kubeClient.CoreV1().Services("ns1").Update(context.Background(), svcWithNEG, metav1.UpdateOptions{})

	err = controller.processService("ns1/svc1")
	if err != nil {
		t.Fatalf("processService failed for service with standalone NEG: %v", err)
	}

	controller.negBindingManager.mu.Lock()
	syncerCount = len(controller.negBindingManager.syncerMap)
	controller.negBindingManager.mu.Unlock()

	if syncerCount != 1 {
		t.Errorf("expected 1 syncer in negBindingManager after processService on standalone NEG service, got %d", syncerCount)
	}
}

type fakeClusterURLCloud struct {
	negtypes.NetworkEndpointGroupCloud
	projectID            string
	region               string
	localZone            string
	containerAPIEndpoint string
}

func (f *fakeClusterURLCloud) ProjectID() string            { return f.projectID }
func (f *fakeClusterURLCloud) Region() string               { return f.region }
func (f *fakeClusterURLCloud) LocalZone() string            { return f.localZone }
func (f *fakeClusterURLCloud) ContainerAPIEndpoint() string { return f.containerAPIEndpoint }

func TestBuildClusterURL(t *testing.T) {
	oldClusterName := flags.F.GKEClusterName
	oldClusterType := flags.F.GKEClusterType
	defer func() {
		flags.F.GKEClusterName = oldClusterName
		flags.F.GKEClusterType = oldClusterType
	}()

	testCases := []struct {
		desc        string
		cloud       negtypes.NetworkEndpointGroupCloud
		clusterVals *gce.TestClusterValues
		clusterName string
		clusterType string
		mockAPI     bool
		want        string
		wantErr     bool
	}{
		{
			desc:    "nil cloud returns error",
			wantErr: true,
		},
		{
			desc: "zonal cluster via cloudProviderAdapter",
			clusterVals: &gce.TestClusterValues{
				ProjectID: "test-project",
				Region:    "us-central1",
				ZoneName:  "us-central1-a",
			},
			clusterName: "test-cluster",
			clusterType: "ZONAL",
			mockAPI:     true,
			want:        "https://container.googleapis.com/v1/projects/test-project/locations/us-central1-a/clusters/test-cluster",
		},
		{
			desc: "regional cluster via cloudProviderAdapter",
			clusterVals: &gce.TestClusterValues{
				ProjectID: "test-project",
				Region:    "us-central1",
				ZoneName:  "us-central1-a",
			},
			clusterName: "test-cluster",
			clusterType: "REGIONAL",
			mockAPI:     true,
			want:        "https://container.googleapis.com/v1/projects/test-project/locations/us-central1/clusters/test-cluster",
		},
		{
			desc: "staging container API endpoint with trailing slash",
			cloud: &fakeClusterURLCloud{
				projectID:            "test-project",
				region:               "us-central1",
				localZone:            "us-central1-a",
				containerAPIEndpoint: "https://staging-container.sandbox.googleapis.com/",
			},
			clusterName: "test-cluster",
			clusterType: "REGIONAL",
			want:        "https://staging-container.sandbox.googleapis.com/v1/projects/test-project/locations/us-central1/clusters/test-cluster",
		},
		{
			desc: "empty container API endpoint returns error",
			clusterVals: &gce.TestClusterValues{
				ProjectID: "test-project",
				Region:    "us-central1",
				ZoneName:  "us-central1-a",
			},
			clusterName: "test-cluster",
			clusterType: "REGIONAL",
			mockAPI:     false,
			wantErr:     true,
		},
		{
			desc: "empty project ID returns error",
			clusterVals: &gce.TestClusterValues{
				ProjectID: "",
				Region:    "us-central1",
				ZoneName:  "us-central1-a",
			},
			clusterName: "test-cluster",
			clusterType: "REGIONAL",
			mockAPI:     true,
			wantErr:     true,
		},
		{
			desc: "empty regional location returns error",
			clusterVals: &gce.TestClusterValues{
				ProjectID: "test-project",
				Region:    "",
				ZoneName:  "us-central1-a",
			},
			clusterName: "test-cluster",
			clusterType: "REGIONAL",
			mockAPI:     true,
			wantErr:     true,
		},
		{
			desc: "empty zonal location returns error",
			clusterVals: &gce.TestClusterValues{
				ProjectID: "test-project",
				Region:    "us-central1",
				ZoneName:  "",
			},
			clusterName: "test-cluster",
			clusterType: "ZONAL",
			mockAPI:     true,
			wantErr:     true,
		},
		{
			desc: "empty cluster name returns error",
			clusterVals: &gce.TestClusterValues{
				ProjectID: "test-project",
				Region:    "us-central1",
				ZoneName:  "us-central1-a",
			},
			clusterName: "",
			clusterType: "REGIONAL",
			mockAPI:     true,
			wantErr:     true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			flags.F.GKEClusterName = tc.clusterName
			flags.F.GKEClusterType = tc.clusterType

			cloud := tc.cloud
			if cloud == nil && tc.clusterVals != nil {
				fakeGCE := gce.NewFakeGCECloud(*tc.clusterVals)
				if tc.mockAPI {
					if err := negtypes.MockContainerService(fakeGCE); err != nil {
						t.Fatalf("failed to mock container service: %v", err)
					}
				}
				cloud = negtypes.NewAdapter(fakeGCE, negtypes.NoopMetricsCollector{})
			}

			got, err := buildClusterURL(cloud)
			if (err != nil) != tc.wantErr {
				t.Fatalf("buildClusterURL() error = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Errorf("buildClusterURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNEGBindingUpdateRequiresSync(t *testing.T) {
	defaultSubnet := "https://www.googleapis.com/compute/v1/projects/mock-project/regions/us-central1/subnetworks/default"
	subnet2 := "https://www.googleapis.com/compute/v1/projects/mock-project/regions/us-central1/subnetworks/subnet-2"
	neg1ZoneA := "https://www.googleapis.com/compute/v1/projects/mock-project/zones/us-central1-a/networkEndpointGroups/neg-1"
	neg1ZoneB := "https://www.googleapis.com/compute/v1/projects/mock-project/zones/us-central1-b/networkEndpointGroups/neg-1"
	neg2ZoneA := "https://www.googleapis.com/compute/v1/projects/mock-project/zones/us-central1-a/networkEndpointGroups/neg-2"

	baseBinding := &negbindingv1beta1.NetworkEndpointGroupBinding{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:  "ns1",
			Name:       "binding1",
			UID:        types.UID("uid-1"),
			Generation: 1,
		},
		Spec: negbindingv1beta1.NetworkEndpointGroupBindingSpec{
			BackendRef: &negbindingv1beta1.BackendRefConfig{
				Kind: negbindingv1beta1.ServiceKind,
				Name: "svc1",
				Port: 80,
			},
			NetworkEndpointGroups: []negbindingv1beta1.SpecNegRef{
				{Name: "neg-1", Subnet: "default", Zones: []string{"us-central1-a"}},
			},
		},
		Status: negbindingv1beta1.NetworkEndpointGroupBindingStatus{
			NetworkEndpointGroups: []negbindingv1beta1.StatusNegRef{
				{ResourceURL: neg1ZoneA, SubnetURL: defaultSubnet},
			},
		},
	}

	now := metav1.Now()
	later := metav1.NewTime(now.Add(10 * time.Second))

	finalizerAdded := baseBinding.DeepCopy()
	finalizerAdded.Finalizers = []string{NEGBindingFinalizer}

	uidChanged := baseBinding.DeepCopy()
	uidChanged.UID = types.UID("uid-2")

	generationBumped := baseBinding.DeepCopy()
	generationBumped.Generation = 2

	statusOnlyUpdated := baseBinding.DeepCopy()
	statusOnlyUpdated.Status.LastSyncTime = later
	statusOnlyUpdated.Status.Conditions = []negbindingv1beta1.Condition{
		{Type: "NegSynced", Status: metav1.ConditionFalse, Reason: "NegSyncFailed"},
	}

	emptyStatusBinding := baseBinding.DeepCopy()
	emptyStatusBinding.Status.NetworkEndpointGroups = nil

	emptyStatusLater := emptyStatusBinding.DeepCopy()
	emptyStatusLater.Status.LastSyncTime = later

	statusNEGAdded := emptyStatusBinding.DeepCopy()
	statusNEGAdded.Status.NetworkEndpointGroups = []negbindingv1beta1.StatusNegRef{
		{ResourceURL: neg2ZoneA, SubnetURL: defaultSubnet},
	}

	statusSubnetChanged := baseBinding.DeepCopy()
	statusSubnetChanged.Status.NetworkEndpointGroups = []negbindingv1beta1.StatusNegRef{
		{ResourceURL: neg1ZoneA, SubnetURL: subnet2},
	}

	multiZoneStatus := baseBinding.DeepCopy()
	multiZoneStatus.Status.NetworkEndpointGroups = []negbindingv1beta1.StatusNegRef{
		{ResourceURL: neg1ZoneA, SubnetURL: defaultSubnet},
		{ResourceURL: neg1ZoneB, SubnetURL: defaultSubnet},
	}

	multiSubnetStatus := baseBinding.DeepCopy()
	multiSubnetStatus.Status.NetworkEndpointGroups = []negbindingv1beta1.StatusNegRef{
		{ResourceURL: neg1ZoneA, SubnetURL: defaultSubnet},
		{ResourceURL: neg2ZoneA, SubnetURL: subnet2},
	}
	multiSubnetReordered := baseBinding.DeepCopy()
	multiSubnetReordered.Status.NetworkEndpointGroups = []negbindingv1beta1.StatusNegRef{
		{ResourceURL: neg2ZoneA, SubnetURL: subnet2},
		{ResourceURL: neg1ZoneA, SubnetURL: defaultSubnet},
	}
	multiSubnetDrainedOne := multiSubnetStatus.DeepCopy()
	multiSubnetDrainedOne.Status.NetworkEndpointGroups = []negbindingv1beta1.StatusNegRef{
		{ResourceURL: neg2ZoneA, SubnetURL: subnet2},
	}

	sameNameTwoSubnets := baseBinding.DeepCopy()
	sameNameTwoSubnets.Status.NetworkEndpointGroups = []negbindingv1beta1.StatusNegRef{
		{ResourceURL: neg1ZoneA, SubnetURL: defaultSubnet},
		{ResourceURL: neg1ZoneB, SubnetURL: subnet2},
	}
	sameNameOneSubnetLeft := sameNameTwoSubnets.DeepCopy()
	sameNameOneSubnetLeft.Status.NetworkEndpointGroups = []negbindingv1beta1.StatusNegRef{
		{ResourceURL: neg1ZoneB, SubnetURL: subnet2},
	}

	invalidStatusBinding := baseBinding.DeepCopy()
	invalidStatusBinding.Status.NetworkEndpointGroups = []negbindingv1beta1.StatusNegRef{
		{ResourceURL: "not-a-valid-url", SubnetURL: defaultSubnet},
	}
	invalidStatusLater := invalidStatusBinding.DeepCopy()
	invalidStatusLater.Status.LastSyncTime = later

	specUpdated := baseBinding.DeepCopy()
	specUpdated.Generation = 2
	specUpdated.Spec.NetworkEndpointGroups[0].Zones = []string{"us-central1-a", "us-central1-b"}

	specUpdatedSameGeneration := baseBinding.DeepCopy()
	specUpdatedSameGeneration.Spec.NetworkEndpointGroups[0].Zones = []string{"us-central1-a", "us-central1-b"}

	deletingWithNEGs := baseBinding.DeepCopy()
	deletingWithNEGs.DeletionTimestamp = &now

	deletingWithEmptyStatus := emptyStatusBinding.DeepCopy()
	deletingWithEmptyStatus.DeletionTimestamp = &now

	deletingStatusUpdatedStillWithNEGs := deletingWithNEGs.DeepCopy()
	deletingStatusUpdatedStillWithNEGs.Status.LastSyncTime = later

	deletingMultiNEG := multiSubnetStatus.DeepCopy()
	deletingMultiNEG.DeletionTimestamp = &now
	deletingMultiNEGDrainedOne := multiSubnetDrainedOne.DeepCopy()
	deletingMultiNEGDrainedOne.DeletionTimestamp = &now

	deletingDrained := deletingWithNEGs.DeepCopy()
	deletingDrained.Status.NetworkEndpointGroups = nil

	testCases := []struct {
		desc string
		old  *negbindingv1beta1.NetworkEndpointGroupBinding
		cur  *negbindingv1beta1.NetworkEndpointGroupBinding
		want bool
	}{
		{
			desc: "periodic resync (identical object) does not require sync",
			old:  baseBinding,
			cur:  baseBinding,
			want: false,
		},
		{
			desc: "metadata-only change (ensureFinalizer adds finalizer) does not require sync",
			old:  baseBinding,
			cur:  finalizerAdded,
			want: false,
		},
		{
			desc: "active binding finalizer removed requires sync",
			old:  finalizerAdded,
			cur:  baseBinding,
			want: true,
		},
		{
			desc: "status-only update (e.g. LastSyncTime or Conditions) does not require sync",
			old:  baseBinding,
			cur:  statusOnlyUpdated,
			want: false,
		},
		{
			desc: "UID change with identical Spec requires sync",
			old:  baseBinding,
			cur:  uidChanged,
			want: true,
		},
		{
			desc: "Generation increment with identical Spec requires sync",
			old:  baseBinding,
			cur:  generationBumped,
			want: true,
		},
		{
			desc: "status-only update with empty Status.NetworkEndpointGroups does not require sync",
			old:  emptyStatusBinding,
			cur:  emptyStatusLater,
			want: false,
		},
		{
			desc: "status NEG added while active requires sync",
			old:  emptyStatusBinding,
			cur:  statusNEGAdded,
			want: true,
		},
		{
			desc: "partial multi-zone drain removing a zone requires sync",
			old:  multiZoneStatus,
			cur:  baseBinding,
			want: true,
		},
		{
			desc: "reordered status NEGs with identical entries does not require sync",
			old:  multiSubnetStatus,
			cur:  multiSubnetReordered,
			want: false,
		},
		{
			desc: "same-length status NEG replaced at same location requires sync",
			old:  baseBinding,
			cur:  statusNEGAdded,
			want: true,
		},
		{
			desc: "same-length status NEG subnet URL changed requires sync",
			old:  baseBinding,
			cur:  statusSubnetChanged,
			want: true,
		},
		{
			desc: "active binding status NEG removed (drained old NEG) requires sync",
			old:  baseBinding,
			cur:  emptyStatusBinding,
			want: true,
		},
		{
			desc: "active binding removes one of multiple NEGs across subnets requires sync",
			old:  multiSubnetStatus,
			cur:  multiSubnetDrainedOne,
			want: true,
		},
		{
			desc: "active binding removes one subnet sharing same NEG name requires sync",
			old:  sameNameTwoSubnets,
			cur:  sameNameOneSubnetLeft,
			want: true,
		},
		{
			desc: "unchanged unparseable status URL does not require sync",
			old:  invalidStatusBinding,
			cur:  invalidStatusLater,
			want: false,
		},
		{
			desc: "removed unparseable status URL requires sync",
			old:  invalidStatusBinding,
			cur:  emptyStatusBinding,
			want: true,
		},
		{
			desc: "spec change with Generation increment requires sync",
			old:  baseBinding,
			cur:  specUpdated,
			want: true,
		},
		{
			desc: "spec change without Generation increment does not require sync",
			old:  baseBinding,
			cur:  specUpdatedSameGeneration,
			want: false,
		},
		{
			desc: "deletion started (DeletionTimestamp set) requires sync",
			old:  baseBinding,
			cur:  deletingWithNEGs,
			want: true,
		},
		{
			desc: "deletion started with empty Status.NetworkEndpointGroups requires sync",
			old:  emptyStatusBinding,
			cur:  deletingWithEmptyStatus,
			want: true,
		},
		{
			desc: "status update during deletion while NEGs still present does not require sync",
			old:  deletingWithNEGs,
			cur:  deletingStatusUpdatedStillWithNEGs,
			want: false,
		},
		{
			desc: "partial drain during deletion removing one NEG requires sync",
			old:  deletingMultiNEG,
			cur:  deletingMultiNEGDrainedOne,
			want: true,
		},
		{
			desc: "draining completed during deletion (Status.NetworkEndpointGroups cleared) requires sync",
			old:  deletingWithNEGs,
			cur:  deletingDrained,
			want: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := negBindingUpdateRequiresSync(tc.old, tc.cur); got != tc.want {
				t.Errorf("negBindingUpdateRequiresSync() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestL4StandaloneNEGPreprovisioningController(t *testing.T) {
	oldEnableL4StandaloneNEGs := flags.F.EnableL4StandaloneNEGs
	oldEnableL4Preprov := flags.F.EnableL4StandaloneNEGPreprovisioning
	oldEnableL7Preprov := flags.F.EnableNEGPreprovisioning
	defer func() {
		flags.F.EnableL4StandaloneNEGs = oldEnableL4StandaloneNEGs
		flags.F.EnableL4StandaloneNEGPreprovisioning = oldEnableL4Preprov
		flags.F.EnableNEGPreprovisioning = oldEnableL7Preprov
	}()

	flags.F.EnableL4StandaloneNEGs = true
	flags.F.EnableL4StandaloneNEGPreprovisioning = true
	flags.F.EnableNEGPreprovisioning = false

	kubeClient := fake.NewSimpleClientset()
	controller, err := newTestController(kubeClient)
	if err != nil {
		t.Fatalf("failed to create test controller: %v", err)
	}
	defer controller.stop()
	controller.runL4ForILB = true
	controller.runL4ForNetLB = true

	recorder := record.NewFakeRecorder(10)
	controller.recorder = recorder
	controller.cloud = negtypes.NewFakeNetworkEndpointGroupCloud(defaultTestSubnetURL, defaultNetwork.NetworkURL)

	// Leave nodes only in TestZone1.
	for _, z := range []string{negtypes.TestZone2, negtypes.TestZone3, negtypes.TestZone4} {
		zonegetter.DeleteFakeNodesInZone(t, z, controller.zoneGetter)
	}

	t.Run("standalone service merges preprovisioning zones into neg-status and increments metric", func(t *testing.T) {
		svc := newL4LBServiceWithLoadBalancerClass(controller, l4annotations.StandalonePassthroughNegLoadBalancerClass)
		svc.Name = "standalone-preprov-svc"
		svc.Annotations[l4annotations.StandalonePassthroughLBNegZonesKey] = fmt.Sprintf("%s,%s", negtypes.TestZone2, negtypes.TestZone3)
		if _, err := kubeClient.CoreV1().Services(svc.Namespace).Create(context.Background(), svc, metav1.CreateOptions{}); err != nil {
			t.Fatalf("failed to create service: %v", err)
		}
		controller.serviceLister.Add(svc)

		portInfoMap := make(negtypes.PortInfoMap)
		negUsage := metricscollector.NegServiceState{}
		if err := controller.mergeVmIpNEGsPortInfo(svc, types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}, portInfoMap, &negUsage, defaultNetwork, true); err != nil {
			t.Fatalf("mergeVmIpNEGsPortInfo() error = %v", err)
		}
		if negUsage.PreprovisionedNeg != 1 {
			t.Errorf("negUsage.PreprovisionedNeg = %d, want 1", negUsage.PreprovisionedNeg)
		}

		if err := controller.syncNegStatusAnnotation(svc.Namespace, svc.Name, portInfoMap); err != nil {
			t.Fatalf("syncNegStatusAnnotation() error = %v", err)
		}
		updatedSvc, err := kubeClient.CoreV1().Services(svc.Namespace).Get(context.Background(), svc.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get updated service: %v", err)
		}
		negStatus, found, err := negannotation.FromService(updatedSvc).NEGStatus()
		if err != nil || !found {
			t.Fatalf("NEGStatus() found=%v, err=%v", found, err)
		}
		wantZones := sets.New(negtypes.TestZone1, negtypes.TestZone2, negtypes.TestZone3)
		if !sets.New(negStatus.Zones...).Equal(wantZones) {
			t.Errorf("neg-status zones = %v, want %v", negStatus.Zones, sets.List(wantZones))
		}
	})

	t.Run("invalid zones annotation falls back to node zones and emits warning event", func(t *testing.T) {
		svc := newL4LBServiceWithLoadBalancerClass(controller, l4annotations.StandalonePassthroughNegLoadBalancerClass)
		svc.Name = "standalone-invalid-preprov-svc"
		svc.Annotations[l4annotations.StandalonePassthroughLBNegZonesKey] = "us-east1-b"
		if _, err := kubeClient.CoreV1().Services(svc.Namespace).Create(context.Background(), svc, metav1.CreateOptions{}); err != nil {
			t.Fatalf("failed to create service: %v", err)
		}
		controller.serviceLister.Add(svc)

		portInfoMap := make(negtypes.PortInfoMap)
		negUsage := metricscollector.NegServiceState{}
		if err := controller.mergeVmIpNEGsPortInfo(svc, types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}, portInfoMap, &negUsage, defaultNetwork, true); err != nil {
			t.Fatalf("mergeVmIpNEGsPortInfo() error = %v", err)
		}

		if err := controller.syncNegStatusAnnotation(svc.Namespace, svc.Name, portInfoMap); err != nil {
			t.Fatalf("syncNegStatusAnnotation() error = %v", err)
		}
		updatedSvc, err := kubeClient.CoreV1().Services(svc.Namespace).Get(context.Background(), svc.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get updated service: %v", err)
		}
		negStatus, found, err := negannotation.FromService(updatedSvc).NEGStatus()
		if err != nil || !found {
			t.Fatalf("NEGStatus() found=%v, err=%v", found, err)
		}
		wantZones := sets.New(negtypes.TestZone1)
		if !sets.New(negStatus.Zones...).Equal(wantZones) {
			t.Errorf("neg-status zones = %v, want %v", negStatus.Zones, sets.List(wantZones))
		}

		var gotEvent string
		select {
		case gotEvent = <-recorder.Events:
		default:
			t.Fatalf("expected warning event IgnoreZonePreprovisioningAnnotation, got none")
		}
		if !strings.Contains(gotEvent, apiv1.EventTypeWarning) || !strings.Contains(gotEvent, "IgnoreZonePreprovisioningAnnotation") {
			t.Errorf("got event %q, want warning event with IgnoreZonePreprovisioningAnnotation", gotEvent)
		}
	})

	t.Run("non-standalone ILB service ignores standalone preprovisioning zones annotation", func(t *testing.T) {
		svc := newL4LBServiceWithLoadBalancerClass(controller, l4annotations.RegionalInternalLoadBalancerClass)
		svc.Name = "ilb-svc-with-standalone-zones"
		svc.Finalizers = append(svc.Finalizers, common.ILBFinalizerV2)
		svc.Annotations[l4annotations.StandalonePassthroughLBNegZonesKey] = "*"
		if _, err := kubeClient.CoreV1().Services(svc.Namespace).Create(context.Background(), svc, metav1.CreateOptions{}); err != nil {
			t.Fatalf("failed to create service: %v", err)
		}
		controller.serviceLister.Add(svc)

		portInfoMap := make(negtypes.PortInfoMap)
		negUsage := metricscollector.NegServiceState{}
		if err := controller.mergeVmIpNEGsPortInfo(svc, types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}, portInfoMap, &negUsage, defaultNetwork, true); err != nil {
			t.Fatalf("mergeVmIpNEGsPortInfo() error = %v", err)
		}
		if negUsage.PreprovisionedNeg != 0 {
			t.Errorf("negUsage.PreprovisionedNeg = %d, want 0", negUsage.PreprovisionedNeg)
		}

		if err := controller.syncNegStatusAnnotation(svc.Namespace, svc.Name, portInfoMap); err != nil {
			t.Fatalf("syncNegStatusAnnotation() error = %v", err)
		}
		updatedSvc, err := kubeClient.CoreV1().Services(svc.Namespace).Get(context.Background(), svc.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get updated service: %v", err)
		}
		negStatus, found, err := negannotation.FromService(updatedSvc).NEGStatus()
		if err != nil || !found {
			t.Fatalf("NEGStatus() found=%v, err=%v", found, err)
		}
		wantZones := sets.New(negtypes.TestZone1)
		if !sets.New(negStatus.Zones...).Equal(wantZones) {
			t.Errorf("neg-status zones = %v, want %v", negStatus.Zones, sets.List(wantZones))
		}
	})

	t.Run("non-LoadBalancer service with standalone class ignores standalone preprovisioning zones annotation", func(t *testing.T) {
		svc := newL4LBServiceWithLoadBalancerClass(controller, l4annotations.StandalonePassthroughNegLoadBalancerClass)
		svc.Name = "clusterip-svc-with-standalone-zones"
		svc.Spec.Type = apiv1.ServiceTypeClusterIP
		svc.Annotations[l4annotations.StandalonePassthroughLBNegZonesKey] = "*"
		if _, err := kubeClient.CoreV1().Services(svc.Namespace).Create(context.Background(), svc, metav1.CreateOptions{}); err != nil {
			t.Fatalf("failed to create service: %v", err)
		}
		controller.serviceLister.Add(svc)

		portInfoMap := negtypes.NewPortInfoMap(svc.Namespace, svc.Name, negtypes.NewSvcPortTupleSet(negtypes.SvcPortTuple{Port: 80, TargetPort: "80"}), controller.namer, true, nil, defaultNetwork)
		if err := controller.syncNegStatusAnnotation(svc.Namespace, svc.Name, portInfoMap); err != nil {
			t.Fatalf("syncNegStatusAnnotation() error = %v", err)
		}
		updatedSvc, err := kubeClient.CoreV1().Services(svc.Namespace).Get(context.Background(), svc.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get updated service: %v", err)
		}
		negStatus, found, err := negannotation.FromService(updatedSvc).NEGStatus()
		if err != nil || !found {
			t.Fatalf("NEGStatus() found=%v, err=%v", found, err)
		}
		wantZones := sets.New(negtypes.TestZone1)
		if !sets.New(negStatus.Zones...).Equal(wantZones) {
			t.Errorf("neg-status zones = %v, want %v", negStatus.Zones, sets.List(wantZones))
		}
	})
}

func TestInitializeDesiredStateProtectsActiveServicesFromGC(t *testing.T) {
	t.Parallel()

	kubeClient := fake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	controller, err := newTestControllerWithParamsAndContext(kubeClient, testContext, true, false)
	if err != nil {
		t.Fatalf("failed to create test controller: %v", err)
	}
	defer controller.stop()

	mgr := controller.manager.(*syncerManager)
	recorder := record.NewFakeRecorder(10)
	controller.recorder = recorder

	// 1. Standalone NEG Service.
	standaloneSvc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      "standalone-svc",
			Annotations: map[string]string{
				negannotation.NEGAnnotationKey: `{"exposed_ports":{"80":{}}}`,
			},
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt(8080)}},
		},
	}
	controller.serviceLister.Add(standaloneSvc)
	standaloneNegName := controller.namer.NEG(standaloneSvc.Namespace, standaloneSvc.Name, 80)

	// 2. Ingress NEG Service.
	ingressSvc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      "ingress-svc",
			Annotations: map[string]string{
				negannotation.NEGAnnotationKey: `{"ingress":true}`,
			},
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt(8080)}},
		},
	}
	controller.serviceLister.Add(ingressSvc)
	controller.ingressLister.Add(&networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      "app-ingress",
		},
		Spec: networkingv1.IngressSpec{
			Rules: []networkingv1.IngressRule{{
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path: "/",
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: ingressSvc.Name,
									Port: networkingv1.ServiceBackendPort{Number: 80},
								},
							},
						}},
					},
				},
			}},
		},
	})
	ingressNegName := controller.namer.NEG(ingressSvc.Namespace, ingressSvc.Name, 80)

	// 3. Default backend Service qualified by an L7 ILB Ingress with no DefaultBackend.
	controller.serviceLister.Add(defaultBackendService)
	controller.ingressLister.Add(&networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      "ilb-ingress",
			Annotations: map[string]string{
				annotations.IngressClassKey: annotations.GceL7ILBIngressClass,
			},
		},
	})
	defaultBackendNegName := controller.namer.NEG(defaultBackendService.Namespace, defaultBackendService.Name, 80)

	// 4. L4 ILB VM_IP Service with v2 finalizer.
	l4Svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      "ilb-svc",
			Annotations: map[string]string{
				l4annotations.ServiceAnnotationLoadBalancerType: string(l4annotations.LBTypeInternal),
			},
			Finalizers: []string{common.ILBFinalizerV2},
		},
		Spec: v1.ServiceSpec{
			Type:  v1.ServiceTypeLoadBalancer,
			Ports: []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt(8080)}},
		},
	}
	controller.serviceLister.Add(l4Svc)
	l4NegName := controller.l4Namer.L4Backend(l4Svc.Namespace, l4Svc.Name)

	// 5. Existing Service without any NEG config (orphaned SvcNEG CR).
	noNegSvc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      "plain-svc",
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt(8080)}},
		},
	}
	controller.serviceLister.Add(noNegSvc)
	noNegSvcNegName := controller.namer.NEG(noNegSvc.Namespace, noNegSvc.Name, 80)

	// 6. Deleted Service (not in serviceLister, orphaned SvcNEG CR).
	deletedSvcNegName := controller.namer.NEG(testServiceNamespace, "deleted-svc", 80)

	// 7. L4 ILB Service without ILBFinalizerV2 (must not be added to desired state or emit events).
	l4NoFinalizerSvc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      "ilb-svc-no-finalizer",
			Annotations: map[string]string{
				l4annotations.ServiceAnnotationLoadBalancerType: string(l4annotations.LBTypeInternal),
			},
		},
		Spec: v1.ServiceSpec{
			Type:  v1.ServiceTypeLoadBalancer,
			Ports: []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt(8080)}},
		},
	}
	controller.serviceLister.Add(l4NoFinalizerSvc)

	type negFixture struct {
		ns      string
		svcName string
		port    string
		negName string
		negType svcnegv1beta1.NetworkEndpointType
		keep    bool
	}
	fixtures := []negFixture{
		{standaloneSvc.Namespace, standaloneSvc.Name, "80", standaloneNegName, svcnegv1beta1.VmIpPortEndpointType, true},
		{ingressSvc.Namespace, ingressSvc.Name, "80", ingressNegName, svcnegv1beta1.VmIpPortEndpointType, true},
		{defaultBackendService.Namespace, defaultBackendService.Name, "80", defaultBackendNegName, svcnegv1beta1.VmIpPortEndpointType, true},
		{l4Svc.Namespace, l4Svc.Name, negtypes.NegCRServicePortVmIp, l4NegName, svcnegv1beta1.VmIpEndpointType, true},
		{noNegSvc.Namespace, noNegSvc.Name, "80", noNegSvcNegName, svcnegv1beta1.VmIpPortEndpointType, false},
		{testServiceNamespace, "deleted-svc", "80", deletedSvcNegName, svcnegv1beta1.VmIpPortEndpointType, false},
	}

	for _, f := range fixtures {
		setupGCNEGAndCR(t, mgr, f.ns, f.svcName, f.port, f.negName, f.negType, []string{negtypes.TestZone1})
	}

	// Pre-populate desired state and run GC without processing any Service via serviceWorker.
	controller.initializeDesiredState()
	select {
	case ev := <-recorder.Events:
		t.Errorf("expected initializeDesiredState() to emit no events, got %q", ev)
	default:
	}
	if _, exists := mgr.svcPortMap[getServiceKey(l4NoFinalizerSvc.Namespace, l4NoFinalizerSvc.Name)]; exists {
		t.Errorf("expected L4 ILB Service without %s finalizer not to be in desired state", common.ILBFinalizerV2)
	}
	controller.gc()

	for _, f := range fixtures {
		_, gceErr := controller.cloud.GetNetworkEndpointGroup(f.negName, negtypes.TestZone1, meta.VersionGA, klog.TODO())
		_, crErr := testContext.SvcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(f.ns).Get(context.Background(), f.negName, metav1.GetOptions{})
		if f.keep {
			if gceErr != nil {
				t.Errorf("expected active GCE NEG %s to survive GC, got err: %v", f.negName, gceErr)
			}
			if crErr != nil {
				t.Errorf("expected active SvcNEG CR %s/%s to survive GC, got err: %v", f.ns, f.negName, crErr)
			}
		} else {
			if !utils.IsNotFoundError(gceErr) {
				t.Errorf("expected orphaned GCE NEG %s to be deleted by GC, got err: %v", f.negName, gceErr)
			}
			if crErr == nil {
				t.Errorf("expected orphaned SvcNEG CR %s/%s to be deleted by GC", f.ns, f.negName)
			}
		}
	}
}

func TestReadOnlyModeSkipsGC(t *testing.T) {
	t.Parallel()

	kubeClient := fake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	controller, err := newTestControllerWithParamsAndContext(kubeClient, testContext, false, true)
	if err != nil {
		t.Fatalf("failed to create read-only test controller: %v", err)
	}
	defer controller.stop()

	mgr := controller.manager.(*syncerManager)
	negName := controller.namer.NEG(testServiceNamespace, "orphan-svc", 80)
	setupGCNEGAndCR(t, mgr, testServiceNamespace, "orphan-svc", "80", negName, svcnegv1beta1.VmIpPortEndpointType, []string{negtypes.TestZone1})

	controller.gc()

	if _, err := controller.cloud.GetNetworkEndpointGroup(negName, negtypes.TestZone1, meta.VersionGA, klog.TODO()); err != nil {
		t.Errorf("expected read-only mode to keep GCE NEG, got err: %v", err)
	}
	if _, err := testContext.SvcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(testServiceNamespace).Get(context.Background(), negName, metav1.GetOptions{}); err != nil {
		t.Errorf("expected read-only mode to keep SvcNEG CR, got err: %v", err)
	}
}

func TestRunReturnsEarlyWhenStopClosedBeforeSync(t *testing.T) {
	t.Parallel()

	kubeClient := fake.NewSimpleClientset()
	testContext := negtypes.NewTestContextWithKubeClient(kubeClient)
	controller, err := newTestControllerWithParamsAndContext(kubeClient, testContext, false, false)
	if err != nil {
		t.Fatalf("failed to create test controller: %v", err)
	}

	stopCh := make(chan struct{})
	close(stopCh)
	controller.stopCh = stopCh
	controller.hasSynced = func() bool { return false }

	// Add an active Service; Run should exit before initializing desired state.
	controller.serviceLister.Add(&v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      "svc-before-sync",
			Annotations: map[string]string{
				negannotation.NEGAnnotationKey: `{"exposed_ports":{"80":{}}}`,
			},
		},
		Spec: v1.ServiceSpec{
			Ports: []v1.ServicePort{{Port: 80, TargetPort: intstr.FromInt(8080)}},
		},
	})

	done := make(chan struct{})
	go func() {
		controller.Run()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Controller.Run() did not return promptly when stopCh was closed before sync")
	}

	mgr := controller.manager.(*syncerManager)
	if len(mgr.svcPortMap) != 0 {
		t.Errorf("expected svcPortMap to stay empty when stopped before sync, got %d entries", len(mgr.svcPortMap))
	}
}

func TestHandleErrGCInProgressRequeuesWithoutWarningEvent(t *testing.T) {
	t.Parallel()

	kubeClient := fake.NewSimpleClientset()
	controller, err := newTestController(kubeClient)
	if err != nil {
		t.Fatalf("failed to create test controller: %v", err)
	}
	defer controller.stop()

	recorder := record.NewFakeRecorder(10)
	controller.recorder = recorder

	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testServiceNamespace,
			Name:      testServiceName,
		},
	}
	controller.serviceLister.Add(svc)
	key := utils.ServiceKeyFunc(svc.Namespace, svc.Name)

	// Pure errNegGCInProgress (both directly wrapped and inside an Aggregate)
	// should requeue without emitting a Warning event.
	for _, tc := range []struct {
		name string
		err  error
	}{
		{
			name: "wrapped",
			err:  fmt.Errorf("NEG test-neg: %w", errNegGCInProgress),
		},
		{
			name: "aggregate",
			err:  utilerrors.NewAggregate([]error{fmt.Errorf("NEG test-neg: %w", errNegGCInProgress)}),
		},
	} {
		controller.serviceQueue.Forget(key)
		controller.handleErr(tc.err, key)
		if got := controller.serviceQueue.NumRequeues(key); got <= 0 {
			t.Errorf("%s: expected key %q to be requeued, got NumRequeues=%d", tc.name, key, got)
		}
		select {
		case ev := <-recorder.Events:
			t.Fatalf("%s: expected no Warning event for errNegGCInProgress, got %q", tc.name, ev)
		default:
		}
	}

	// Mixed errors (errNegGCInProgress + another error) must still emit a Warning event.
	mixedErr := utilerrors.NewAggregate([]error{
		fmt.Errorf("NEG test-neg: %w", errNegGCInProgress),
		fmt.Errorf("unrelated failure"),
	})
	controller.handleErr(mixedErr, key)
	select {
	case ev := <-recorder.Events:
		if !strings.Contains(ev, apiv1.EventTypeWarning) || !strings.Contains(ev, "ProcessServiceFailed") {
			t.Errorf("got event %q, want Warning ProcessServiceFailed", ev)
		}
	default:
		t.Fatal("expected Warning event for mixed error, got none")
	}
}
