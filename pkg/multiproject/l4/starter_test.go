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

package l4

import (
	"context"
	"errors"
	"fmt"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	cloudgce "k8s.io/cloud-provider-gcp/providers/gce"
	providerconfig "k8s.io/ingress-gce/pkg/apis/providerconfig/v1"
	ingctx "k8s.io/ingress-gce/pkg/context"
	"k8s.io/ingress-gce/pkg/flags"
	l4metrics "k8s.io/ingress-gce/pkg/l4/metrics"
	"k8s.io/ingress-gce/pkg/multiproject/l4/informerset"
	"k8s.io/ingress-gce/pkg/test"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/klog/v2"
)

type fakeGCECreator struct {
	cloud *cloudgce.Cloud
	err   error
}

func (f *fakeGCECreator) GCEForProviderConfig(_ *providerconfig.ProviderConfig, _ klog.Logger) (*cloudgce.Cloud, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.cloud, nil
}

func newTestCloud(subnetworkURL string) *cloudgce.Cloud {
	vals := cloudgce.DefaultTestClusterValues()
	vals.SubnetworkURL = subnetworkURL
	return cloudgce.NewFakeGCECloud(vals)
}

func newStartedInformerSet(t *testing.T, kubeClient *fake.Clientset) (*informerset.InformerSet, chan struct{}) {
	t.Helper()
	origKey := flags.F.ProviderConfigNameLabelKey
	flags.F.ProviderConfigNameLabelKey = "tenancy.gke.io/provider-config"
	t.Cleanup(func() { flags.F.ProviderConfigNameLabelKey = origKey })

	test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), "services", &corev1.Service{ObjectMeta: test.DefaultBookmarkObjectMeta})
	test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), "nodes", &corev1.Node{ObjectMeta: test.DefaultBookmarkObjectMeta})

	infSet := informerset.NewInformerSet(kubeClient, nil, nil, nil, nil, metav1.Duration{Duration: 0})
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })
	if err := infSet.Start(stopCh, klog.TODO()); err != nil {
		t.Fatalf("InformerSet.Start() failed: %v", err)
	}
	return infSet, stopCh
}

func validTenantPC(name, uid string) *providerconfig.ProviderConfig {
	return &providerconfig.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{namer.AccessLevelLabel: "tenant"},
		},
		Spec: providerconfig.ProviderConfigSpec{
			ProjectID:     "tenant-proj",
			ProjectNumber: 12345,
			PrincipalInfo: &providerconfig.PrincipalInfo{ID: uid},
		},
	}
}

func TestL4ControllerStarter_FlagDispatchAndTenantContext(t *testing.T) {
	testCases := []struct {
		desc      string
		runILB    bool
		runNetLB  bool
		runSNEG   bool
		wantILB   int32
		wantNetLB int32
		wantSNEG  int32
	}{
		{
			desc:      "ILB and NetLB enabled",
			runILB:    true,
			runNetLB:  true,
			wantILB:   1,
			wantNetLB: 1,
		},
		{
			desc:    "ILB only",
			runILB:  true,
			wantILB: 1,
		},
		{
			desc:      "all three enabled",
			runILB:    true,
			runNetLB:  true,
			runSNEG:   true,
			wantILB:   1,
			wantNetLB: 1,
			wantSNEG:  1,
		},
		{
			desc: "none enabled",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			kubeClient := fake.NewSimpleClientset()
			infSet, _ := newStartedInformerSet(t, kubeClient)
			globalStopCh := make(chan struct{})
			defer close(globalStopCh)

			sharedMetrics := l4metrics.NewCollector(time.Minute, time.Minute, true, true, klog.TODO())
			cloud := newTestCloud("projects/tenant-proj/regions/us-central1/subnetworks/default")

			starter := NewL4ControllerStarter(StarterConfig{
				Informers:           infSet,
				KubeClient:          kubeClient,
				EventRecorderClient: kubeClient,
				KubeSystemUID:       types.UID("cluster-uid-123"),
				ClusterNamer:        namer.NewNamer("cluster-uid-123", "fw", klog.TODO()),
				GCECreator:          &fakeGCECreator{cloud: cloud},
				L4Metrics:           sharedMetrics,
				CtxConfig: ingctx.ControllerContextConfig{
					RunL4ILBController:           tc.runILB,
					RunL4NetLBController:         tc.runNetLB,
					RunL4StandaloneNEGController: tc.runSNEG,
				},
				GlobalStopCh: globalStopCh,
				Logger:       klog.TODO(),
			})

			var ilbCount, netlbCount, snegCount atomic.Int32
			var capturedCtx atomic.Pointer[ingctx.ControllerContext]
			var startedWG sync.WaitGroup
			startedWG.Add(int(tc.wantILB + tc.wantNetLB + tc.wantSNEG))
			starter.runILB = func(ctx *ingctx.ControllerContext, _ <-chan struct{}, _ klog.Logger) {
				capturedCtx.Store(ctx)
				ilbCount.Add(1)
				startedWG.Done()
			}
			starter.runNetLB = func(ctx *ingctx.ControllerContext, _ <-chan struct{}, _ klog.Logger) {
				capturedCtx.Store(ctx)
				netlbCount.Add(1)
				startedWG.Done()
			}
			starter.runStandaloneNEG = func(ctx *ingctx.ControllerContext, _ <-chan struct{}, _ klog.Logger) {
				capturedCtx.Store(ctx)
				snegCount.Add(1)
				startedWG.Done()
			}

			pcStopCh, err := starter.StartController(validTenantPC("t1-alpha", "tenant-uid-alpha"))
			if err != nil {
				t.Fatalf("StartController() unexpected error: %v", err)
			}
			defer close(pcStopCh)

			doneCh := make(chan struct{})
			go func() {
				startedWG.Wait()
				close(doneCh)
			}()
			select {
			case <-doneCh:
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for controllers to start")
			}

			if ilbCount.Load() != tc.wantILB || netlbCount.Load() != tc.wantNetLB || snegCount.Load() != tc.wantSNEG {
				t.Errorf("started counts (ilb=%d, netlb=%d, sneg=%d), want (%d, %d, %d)",
					ilbCount.Load(), netlbCount.Load(), snegCount.Load(),
					tc.wantILB, tc.wantNetLB, tc.wantSNEG)
			}

			if ctx := capturedCtx.Load(); ctx != nil {
				if ctx.Cloud != cloud {
					t.Errorf("tenantCtx.Cloud mismatch")
				}
				if ctx.L4Metrics != sharedMetrics {
					t.Errorf("tenantCtx.L4Metrics did not wire shared pod-wide collector")
				}
				if ctx.InstancePool != nil {
					t.Errorf("tenantCtx.InstancePool = non-nil, want nil in MT mode")
				}
				if got := ctx.L4Namer.L4Backend("ns", "svc"); !strings.HasPrefix(got, "gk3-mt1-") {
					t.Errorf("tenantCtx.L4Namer.L4Backend() = %q, want gk3-mt1- prefix", got)
				}
			}
		})
	}
}

func TestL4ControllerStarter_SetupErrorsDoNotStartControllers(t *testing.T) {
	testCases := []struct {
		desc       string
		pc         *providerconfig.ProviderConfig
		gceCreator *fakeGCECreator
	}{
		{
			desc:       "nil ProviderConfig",
			pc:         nil,
			gceCreator: &fakeGCECreator{cloud: newTestCloud("projects/p/regions/r/subnetworks/s")},
		},
		{
			desc: "non-supervisor with missing PrincipalInfo.ID",
			pc: &providerconfig.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "t1-malformed",
					Labels: map[string]string{namer.AccessLevelLabel: "tenant"},
				},
			},
			gceCreator: &fakeGCECreator{cloud: newTestCloud("projects/p/regions/r/subnetworks/s")},
		},
		{
			desc:       "GCECreator error",
			pc:         validTenantPC("t1-gce-err", "uid-1"),
			gceCreator: &fakeGCECreator{err: errors.New("token exchange failed")},
		},
		{
			desc:       "ZoneGetter error on invalid subnetwork URL",
			pc:         validTenantPC("t1-zg-err", "uid-2"),
			gceCreator: &fakeGCECreator{cloud: newTestCloud("not-a-valid-subnet-url")},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			kubeClient := fake.NewSimpleClientset()
			infSet, _ := newStartedInformerSet(t, kubeClient)
			globalStopCh := make(chan struct{})
			defer close(globalStopCh)

			starter := NewL4ControllerStarter(StarterConfig{
				Informers:           infSet,
				KubeClient:          kubeClient,
				EventRecorderClient: kubeClient,
				KubeSystemUID:       types.UID("cluster-uid"),
				ClusterNamer:        namer.NewNamer("cluster-uid", "fw", klog.TODO()),
				GCECreator:          tc.gceCreator,
				CtxConfig: ingctx.ControllerContextConfig{
					RunL4ILBController:           true,
					RunL4NetLBController:         true,
					RunL4StandaloneNEGController: true,
				},
				GlobalStopCh: globalStopCh,
				Logger:       klog.TODO(),
			})

			var started atomic.Int32
			starter.runILB = func(_ *ingctx.ControllerContext, _ <-chan struct{}, _ klog.Logger) { started.Add(1) }
			starter.runNetLB = func(_ *ingctx.ControllerContext, _ <-chan struct{}, _ klog.Logger) { started.Add(1) }
			starter.runStandaloneNEG = func(_ *ingctx.ControllerContext, _ <-chan struct{}, _ klog.Logger) { started.Add(1) }

			stopCh, err := starter.StartController(tc.pc)
			if err == nil {
				close(stopCh)
				t.Fatalf("StartController() = nil error, want error")
			}
			if started.Load() != 0 {
				t.Errorf("controllers started = %d on setup error, want 0", started.Load())
			}
		})
	}
}

func TestL4ControllerStarter_ShutdownAndCleanup(t *testing.T) {
	for _, mode := range []string{"tenant-deletion", "global-shutdown"} {
		t.Run(mode, func(t *testing.T) {
			kubeClient := fake.NewSimpleClientset()
			infSet, _ := newStartedInformerSet(t, kubeClient)
			globalStopCh := make(chan struct{})
			if mode != "global-shutdown" {
				defer close(globalStopCh)
			}

			starter := NewL4ControllerStarter(StarterConfig{
				Informers:           infSet,
				KubeClient:          kubeClient,
				EventRecorderClient: kubeClient,
				KubeSystemUID:       types.UID("cluster-uid"),
				ClusterNamer:        namer.NewNamer("cluster-uid", "fw", klog.TODO()),
				GCECreator:          &fakeGCECreator{cloud: newTestCloud("projects/p/regions/us-central1/subnetworks/s")},
				CtxConfig:           ingctx.ControllerContextConfig{RunL4ILBController: true},
				GlobalStopCh:        globalStopCh,
				Logger:              klog.TODO(),
			})

			joinedStopChCh := make(chan (<-chan struct{}), 1)
			handlerReady := make(chan struct{})
			teardownDone := make(chan struct{})
			starter.onTeardownDone = func() { close(teardownDone) }
			var svcEvents atomic.Int32
			starter.runILB = func(ctx *ingctx.ControllerContext, stopCh <-chan struct{}, _ klog.Logger) {
				if _, err := ctx.ServiceInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
					AddFunc: func(_ interface{}) { svcEvents.Add(1) },
				}); err != nil {
					t.Errorf("AddEventHandler failed: %v", err)
				}
				joinedStopChCh <- stopCh
				close(handlerReady)
				<-stopCh
			}

			pc := validTenantPC("t1-shutdown", "uid-shutdown")
			pcStopCh, err := starter.StartController(pc)
			if err != nil {
				t.Fatalf("StartController() unexpected error: %v", err)
			}

			select {
			case <-handlerReady:
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for handler registration")
			}
			joinedStopCh := <-joinedStopChCh

			// Verify handler receives events while running.
			_, err = kubeClient.CoreV1().Services("ns-1").Create(context.Background(), &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "svc-before",
					Labels: map[string]string{flags.F.ProviderConfigNameLabelKey: pc.Name},
				},
			}, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Create(svc-before) failed: %v", err)
			}

			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) && svcEvents.Load() < 1 {
				time.Sleep(10 * time.Millisecond)
			}
			if svcEvents.Load() != 1 {
				t.Fatalf("svcEvents = %d before shutdown, want 1", svcEvents.Load())
			}

			// Trigger teardown.
			if mode == "tenant-deletion" {
				close(pcStopCh)
			} else {
				close(globalStopCh)
			}

			select {
			case <-joinedStopCh:
			case <-time.After(3 * time.Second):
				t.Fatalf("joinedStopCh did not close on %s", mode)
			}

			select {
			case <-teardownDone:
			case <-time.After(3 * time.Second):
				t.Fatalf("teardown did not complete on %s", mode)
			}

			// Verify filtered.Cleanup() unregistered handlers and no further events arrive.
			_, err = kubeClient.CoreV1().Services("ns-1").Create(context.Background(), &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "svc-after",
					Labels: map[string]string{flags.F.ProviderConfigNameLabelKey: pc.Name},
				},
			}, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Create(svc-after) failed: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
			if got := svcEvents.Load(); got != 1 {
				t.Errorf("svcEvents after %s = %d, want 1 (handler should be cleaned up)", mode, got)
			}
		})
	}
}

func TestFrameworkStarter_UnstructuredConversion(t *testing.T) {
	kubeClient := fake.NewSimpleClientset()
	infSet, _ := newStartedInformerSet(t, kubeClient)
	globalStopCh := make(chan struct{})
	defer close(globalStopCh)

	starter := NewL4ControllerStarter(StarterConfig{
		Informers:           infSet,
		KubeClient:          kubeClient,
		EventRecorderClient: kubeClient,
		KubeSystemUID:       types.UID("cluster-uid"),
		ClusterNamer:        namer.NewNamer("cluster-uid", "fw", klog.TODO()),
		GCECreator:          &fakeGCECreator{cloud: newTestCloud("projects/p/regions/us-central1/subnetworks/s")},
		CtxConfig:           ingctx.ControllerContextConfig{RunL4ILBController: true},
		GlobalStopCh:        globalStopCh,
		Logger:              klog.TODO(),
	})

	startedCh := make(chan struct{}, 1)
	starter.runILB = func(_ *ingctx.ControllerContext, _ <-chan struct{}, _ klog.Logger) {
		startedCh <- struct{}{}
	}

	fwStarter := NewFrameworkStarter(starter)

	if _, err := fwStarter.StartController(nil); err == nil {
		t.Fatalf("StartController(nil) = nil error, want error")
	}

	pc := validTenantPC("t1-unstructured", "uid-unstructured")
	rawObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(pc)
	if err != nil {
		t.Fatalf("ToUnstructured() failed: %v", err)
	}
	stopCh, err := fwStarter.StartController(&unstructured.Unstructured{Object: rawObj})
	if err != nil {
		t.Fatalf("FrameworkStarter.StartController() failed: %v", err)
	}
	defer close(stopCh)

	select {
	case <-startedCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for FrameworkStarter to start ILB controller")
	}
}

func TestL4ControllerStarter_OrderedTeardown(t *testing.T) {
	kubeClient := fake.NewSimpleClientset()
	infSet, _ := newStartedInformerSet(t, kubeClient)
	globalStopCh := make(chan struct{})
	defer close(globalStopCh)

	starter := NewL4ControllerStarter(StarterConfig{
		Informers:           infSet,
		KubeClient:          kubeClient,
		EventRecorderClient: kubeClient,
		KubeSystemUID:       types.UID("cluster-uid"),
		ClusterNamer:        namer.NewNamer("cluster-uid", "fw", klog.TODO()),
		GCECreator:          &fakeGCECreator{cloud: newTestCloud("projects/p/regions/us-central1/subnetworks/s")},
		CtxConfig: ingctx.ControllerContextConfig{
			RunL4ILBController:           true,
			RunL4NetLBController:         true,
			RunL4StandaloneNEGController: true,
		},
		GlobalStopCh: globalStopCh,
		Logger:       klog.TODO(),
	})

	handlerReady := make(chan struct{})
	ilbSawStop := make(chan struct{})
	releaseILB := make(chan struct{})
	teardownDone := make(chan struct{})
	var svcEvents atomic.Int32

	starter.onTeardownDone = func() { close(teardownDone) }
	starter.runILB = func(ctx *ingctx.ControllerContext, stopCh <-chan struct{}, _ klog.Logger) {
		if _, err := ctx.ServiceInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(_ interface{}) { svcEvents.Add(1) },
		}); err != nil {
			t.Errorf("AddEventHandler failed: %v", err)
		}
		_ = ctx.Recorder("ns-order")
		close(handlerReady)
		<-stopCh
		close(ilbSawStop)
		// Block exit to verify wg.Wait() holds back ShutdownRecorders().
		<-releaseILB
	}
	starter.runNetLB = func(_ *ingctx.ControllerContext, stopCh <-chan struct{}, _ klog.Logger) {
		<-stopCh
	}
	starter.runStandaloneNEG = func(_ *ingctx.ControllerContext, stopCh <-chan struct{}, _ klog.Logger) {
		<-stopCh
	}

	pc := validTenantPC("t1-order", "uid-order")
	pcStopCh, err := starter.StartController(pc)
	if err != nil {
		t.Fatalf("StartController() unexpected error: %v", err)
	}

	select {
	case <-handlerReady:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for ILB handler registration")
	}

	// Trigger tenant deletion.
	close(pcStopCh)

	// Step 2: joinedStopCh closes AFTER step 1 (filtered.Cleanup()).
	select {
	case <-ilbSawStop:
	case <-time.After(3 * time.Second):
		t.Fatalf("ILB runner did not observe joinedStopCh close")
	}

	// Verify filtered.Cleanup() already ran before joinedStopCh closed by
	// creating a Service while the ILB runner is still draining.
	_, err = kubeClient.CoreV1().Services("ns-order").Create(context.Background(), &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "svc-during-drain",
			Labels: map[string]string{flags.F.ProviderConfigNameLabelKey: pc.Name},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create(svc-during-drain) failed: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := svcEvents.Load(); got != 0 {
		t.Errorf("svcEvents during drain = %d, want 0 (filtered.Cleanup must run before joinedStopCh closes)", got)
	}

	// Step 3: teardown must still be blocked on wg.Wait() while ILB runner hasn't exited.
	select {
	case <-teardownDone:
		t.Fatalf("teardown completed before controller goroutine exited")
	case <-time.After(100 * time.Millisecond):
	}

	// Allow ILB runner to exit; step 4 (ShutdownRecorders) should now complete.
	close(releaseILB)
	select {
	case <-teardownDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("teardown did not complete after controller goroutines exited")
	}
}

func TestL4ControllerStarter_NoGoroutineLeakOnTenantDeletion(t *testing.T) {
	kubeClient := fake.NewSimpleClientset()
	infSet, _ := newStartedInformerSet(t, kubeClient)
	globalStopCh := make(chan struct{})
	defer close(globalStopCh)

	// Allow informer goroutines to settle and establish a baseline.
	time.Sleep(50 * time.Millisecond)
	baseline := goruntime.NumGoroutine()

	const numTenants = 5
	for i := 0; i < numTenants; i++ {
		started := make(chan struct{})
		teardownDone := make(chan struct{})

		starter := NewL4ControllerStarter(StarterConfig{
			Informers:           infSet,
			KubeClient:          kubeClient,
			EventRecorderClient: kubeClient,
			KubeSystemUID:       types.UID("cluster-uid"),
			ClusterNamer:        namer.NewNamer("cluster-uid", "fw", klog.TODO()),
			GCECreator:          &fakeGCECreator{cloud: newTestCloud("projects/p/regions/us-central1/subnetworks/s")},
			CtxConfig: ingctx.ControllerContextConfig{
				RunL4ILBController:           true,
				RunL4NetLBController:         true,
				RunL4StandaloneNEGController: true,
			},
			GlobalStopCh: globalStopCh,
			Logger:       klog.TODO(),
		})
		starter.onTeardownDone = func() { close(teardownDone) }
		starter.runILB = func(ctx *ingctx.ControllerContext, stopCh <-chan struct{}, _ klog.Logger) {
			_ = ctx.Recorder("ns-a")
			_ = ctx.Recorder("ns-b")
			close(started)
			<-stopCh
		}
		starter.runNetLB = func(ctx *ingctx.ControllerContext, stopCh <-chan struct{}, _ klog.Logger) {
			_ = ctx.Recorder("ns-a")
			<-stopCh
		}
		starter.runStandaloneNEG = func(_ *ingctx.ControllerContext, stopCh <-chan struct{}, _ klog.Logger) {
			<-stopCh
		}

		pc := validTenantPC(fmt.Sprintf("t1-leak-%d", i), fmt.Sprintf("uid-leak-%d", i))
		pcStopCh, err := starter.StartController(pc)
		if err != nil {
			t.Fatalf("StartController(tenant %d) unexpected error: %v", i, err)
		}
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatalf("tenant %d timed out waiting for controller start", i)
		}

		close(pcStopCh)
		select {
		case <-teardownDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("tenant %d timed out waiting for teardown", i)
		}
	}

	// Without ShutdownRecorders(), 5 tenants x 2 namespaces x 3 broadcaster
	// goroutines would leak 30 goroutines. Allow small slack for runtime/test
	// background goroutines.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if goruntime.NumGoroutine() <= baseline+4 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Errorf("goroutine count after deleting %d tenants = %d, baseline = %d (suspected leak)",
		numTenants, goruntime.NumGoroutine(), baseline)
}
