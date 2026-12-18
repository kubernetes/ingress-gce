package main

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/record"

	ingctx "k8s.io/ingress-gce/pkg/context"
	"k8s.io/ingress-gce/pkg/systemhealth"
	"k8s.io/klog/v2"
)

// TestOnStoppedLeadingClosesRootStop verifies that both electors invoke a
// process-wide graceful shutdown by calling closeStopCh.
func TestOnStoppedLeadingClosesRootStop(t *testing.T) {
	t.Parallel()

	client := kubefake.NewSimpleClientset()
	broadcaster := record.NewBroadcaster()
	t.Cleanup(broadcaster.Shutdown)
	rec := broadcaster.NewRecorder(scheme.Scheme, v1.EventSource{Component: "glbc-test"})

	le := leaderElectionOption{
		client:   client,
		recorder: rec,
		id:       "test-id",
	}

	baseRunOption := runOption{
		stopCh:      make(chan struct{}),
		wg:          &sync.WaitGroup{},
		closeStopCh: func() {},
	}

	cases := []struct {
		name        string
		buildRunner func(runOption) (*leaderelection.LeaderElectionConfig, error)
	}{
		{
			name: "neg_elector",
			buildRunner: func(ro runOption) (*leaderelection.LeaderElectionConfig, error) {
				var ctx *ingctx.ControllerContext
				var sh *systemhealth.SystemHealth
				return makeNEGRunnerWithLeaderElection(ctx, sh, ro, le, klog.TODO())
			},
		},
		{
			name: "ingress_elector",
			buildRunner: func(ro runOption) (*leaderelection.LeaderElectionConfig, error) {
				var ctx *ingctx.ControllerContext
				var sh *systemhealth.SystemHealth
				return makeIngressRunnerWithLeaderElection(ctx, sh, ro, le, klog.TODO())
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runOption := baseRunOption
			closed := make(chan struct{})
			runOption.closeStopCh = func() {
				select {
				case <-closed:
				default:
					close(closed)
				}
			}

			cfg, err := tc.buildRunner(runOption)
			if err != nil {
				t.Fatalf("build leader election config: %v", err)
			}
			if cfg == nil || cfg.Callbacks.OnStoppedLeading == nil {
				t.Fatalf("invalid cfg or nil OnStoppedLeading")
			}
			if !cfg.ReleaseOnCancel {
				t.Fatalf("ReleaseOnCancel = false, want true")
			}

			// Simulate loss of leadership.
			cfg.Callbacks.OnStoppedLeading()

			select {
			case <-closed:
				// ok
			case <-time.After(500 * time.Millisecond):
				t.Fatalf("expected closeStopCh to be called by OnStoppedLeading")
			}
		})
	}
}

func TestDispatchMultiProjectControllers(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		enableNEG bool
		enableL4  bool
		wantNEG   int32
		wantL4    int32
	}{
		{
			name:      "neither_enabled_exits_immediately",
			enableNEG: false,
			enableL4:  false,
			wantNEG:   0,
			wantL4:    0,
		},
		{
			name:      "neg_only_pod",
			enableNEG: true,
			enableL4:  false,
			wantNEG:   1,
			wantL4:    0,
		},
		{
			name:      "l4_only_pod",
			enableNEG: false,
			enableL4:  true,
			wantNEG:   0,
			wantL4:    1,
		},
		{
			name:      "colocated_neg_and_l4_pod",
			enableNEG: true,
			enableL4:  true,
			wantNEG:   1,
			wantL4:    1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			stopCh := make(chan struct{})
			var once sync.Once
			ro := runOption{
				stopCh:      stopCh,
				wg:          &sync.WaitGroup{},
				closeStopCh: func() { once.Do(func() { close(stopCh) }) },
			}

			var negCalls, l4Calls atomic.Int32
			bothStarted := make(chan struct{})
			var startedCount atomic.Int32
			wantStarted := tc.wantNEG + tc.wantL4

			startNEG := func() {
				negCalls.Add(1)
				if startedCount.Add(1) == wantStarted {
					close(bothStarted)
				}
				if tc.enableL4 {
					// Wait for both to start, then exit (simulating lease loss).
					<-bothStarted
				}
			}
			startL4 := func() {
				l4Calls.Add(1)
				if startedCount.Add(1) == wantStarted {
					close(bothStarted)
				}
				if tc.enableNEG {
					<-stopCh
				}
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				dispatchMultiProjectControllers(tc.enableNEG, tc.enableL4, startNEG, startL4, ro, klog.TODO())
			}()

			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatalf("dispatchMultiProjectControllers did not exit")
			}

			if negCalls.Load() != tc.wantNEG || l4Calls.Load() != tc.wantL4 {
				t.Errorf("controller calls (neg=%d, l4=%d), want (%d, %d)",
					negCalls.Load(), l4Calls.Load(), tc.wantNEG, tc.wantL4)
			}
		})
	}
}
