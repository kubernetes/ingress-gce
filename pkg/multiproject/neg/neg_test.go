package neg

import (
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/mtmetrics"
	networkclient "github.com/GoogleCloudPlatform/gke-networking-api/client/network/clientset/versioned"
	nodetopologyclient "github.com/GoogleCloudPlatform/gke-networking-api/client/nodetopology/clientset/versioned"
	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	negbindingv1beta1 "k8s.io/ingress-gce/pkg/apis/negbinding/v1beta1"
	providerconfig "k8s.io/ingress-gce/pkg/apis/providerconfig/v1"
	svcnegv1 "k8s.io/ingress-gce/pkg/apis/svcneg/v1beta1"
	multiprojectgce "k8s.io/ingress-gce/pkg/multiproject/common/gce"
	multiprojectinformers "k8s.io/ingress-gce/pkg/multiproject/neg/informerset"
	"k8s.io/ingress-gce/pkg/neg"
	"k8s.io/ingress-gce/pkg/neg/metrics"
	syncMetrics "k8s.io/ingress-gce/pkg/neg/metrics/metricscollector"
	"k8s.io/ingress-gce/pkg/neg/syncers/labels"
	negtypes "k8s.io/ingress-gce/pkg/neg/types"
	negbindingclient "k8s.io/ingress-gce/pkg/negbinding/client/clientset/versioned"
	negbindingfake "k8s.io/ingress-gce/pkg/negbinding/client/clientset/versioned/fake"
	svcnegclient "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned"
	svcnegfake "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned/fake"
	"k8s.io/ingress-gce/pkg/test"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/ingress-gce/pkg/utils/zonegetter"
	klog "k8s.io/klog/v2"
	ktesting "k8s.io/klog/v2/ktesting"
)

// TestStartNEGController_StopJoin verifies that the stop channel passed to the controller
// closes when either the global stop channel or the per-ProviderConfig stop channel closes.
func TestStartNEGController_StopJoin(t *testing.T) {

	logger, _ := ktesting.NewTestContext(t)
	kubeClient := k8sfake.NewSimpleClientset()
	svcNegClient := svcnegfake.NewSimpleClientset()
	negBindingClient := negbindingfake.NewSimpleClientset()

	test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), "*", &providerconfig.ProviderConfig{
		ObjectMeta: test.DefaultBookmarkObjectMeta,
	})
	test.PrependBookmarkReactor(&svcNegClient.Fake, svcNegClient.Tracker(), "*", &svcnegv1.ServiceNetworkEndpointGroup{
		ObjectMeta: test.DefaultBookmarkObjectMeta,
	})
	test.PrependBookmarkReactor(&negBindingClient.Fake, negBindingClient.Tracker(), "*", &negbindingv1beta1.NetworkEndpointGroupBinding{
		ObjectMeta: test.DefaultBookmarkObjectMeta,
	})

	informers := multiprojectinformers.NewInformerSet(kubeClient, svcNegClient, negBindingClient, networkclient.Interface(nil), nodetopologyclient.Interface(nil), metav1.Duration{})

	// Start base informers; they are not strictly required by our stubbed controller,
	// but mirrors real startup flow and ensures CombinedHasSynced would be true if used.
	globalStop := make(chan struct{})
	t.Cleanup(func() { close(globalStop) })
	if err := informers.Start(globalStop, logger); err != nil {
		t.Fatalf("start informers: %v", err)
	}

	// Provide required inputs for StartNEGController
	pc := &providerconfig.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: "pc-1"}}
	kubeSystemUID := types.UID("uid")
	rootNamer := namer.NewNamer("clusteruid", "", logger)
	l4Namer := namer.NewL4Namer(string(kubeSystemUID), rootNamer)
	lpCfg := labels.PodLabelPropagationConfig{}
	// Create a fake cloud with a valid SubnetworkURL via multiproject helper.
	gceCreator := multiprojectgce.NewGCEFake()
	// Minimal provider config for the GCE fake
	pcForCloud := &providerconfig.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "pc-1"},
		Spec: providerconfig.ProviderConfigSpec{
			ProjectID:     "test-project",
			ProjectNumber: 123,
			NetworkConfig: providerconfig.ProviderNetworkConfig{
				Network:    "net-1",
				SubnetInfo: providerconfig.ProviderConfigSubnetInfo{Subnetwork: "sub-1"},
			},
		},
	}
	cloud, err := gceCreator.GCEForProviderConfig(pcForCloud, logger)
	if err != nil {
		t.Fatalf("create fake cloud: %v", err)
	}

	// Stub newNEGController to capture the stopCh passed in and to construct a minimal controller
	// that can run without panics.
	var capturedStopCh <-chan struct{}
	orig := newNEGController
	newNEGController = func(kc kubernetes.Interface, sc svcnegclient.Interface, nbc negbindingclient.Interface, ec kubernetes.Interface, uid types.UID,
		ing cache.SharedIndexInformer, svc cache.SharedIndexInformer, pod cache.SharedIndexInformer, node cache.SharedIndexInformer,
		es cache.SharedIndexInformer, sn cache.SharedIndexInformer, nbi cache.SharedIndexInformer, netInf cache.SharedIndexInformer, gke cache.SharedIndexInformer, nt cache.SharedIndexInformer,
		synced func() bool, l4 namer.L4ResourcesNamer, defSP utils.ServicePort, cloud negtypes.NetworkEndpointGroupCloud, zg *zonegetter.ZoneGetter, nm negtypes.NetworkEndpointGroupNamer,
		resync time.Duration, gc time.Duration, workers int, enableRR bool, runL4 bool, nonGCP bool, dualStack bool, enableIPv6NodeNEGEndpoints bool, lp labels.PodLabelPropagationConfig,
		multiNetworking bool, ingressRegional bool, runNetLB bool, readOnly bool, enableNEGsForIngress bool, enableNEGBinding bool, includeDrainNodesL4Local bool,
		stopCh <-chan struct{}, l klog.Logger, negMetrics *metrics.NegMetrics, syncerMetrics *syncMetrics.SyncerMetrics) (*neg.Controller, error) {
		capturedStopCh = stopCh
		return neg.NewController(kc, sc, nbc, ec, uid, ing, svc, pod, node, es, sn, nbi, netInf, gke, nt, synced, l4, defSP, cloud, zg, nm,
			resync, gc, workers, enableRR, runL4, nonGCP, dualStack, enableIPv6NodeNEGEndpoints, lp, multiNetworking, ingressRegional, runNetLB, readOnly, enableNEGsForIngress, enableNEGBinding, includeDrainNodesL4Local, stopCh, l, negMetrics, syncerMetrics)
	}
	t.Cleanup(func() { newNEGController = orig })

	testCases := []struct {
		name string
		// closeProvider determines which stop channel triggers shutdown:
		// true = close the per-ProviderConfig channel, false = close the global channel.
		closeProvider bool
	}{
		{name: "provider-stop-closes-joined", closeProvider: true},
		{name: "global-stop-closes-joined", closeProvider: false},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {

			var joinStop <-chan struct{}
			var providerStop chan<- struct{}

			if tc.closeProvider {
				// Wire the join to the real globalStop for this subcase.
				joinStop = globalStop
				var err error
				providerStop, err = StartNEGController(informers, kubeClient, kubeClient, svcnegfake.NewSimpleClientset(), negBindingClient, networkclient.Interface(nil), nodetopologyclient.Interface(nil), kubeSystemUID, rootNamer, l4Namer, lpCfg, cloud, joinStop, logger, pc)
				if err != nil {
					t.Fatalf("StartNEGController: %v", err)
				}
				defer mtmetrics.CleanupTenant(pc.Name)
				close(providerStop)
			} else {
				// Use a dedicated join channel so informers keep running.
				js := make(chan struct{})
				joinStop = js
				var err error
				providerStop, err = StartNEGController(informers, kubeClient, kubeClient, svcnegfake.NewSimpleClientset(), negBindingClient, networkclient.Interface(nil), nodetopologyclient.Interface(nil), kubeSystemUID, rootNamer, l4Namer, lpCfg, cloud, joinStop, logger, &providerconfig.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: "pc-2"}})
				if err != nil {
					t.Fatalf("StartNEGController (2): %v", err)
				}
				defer mtmetrics.CleanupTenant("pc-2")
				close(js)
				defer close(providerStop) // safe if already closed
			}

			if capturedStopCh == nil {
				t.Fatalf("capturedStopCh is nil; stub did not run")
			}
			select {
			case <-capturedStopCh:
				// ok
			case <-time.After(2 * time.Second):
				t.Fatalf("joined stopCh did not close for case %q", tc.name)
			}
		})
	}
}

// TestStartNEGController_NilSvcNegClientErrors verifies StartNEGController returns an error
// when the svcneg client is nil (which makes controller construction fail).
func TestStartNEGController_NilSvcNegClientErrors(t *testing.T) {
	t.Parallel()

	logger, _ := ktesting.NewTestContext(t)
	kubeClient := k8sfake.NewSimpleClientset()
	negBindingClient := negbindingfake.NewSimpleClientset()
	test.PrependBookmarkReactor(&negBindingClient.Fake, negBindingClient.Tracker(), "*", &negbindingv1beta1.NetworkEndpointGroupBinding{
		ObjectMeta: test.DefaultBookmarkObjectMeta,
	})
	informers := multiprojectinformers.NewInformerSet(kubeClient, nil, negBindingClient, networkclient.Interface(nil), nodetopologyclient.Interface(nil), metav1.Duration{})
	globalStop := make(chan struct{})
	t.Cleanup(func() { close(globalStop) })
	if err := informers.Start(globalStop, logger); err != nil {
		t.Fatalf("start informers: %v", err)
	}

	pc := &providerconfig.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Name: "pc-err"}}
	kubeSystemUID := types.UID("uid")
	rootNamer := namer.NewNamer("clusteruid", "", logger)
	l4Namer := namer.NewL4Namer(string(kubeSystemUID), rootNamer)
	lpCfg := labels.PodLabelPropagationConfig{}
	gceCreator := multiprojectgce.NewGCEFake()
	pcForCloud := &providerconfig.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "pc-err"},
		Spec: providerconfig.ProviderConfigSpec{
			ProjectID:     "test-project",
			ProjectNumber: 123,
			NetworkConfig: providerconfig.ProviderNetworkConfig{
				Network:    "net-1",
				SubnetInfo: providerconfig.ProviderConfigSubnetInfo{Subnetwork: "sub-1"},
			},
		},
	}
	cloud, err := gceCreator.GCEForProviderConfig(pcForCloud, logger)
	if err != nil {
		t.Fatalf("create fake cloud: %v", err)
	}

	// newNEGController remains default (neg.NewController), which errors when svcNegClient is nil
	ch, err := StartNEGController(informers, kubeClient, kubeClient, nil /* svcneg */, negBindingClient, networkclient.Interface(nil), nodetopologyclient.Interface(nil), kubeSystemUID, rootNamer, l4Namer, lpCfg, cloud, globalStop, logger, pc)
	if err == nil {
		t.Fatalf("expected error from StartNEGController when svcNegClient is nil, got nil and channel=%v", ch)
	}

	// Verify that tenant was not registered in DefaultMultiGatherer when controller creation failed
	if regErr := mtmetrics.DefaultMultiGatherer.Register(pc.Name, prometheus.NewRegistry()); regErr != nil {
		t.Fatalf("expected tenant %q not to be registered in DefaultMultiGatherer after controller creation failure, got: %v", pc.Name, regErr)
	}
	mtmetrics.DefaultMultiGatherer.Unregister(pc.Name)
}

// TestStartNEGController_SharedFactoryAndRestart verifies that StartNEGController
// shares the per-tenant factory from mtmetrics.GetOrCreateFactory with other callers
// (such as the ProviderConfig lifecycle framework) and that stopping an old
// controller asynchronously does not close or unregister the shared factory for a
// rapidly restarted controller for the same tenantUID.
func TestStartNEGController_SharedFactoryAndRestart(t *testing.T) {
	t.Parallel()

	logger, _ := ktesting.NewTestContext(t)
	kubeClient := k8sfake.NewSimpleClientset()
	svcNegClient := svcnegfake.NewSimpleClientset()
	negBindingClient := negbindingfake.NewSimpleClientset()

	test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), "*", &providerconfig.ProviderConfig{
		ObjectMeta: test.DefaultBookmarkObjectMeta,
	})
	test.PrependBookmarkReactor(&svcNegClient.Fake, svcNegClient.Tracker(), "*", &svcnegv1.ServiceNetworkEndpointGroup{
		ObjectMeta: test.DefaultBookmarkObjectMeta,
	})
	test.PrependBookmarkReactor(&negBindingClient.Fake, negBindingClient.Tracker(), "*", &negbindingv1beta1.NetworkEndpointGroupBinding{
		ObjectMeta: test.DefaultBookmarkObjectMeta,
	})

	informers := multiprojectinformers.NewInformerSet(kubeClient, svcNegClient, negBindingClient, networkclient.Interface(nil), nodetopologyclient.Interface(nil), metav1.Duration{})
	globalStop := make(chan struct{})
	t.Cleanup(func() { close(globalStop) })
	if err := informers.Start(globalStop, logger); err != nil {
		t.Fatalf("start informers: %v", err)
	}

	pc := &providerconfig.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "pc-rapid-restart"},
		Spec: providerconfig.ProviderConfigSpec{
			PrincipalInfo: &providerconfig.PrincipalInfo{ID: "tenant-rapid-restart"},
			ProjectID:     "test-project",
			ProjectNumber: 123,
			NetworkConfig: providerconfig.ProviderNetworkConfig{
				Network:    "net-1",
				SubnetInfo: providerconfig.ProviderConfigSubnetInfo{Subnetwork: "sub-1"},
			},
		},
	}
	kubeSystemUID := types.UID("uid")
	rootNamer := namer.NewNamer("clusteruid", "", logger)
	l4Namer := namer.NewL4Namer(string(kubeSystemUID), rootNamer)
	lpCfg := labels.PodLabelPropagationConfig{}
	gceCreator := multiprojectgce.NewGCEFake()
	cloud, err := gceCreator.GCEForProviderConfig(pc, logger)
	if err != nil {
		t.Fatalf("create fake cloud: %v", err)
	}

	tenantUID := "tenant-rapid-restart"
	defer mtmetrics.CleanupTenant(tenantUID)

	gatherer, ok := mtmetrics.DefaultMultiGatherer.(prometheus.Gatherer)
	if !ok {
		t.Fatalf("DefaultMultiGatherer does not implement prometheus.Gatherer")
	}
	hasSharedMetric := func() (bool, error) {
		mfs, err := gatherer.Gather()
		if err != nil {
			return false, err
		}
		for _, mf := range mfs {
			if mf.GetName() != "test_shared_factory_gauge" {
				continue
			}
			for _, m := range mf.GetMetric() {
				for _, lp := range m.GetLabel() {
					if lp.GetName() == "tenant_uid" && lp.GetValue() == tenantUID {
						return true, nil
					}
				}
			}
		}
		return false, nil
	}

	// Pre-populate the shared factory via GetOrCreateFactory (simulating the
	// ProviderConfig lifecycle framework registering a gauge before or after start).
	sharedFactory := mtmetrics.GetOrCreateFactory(tenantUID)
	testGauge, err := sharedFactory.NewGaugeVec(prometheus.GaugeOpts{
		Name: "test_shared_factory_gauge",
		Help: "Test gauge verifying StartNEGController shares the tenant factory.",
	}, []string{"controller"})
	if err != nil {
		t.Fatalf("failed to create test gauge on shared factory: %v", err)
	}
	testGauge.WithLabelValues("neg").Set(1)

	stopCh, err := StartNEGController(
		informers,
		kubeClient,
		kubeClient,
		svcNegClient,
		negBindingClient,
		networkclient.Interface(nil),
		nodetopologyclient.Interface(nil),
		kubeSystemUID,
		rootNamer,
		l4Namer,
		lpCfg,
		cloud,
		globalStop,
		logger,
		pc,
	)
	if err != nil {
		t.Fatalf("StartNEGController failed with existing shared factory: %v", err)
	}

	// Verify the pre-existing metric on the shared factory is still gathered
	// (StartNEGController must not replace or unregister the shared registry).
	found, err := hasSharedMetric()
	if err != nil {
		t.Fatalf("DefaultMultiGatherer.Gather() failed: %v", err)
	}
	if !found {
		t.Fatalf("expected test_shared_factory_gauge for tenant %q in DefaultMultiGatherer after StartNEGController", tenantUID)
	}

	// Simulate rapid delete/recreate: close the old controller's stop channel and
	// immediately start a new controller for the same tenantUID without waiting
	// for the old stop goroutine. The old stop goroutine must not close or
	// unregister the shared factory out from under the new controller.
	close(stopCh)
	stopCh2, err := StartNEGController(
		informers,
		kubeClient,
		kubeClient,
		svcNegClient,
		negBindingClient,
		networkclient.Interface(nil),
		nodetopologyclient.Interface(nil),
		kubeSystemUID,
		rootNamer,
		l4Namer,
		lpCfg,
		cloud,
		globalStop,
		logger,
		pc,
	)
	if err != nil {
		t.Fatalf("StartNEGController failed on rapid restart: %v", err)
	}

	// Give the first controller's stop goroutine time to finish, then confirm the
	// shared factory and its metrics are still active in DefaultMultiGatherer.
	time.Sleep(100 * time.Millisecond)
	testGauge.WithLabelValues("neg").Set(2)
	found, err = hasSharedMetric()
	if err != nil {
		t.Fatalf("DefaultMultiGatherer.Gather() failed after rapid restart: %v", err)
	}
	if !found {
		t.Fatalf("expected test_shared_factory_gauge for tenant %q to remain registered after rapid stop/restart", tenantUID)
	}

	close(stopCh2)

	// Simulate framework's ForceCleanupTenant on ProviderConfig deletion and verify cleanup.
	mtmetrics.CleanupTenant(tenantUID)
	found, err = hasSharedMetric()
	if err != nil {
		t.Fatalf("DefaultMultiGatherer.Gather() failed after CleanupTenant: %v", err)
	}
	if found {
		t.Fatalf("expected test_shared_factory_gauge for tenant %q to be removed after CleanupTenant", tenantUID)
	}
}
