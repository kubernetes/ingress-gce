package informerset

import (
	"context"
	"os"
	"testing"
	"time"

	networkclient "github.com/GoogleCloudPlatform/gke-networking-api/client/network/clientset/versioned"
	networkfake "github.com/GoogleCloudPlatform/gke-networking-api/client/network/clientset/versioned/fake"
	nodetopologyclient "github.com/GoogleCloudPlatform/gke-networking-api/client/nodetopology/clientset/versioned"
	nodetopologyfake "github.com/GoogleCloudPlatform/gke-networking-api/client/nodetopology/clientset/versioned/fake"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/ingress-gce/pkg/flags"
	negbindingclient "k8s.io/ingress-gce/pkg/negbinding/client/clientset/versioned"
	negbindingfake "k8s.io/ingress-gce/pkg/negbinding/client/clientset/versioned/fake"
	svcnegclient "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned"
	svcnegfake "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned/fake"
	"k8s.io/ingress-gce/pkg/utils/endpointslices"
	ktesting "k8s.io/klog/v2/ktesting"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	svcnegv1 "k8s.io/ingress-gce/pkg/apis/svcneg/v1beta1"
	"k8s.io/ingress-gce/pkg/test"
)

func TestMain(m *testing.M) {
	// Set once before parallel tests read flags.F.ProviderConfigNameLabelKey in NewInformerSet.
	flags.F.ProviderConfigNameLabelKey = "provider-config-name-label"
	os.Exit(m.Run())
}

// TestNewInformerSet_OptionalClients verifies that optional informers are created
// only when their corresponding CRD clients are provided.
func TestNewInformerSet_OptionalClients(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name             string
		withSvcNeg       bool
		withNEGBinding   bool
		withNetwork      bool
		withNodeTopology bool
		wantSvcNeg       bool
		wantNEGBinding   bool
		wantNetwork      bool
		wantGKEParams    bool
		wantNodeTopology bool
	}{
		{
			name: "no-optional-clients",
		},
		{
			name:             "all-optional-clients",
			withSvcNeg:       true,
			withNEGBinding:   true,
			withNetwork:      true,
			withNodeTopology: true,
			wantSvcNeg:       true,
			wantNEGBinding:   true,
			wantNetwork:      true,
			wantGKEParams:    true,
			wantNodeTopology: true,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			kubeClient := k8sfake.NewSimpleClientset()

			var svcNegClient svcnegclient.Interface
			if tc.withSvcNeg {
				svcNegClient = svcnegfake.NewSimpleClientset()
			}

			var negBindingClient negbindingclient.Interface
			if tc.withNEGBinding {
				negBindingClient = negbindingfake.NewSimpleClientset()
			}

			var netClient networkclient.Interface
			if tc.withNetwork {
				netClient = networkfake.NewSimpleClientset()
			}

			var topoClient nodetopologyclient.Interface
			if tc.withNodeTopology {
				topoClient = nodetopologyfake.NewSimpleClientset()
			}

			inf := NewInformerSet(kubeClient, svcNegClient, negBindingClient, netClient, topoClient, metav1.Duration{Duration: 0})
			if inf == nil {
				t.Fatalf("NewInformerSet returned nil")
			}

			if got := inf.SvcNeg != nil; got != tc.wantSvcNeg {
				t.Errorf("SvcNeg: got %t, want %t", got, tc.wantSvcNeg)
			}
			if got := inf.NEGBinding != nil; got != tc.wantNEGBinding {
				t.Errorf("NEGBinding: got %t, want %t", got, tc.wantNEGBinding)
			}
			if got := inf.Network != nil; got != tc.wantNetwork {
				t.Errorf("Network: got %t, want %t", got, tc.wantNetwork)
			}
			if got := inf.GkeNetworkParams != nil; got != tc.wantGKEParams {
				t.Errorf("GkeNetworkParams: got %t, want %t", got, tc.wantGKEParams)
			}
			if got := inf.NodeTopology != nil; got != tc.wantNodeTopology {
				t.Errorf("NodeTopology: got %t, want %t", got, tc.wantNodeTopology)
			}
		})
	}
}

// TestEndpointSlice_HasRequiredIndexers verifies that the EndpointSlice informer is initialized
// and includes both the namespace indexer and the NEG-specific service indexer.
func TestEndpointSlice_HasRequiredIndexers(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset()
	inf := NewInformerSet(kubeClient, nil, nil, nil, nil, metav1.Duration{Duration: 0})
	if inf == nil {
		t.Fatalf("NewInformerSet returned nil")
	}

	if inf.EndpointSlice == nil {
		t.Fatalf("EndpointSlice informer must be initialized")
	}

	indexers := inf.EndpointSlice.GetIndexer().GetIndexers()
	if _, ok := indexers[cache.NamespaceIndex]; !ok {
		t.Errorf("EndpointSlice missing NamespaceIndex indexer")
	}
	if _, ok := indexers[endpointslices.EndpointSlicesByServiceIndex]; !ok {
		t.Errorf("EndpointSlice missing EndpointSlicesByServiceIndex indexer")
	}
}

// TestStart_Semantics verifies Start() idempotency, behavior with a closed stop channel,
// and that CombinedHasSynced reports true after caches sync.
func TestStart_Semantics(t *testing.T) {
	t.Parallel()

	logger, _ := ktesting.NewTestContext(t)

	t.Run("idempotent", func(t *testing.T) {
		t.Parallel()

		kubeClient := k8sfake.NewSimpleClientset()

		resources := []struct {
			res string
			obj runtime.Object
		}{
			{"ingresses", &networkingv1.Ingress{ObjectMeta: test.DefaultBookmarkObjectMeta}},
			{"services", &corev1.Service{ObjectMeta: test.DefaultBookmarkObjectMeta}},
			{"pods", &corev1.Pod{ObjectMeta: test.DefaultBookmarkObjectMeta}},
			{"nodes", &corev1.Node{ObjectMeta: test.DefaultBookmarkObjectMeta}},
			{"endpointslices", &discoveryv1.EndpointSlice{ObjectMeta: test.DefaultBookmarkObjectMeta}},
		}

		for _, r := range resources {
			test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), r.res, r.obj)
		}

		inf := NewInformerSet(kubeClient, nil, nil, nil, nil, metav1.Duration{Duration: 0})

		stop := make(chan struct{})
		defer close(stop)

		err := inf.Start(stop, logger)
		if err != nil {
			t.Fatalf("Start() returned error: %v", err)
		}
		err = inf.Start(stop, logger)
		if err != nil {
			t.Fatalf("Second Start() returned error: %v", err)
		}
	})

	t.Run("closed-stop-channel", func(t *testing.T) {
		t.Parallel()

		kubeClient := k8sfake.NewSimpleClientset()
		inf := NewInformerSet(kubeClient, nil, nil, nil, nil, metav1.Duration{Duration: 0})

		stop := make(chan struct{})
		close(stop)

		err := inf.Start(stop, logger)
		if err == nil {
			t.Fatalf("expected error when stop channel is closed, got nil")
		}
		if inf.started {
			t.Fatalf("expected started=false when Start is called with a closed stop channel")
		}
	})

	t.Run("combined-has-synced", func(t *testing.T) {
		t.Parallel()

		kubeClient := k8sfake.NewSimpleClientset()
		// Inject bookmark events for all watched resources
		resources := []struct {
			res string
			obj runtime.Object
		}{
			{"ingresses", &networkingv1.Ingress{ObjectMeta: test.DefaultBookmarkObjectMeta}},
			{"services", &corev1.Service{ObjectMeta: test.DefaultBookmarkObjectMeta}},
			{"pods", &corev1.Pod{ObjectMeta: test.DefaultBookmarkObjectMeta}},
			{"nodes", &corev1.Node{ObjectMeta: test.DefaultBookmarkObjectMeta}},
			{"endpointslices", &discoveryv1.EndpointSlice{ObjectMeta: test.DefaultBookmarkObjectMeta}},
		}
		for _, r := range resources {
			test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), r.res, r.obj)
		}
		inf := NewInformerSet(kubeClient, nil, nil, nil, nil, metav1.Duration{Duration: 0})

		stop := make(chan struct{})
		defer close(stop)

		err := inf.Start(stop, logger)
		if err != nil {
			t.Fatalf("Start() returned error: %v", err)
		}

		// Verify each individual informer has synced to demonstrate
		// CombinedHasSynced waits for multiple informers.
		if !inf.Ingress.HasSynced() {
			t.Fatalf("Ingress informer not synced")
		}
		if !inf.Service.HasSynced() {
			t.Fatalf("Service informer not synced")
		}
		if !inf.Pod.HasSynced() {
			t.Fatalf("Pod informer not synced")
		}
		if !inf.Node.HasSynced() {
			t.Fatalf("Node informer not synced")
		}
		if !inf.EndpointSlice.HasSynced() {
			t.Fatalf("EndpointSlice informer not synced")
		}

		if ok := cache.WaitForCacheSync(stop, inf.CombinedHasSynced()); !ok {
			t.Fatalf("timed out waiting for CombinedHasSynced to be true")
		}
	})
}

// TestFilterByProviderConfig_WrappingAndState verifies that FilterByProviderConfig wraps all
// non-nil informers, preserves nil optional informers, and propagates the 'started' state
// from the base set into the filtered view.
func TestFilterByProviderConfig_WrappingAndState(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset()
	svcClient := svcnegfake.NewSimpleClientset()

	// Inject bookmark events for all watched resources
	resources := []struct {
		res string
		obj runtime.Object
	}{
		{"ingresses", &networkingv1.Ingress{ObjectMeta: test.DefaultBookmarkObjectMeta}},
		{"services", &corev1.Service{ObjectMeta: test.DefaultBookmarkObjectMeta}},
		{"pods", &corev1.Pod{ObjectMeta: test.DefaultBookmarkObjectMeta}},
		{"nodes", &corev1.Node{ObjectMeta: test.DefaultBookmarkObjectMeta}},
		{"endpointslices", &discoveryv1.EndpointSlice{ObjectMeta: test.DefaultBookmarkObjectMeta}},
	}
	for _, r := range resources {
		test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), r.res, r.obj)
	}
	test.PrependBookmarkReactor(&svcClient.Fake, svcClient.Tracker(), "servicenetworkendpointgroups", &svcnegv1.ServiceNetworkEndpointGroup{
		ObjectMeta: test.DefaultBookmarkObjectMeta,
	})

	inf := NewInformerSet(kubeClient, svcClient, nil, nil, nil, metav1.Duration{Duration: 0})

	// Before starting, filtered should mirror started=false.
	filteredBefore := inf.FilterByProviderConfig("pc-1")
	if filteredBefore == nil {
		t.Fatalf("FilterByProviderConfig returned nil")
	}
	if filteredBefore.started {
		t.Fatalf("expected filtered InformerSet to have started=false before base Start")
	}
	if filteredBefore.Ingress == nil || filteredBefore.Service == nil || filteredBefore.Pod == nil || filteredBefore.Node == nil || filteredBefore.EndpointSlice == nil {
		t.Fatalf("expected core filtered informers to be non-nil before base Start")
	}
	if filteredBefore.SvcNeg == nil {
		t.Fatalf("expected SvcNeg filtered informer to be non-nil when present in base")
	}
	if filteredBefore.Network != nil || filteredBefore.GkeNetworkParams != nil || filteredBefore.NodeTopology != nil {
		t.Fatalf("expected absent optional informers to remain nil in filtered view")
	}

	// After starting, filtered should mirror started=true.
	logger, _ := ktesting.NewTestContext(t)
	stop := make(chan struct{})
	defer close(stop)

	err := inf.Start(stop, logger)
	if err != nil {
		t.Fatalf("Start() returned error: %v", err)
	}

	filteredAfter := inf.FilterByProviderConfig("pc-1")
	if filteredAfter == nil {
		t.Fatalf("FilterByProviderConfig returned nil (after start)")
	}
	if !filteredAfter.started {
		t.Fatalf("expected filtered InformerSet to have started=true after base Start")
	}
	if filteredAfter.Ingress == nil || filteredAfter.Service == nil || filteredAfter.Pod == nil || filteredAfter.Node == nil || filteredAfter.EndpointSlice == nil {
		t.Fatalf("expected core filtered informers to be non-nil after base Start")
	}
	if filteredAfter.SvcNeg == nil {
		t.Fatalf("expected SvcNeg filtered informer to be non-nil after base Start")
	}
	if filteredAfter.Network != nil || filteredAfter.GkeNetworkParams != nil || filteredAfter.NodeTopology != nil {
		t.Fatalf("expected absent optional informers to remain nil after base Start")
	}
}

// TestCombinedHasSynced_AllNil verifies that CombinedHasSynced returns true when
// all informers in the set are nil (no caches to sync).
func TestCombinedHasSynced_AllNil(t *testing.T) {
	t.Parallel()

	inf := &InformerSet{}
	syncFunc := inf.CombinedHasSynced()
	if !syncFunc() {
		t.Errorf("CombinedHasSynced should return true when all informers are nil")
	}
}

// TestFilterByProviderConfig_PreservesIndexers verifies that filtering preserves the
// indexers from the original EndpointSlice informer (critical for NEG controller behavior).
func TestFilterByProviderConfig_PreservesIndexers(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset()
	inf := NewInformerSet(kubeClient, nil, nil, nil, nil, metav1.Duration{Duration: 0})

	original := inf.EndpointSlice.GetIndexer().GetIndexers()
	filtered := inf.FilterByProviderConfig("pc-1").EndpointSlice.GetIndexer().GetIndexers()

	if _, ok := filtered[cache.NamespaceIndex]; !ok {
		t.Errorf("filtered EndpointSlice missing NamespaceIndex")
	}
	if _, ok := filtered[endpointslices.EndpointSlicesByServiceIndex]; !ok {
		t.Errorf("filtered EndpointSlice missing EndpointSlicesByServiceIndex")
	}

	if len(filtered) != len(original) {
		t.Errorf("filtered indexers count mismatch: got=%d want=%d", len(filtered), len(original))
	}
}

func TestFilterByProviderConfig_AllowMissingOnNodes(t *testing.T) {
	t.Parallel()

	kubeClient := k8sfake.NewSimpleClientset()
	inf := NewInformerSet(kubeClient, nil, nil, nil, nil, metav1.Duration{Duration: 0})

	// Add nodes to the underlying indexer.
	nodeIndexer := inf.Node.GetIndexer()
	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-with-matching-pc",
			Labels: map[string]string{flags.F.ProviderConfigNameLabelKey: "pc-1"},
		},
	}
	node2 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-without-pc",
		},
	}
	node3 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "node-with-different-pc",
			Labels: map[string]string{flags.F.ProviderConfigNameLabelKey: "pc-2"},
		},
	}
	nodeIndexer.Add(node1)
	nodeIndexer.Add(node2)
	nodeIndexer.Add(node3)

	// Add pods to the underlying indexer.
	podIndexer := inf.Pod.GetIndexer()
	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "pod-with-matching-pc",
			Labels: map[string]string{flags.F.ProviderConfigNameLabelKey: "pc-1"},
		},
	}
	pod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pod-without-pc",
		},
	}
	pod3 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "pod-with-different-pc",
			Labels: map[string]string{flags.F.ProviderConfigNameLabelKey: "pc-2"},
		},
	}
	podIndexer.Add(pod1)
	podIndexer.Add(pod2)
	podIndexer.Add(pod3)

	filtered := inf.FilterByProviderConfig("pc-1")

	// Verify Node informer (allowMissing=true)
	filteredNodes := filtered.Node.GetStore().List()
	expectedNodeNames := map[string]bool{
		"node-with-matching-pc": true,
		"node-without-pc":       true,
	}
	if len(filteredNodes) != 2 {
		t.Errorf("Expected 2 filtered nodes, got %d", len(filteredNodes))
	}
	for _, n := range filteredNodes {
		node := n.(*corev1.Node)
		if !expectedNodeNames[node.Name] {
			t.Errorf("Unexpected node in filtered list: %s", node.Name)
		}
	}

	// Verify Pod informer (allowMissing=false)
	filteredPods := filtered.Pod.GetStore().List()
	expectedPodNames := map[string]bool{
		"pod-with-matching-pc": true,
	}
	if len(filteredPods) != 1 {
		t.Errorf("Expected 1 filtered pod, got %d", len(filteredPods))
	}
	for _, p := range filteredPods {
		pod := p.(*corev1.Pod)
		if !expectedPodNames[pod.Name] {
			t.Errorf("Unexpected pod in filtered list: %s", pod.Name)
		}
	}
}

// TestNewInformerSet_RegistersProviderConfigIndexer verifies that every informer
// gets the ProviderConfig label indexer before it starts, so filtered informers
// don't need to add indexers to running informers.
func TestNewInformerSet_RegistersProviderConfigIndexer(t *testing.T) {
	inf := NewInformerSet(
		k8sfake.NewSimpleClientset(),
		svcnegfake.NewSimpleClientset(),
		negbindingfake.NewSimpleClientset(),
		networkfake.NewSimpleClientset(),
		nodetopologyfake.NewSimpleClientset(),
		metav1.Duration{Duration: 0},
	)

	all := inf.allInformers()
	if len(all) != 10 {
		t.Fatalf("allInformers() returned %d informers, want 10", len(all))
	}
	for i, informer := range all {
		if _, ok := informer.GetIndexer().GetIndexers()[flags.F.ProviderConfigNameLabelKey]; !ok {
			t.Errorf("informer %d has no %q indexer", i, flags.F.ProviderConfigNameLabelKey)
		}
	}
}

// TestFilterByProviderConfig_CleanupStopsEvents verifies that Cleanup removes the
// handlers registered through a filtered set, so a stopped ProviderConfig no
// longer receives events from the shared informers.
func TestFilterByProviderConfig_CleanupStopsEvents(t *testing.T) {
	logger, _ := ktesting.NewTestContext(t)

	kubeClient := k8sfake.NewSimpleClientset()
	for _, r := range []struct {
		res string
		obj runtime.Object
	}{
		{"ingresses", &networkingv1.Ingress{ObjectMeta: test.DefaultBookmarkObjectMeta}},
		{"services", &corev1.Service{ObjectMeta: test.DefaultBookmarkObjectMeta}},
		{"pods", &corev1.Pod{ObjectMeta: test.DefaultBookmarkObjectMeta}},
		{"nodes", &corev1.Node{ObjectMeta: test.DefaultBookmarkObjectMeta}},
		{"endpointslices", &discoveryv1.EndpointSlice{ObjectMeta: test.DefaultBookmarkObjectMeta}},
	} {
		test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), r.res, r.obj)
	}

	inf := NewInformerSet(kubeClient, nil, nil, nil, nil, metav1.Duration{Duration: 0})
	stop := make(chan struct{})
	defer close(stop)
	if err := inf.Start(stop, logger); err != nil {
		t.Fatalf("Start() returned error: %v", err)
	}

	filtered := inf.FilterByProviderConfig("pc-1")
	added := make(chan string, 10)
	if _, err := filtered.Service.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { added <- obj.(*corev1.Service).Name },
	}); err != nil {
		t.Fatalf("AddEventHandler() returned error: %v", err)
	}

	createSvc := func(name string) {
		t.Helper()
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{flags.F.ProviderConfigNameLabelKey: "pc-1"},
		}}
		if _, err := kubeClient.CoreV1().Services("default").Create(context.Background(), svc, metav1.CreateOptions{}); err != nil {
			t.Fatalf("Create(%s) returned error: %v", name, err)
		}
	}

	createSvc("before-cleanup")
	select {
	case got := <-added:
		if got != "before-cleanup" {
			t.Fatalf("handler got Add for %q, want %q", got, "before-cleanup")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("handler did not get the Add event before Cleanup")
	}

	controlAdded := make(chan string, 10)
	if _, err := inf.Service.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { controlAdded <- obj.(*corev1.Service).Name },
	}); err != nil {
		t.Fatalf("AddEventHandler(control) returned error: %v", err)
	}

	filtered.Cleanup()
	createSvc("after-cleanup")

	// Wait for the control handler on the underlying shared informer to observe
	// "after-cleanup", proving the event was dispatched before asserting that
	// the deregistered filtered handler received nothing.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case got := <-controlAdded:
			if got == "after-cleanup" {
				goto dispatched
			}
		case <-deadline:
			t.Fatalf("control handler did not observe %q before timeout", "after-cleanup")
		}
	}

dispatched:
	select {
	case got := <-added:
		t.Errorf("handler got Add for %q after Cleanup, want no events", got)
	case <-time.After(100 * time.Millisecond):
	}
}
