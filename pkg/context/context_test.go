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

package context

import (
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/ingress-gce/pkg/flags"
	l4metrics "k8s.io/ingress-gce/pkg/l4/metrics"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/ingress-gce/pkg/utils/zonegetter"
	"k8s.io/klog/v2"
)

type fakeSyncedInformer struct {
	cache.SharedIndexInformer
	synced bool
}

func (f *fakeSyncedInformer) HasSynced() bool {
	return f.synced
}

func TestNewTenantL4ControllerContext(t *testing.T) {
	origClusterType := flags.F.GKEClusterType
	t.Cleanup(func() { flags.F.GKEClusterType = origClusterType })
	flags.F.GKEClusterType = ClusterTypeRegional

	kubeClient := fake.NewSimpleClientset()
	eventClient := fake.NewSimpleClientset()
	fakeCloud := gce.NewFakeGCECloud(gce.DefaultTestClusterValues())
	clusterNamer := namer.NewNamer("cluster-uid", "fw", klog.TODO())
	l4Namer := namer.NewL4Namer("tenant-uid", clusterNamer)
	sharedMetrics := l4metrics.NewCollector(time.Minute, time.Minute, true, true, klog.TODO())

	svcInf := &fakeSyncedInformer{synced: true}
	nodeInf := &fakeSyncedInformer{synced: true}
	svcNegInf := &fakeSyncedInformer{synced: true}
	netInf := &fakeSyncedInformer{synced: true}
	gnpInf := &fakeSyncedInformer{synced: true}
	ntInf := &fakeSyncedInformer{synced: true}
	l4CfgInf := &fakeSyncedInformer{synced: true}
	zg := &zonegetter.ZoneGetter{}

	cfg := ControllerContextConfig{
		RunL4ILBController:        true,
		RunL4NetLBController:      true,
		EnableL4NetLBRBSByDefault: true,
		NumL4Workers:              5,
	}

	ctx := NewTenantL4ControllerContext(TenantL4ControllerContextParams{
		KubeClient:          kubeClient,
		EventRecorderClient: eventClient,
		Cloud:               fakeCloud,
		L4Namer:             l4Namer,
		ZoneGetter:          zg,
		L4Metrics:           sharedMetrics,
		Informers: TenantL4Informers{
			Service:          svcInf,
			Node:             nodeInf,
			SvcNeg:           svcNegInf,
			Network:          netInf,
			GKENetworkParams: gnpInf,
			NodeTopology:     ntInf,
			L4LBConfig:       l4CfgInf,
		},
		Config: cfg,
		Logger: klog.TODO(),
	})

	if ctx.KubeClient != kubeClient {
		t.Errorf("KubeClient mismatch")
	}
	if ctx.EventRecorderClient != eventClient {
		t.Errorf("EventRecorderClient mismatch")
	}
	if ctx.Cloud != fakeCloud {
		t.Errorf("Cloud mismatch")
	}
	if ctx.L4Namer != l4Namer {
		t.Errorf("L4Namer mismatch")
	}
	if ctx.ZoneGetter != zg {
		t.Errorf("ZoneGetter mismatch")
	}
	if ctx.L4Metrics != sharedMetrics {
		t.Errorf("L4Metrics mismatch")
	}
	if !ctx.RegionalCluster {
		t.Errorf("RegionalCluster = false, want true when GKEClusterType == REGIONAL")
	}
	if !ctx.RunL4ILBController || !ctx.RunL4NetLBController || !ctx.EnableL4NetLBRBSByDefault || ctx.NumL4Workers != 5 {
		t.Errorf("ControllerContextConfig fields not copied properly: %+v", ctx.ControllerContextConfig)
	}
	if ctx.Recorder("tenant-ns") == nil {
		t.Errorf("Recorder() returned nil, want non-nil EventRecorder")
	}

	// Verify L4 informers are populated.
	if ctx.ServiceInformer != svcInf || ctx.NodeInformer != nodeInf || ctx.SvcNegInformer != svcNegInf ||
		ctx.NetworkInformer != netInf || ctx.GKENetworkParamsInformer != gnpInf ||
		ctx.NodeTopologyInformer != ntInf || ctx.L4LBConfigInformer != l4CfgInf {
		t.Errorf("L4 informers were not wired as expected")
	}

	// Verify non-L4 informers and IG/Ingress fields remain nil.
	if ctx.IngressInformer != nil || ctx.PodInformer != nil || ctx.EndpointSliceInformer != nil ||
		ctx.BackendConfigInformer != nil || ctx.FrontendConfigInformer != nil ||
		ctx.SAInformer != nil || ctx.NEGBindingInformer != nil || ctx.FirewallInformer != nil {
		t.Errorf("expected all non-L4 informers to be nil")
	}
	if ctx.InstancePool != nil {
		t.Errorf("expected InstancePool to be nil for tenant L4 context")
	}
	if ctx.Translator != nil {
		t.Errorf("expected Translator to be nil for tenant L4 context")
	}
}

func TestControllerContextHasSyncedNilSafe(t *testing.T) {
	synced := &fakeSyncedInformer{synced: true}
	unsynced := &fakeSyncedInformer{synced: false}

	testCases := []struct {
		desc string
		ctx  *ControllerContext
		want bool
	}{
		{
			desc: "all informers nil does not panic and returns true",
			ctx:  &ControllerContext{},
			want: true,
		},
		{
			desc: "tenant L4 context with only L4 informers synced",
			ctx: NewTenantL4ControllerContext(TenantL4ControllerContextParams{
				Informers: TenantL4Informers{
					Service:          synced,
					Node:             synced,
					SvcNeg:           synced,
					Network:          synced,
					GKENetworkParams: synced,
					L4LBConfig:       synced,
				},
				Logger: klog.TODO(),
			}),
			want: true,
		},
		{
			desc: "tenant L4 context with unsynced ServiceInformer returns false",
			ctx: NewTenantL4ControllerContext(TenantL4ControllerContextParams{
				Informers: TenantL4Informers{
					Service: unsynced,
					Node:    synced,
					SvcNeg:  synced,
				},
				Logger: klog.TODO(),
			}),
			want: false,
		},
		{
			desc: "tenant L4 context with unsynced SvcNegInformer returns false",
			ctx: NewTenantL4ControllerContext(TenantL4ControllerContextParams{
				Informers: TenantL4Informers{
					Service: synced,
					Node:    synced,
					SvcNeg:  unsynced,
				},
				Logger: klog.TODO(),
			}),
			want: false,
		},
		{
			desc: "tenant L4 context with unsynced optional L4LBConfigInformer returns false",
			ctx: NewTenantL4ControllerContext(TenantL4ControllerContextParams{
				Informers: TenantL4Informers{
					Service:    synced,
					Node:       synced,
					SvcNeg:     synced,
					L4LBConfig: unsynced,
				},
				Logger: klog.TODO(),
			}),
			want: false,
		},
		{
			desc: "non-L4 informer unsynced returns false when populated",
			ctx: &ControllerContext{
				IngressInformer:       unsynced,
				ServiceInformer:       synced,
				PodInformer:           synced,
				NodeInformer:          synced,
				SvcNegInformer:        synced,
				EndpointSliceInformer: synced,
			},
			want: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			if got := tc.ctx.HasSynced(); got != tc.want {
				t.Errorf("HasSynced() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNewTenantL4ControllerContextSharedL4Metrics(t *testing.T) {
	sharedMetrics := l4metrics.NewCollector(time.Minute, time.Minute, true, true, klog.TODO())

	ctxA := NewTenantL4ControllerContext(TenantL4ControllerContextParams{
		L4Metrics: sharedMetrics,
		Logger:    klog.TODO(),
	})
	ctxB := NewTenantL4ControllerContext(TenantL4ControllerContextParams{
		L4Metrics: sharedMetrics,
		Logger:    klog.TODO(),
	})

	if ctxA.L4Metrics != sharedMetrics || ctxB.L4Metrics != sharedMetrics {
		t.Fatalf("expected both tenant contexts to share the same pod-wide L4Metrics collector")
	}
	if ctxA.L4Metrics != ctxB.L4Metrics {
		t.Fatalf("expected ctxA.L4Metrics == ctxB.L4Metrics")
	}
}

func TestControllerContextShutdownRecorders(t *testing.T) {
	// Nil receiver and nil recordersManager must not panic.
	var nilCtx *ControllerContext
	nilCtx.ShutdownRecorders()

	emptyCtx := &ControllerContext{}
	emptyCtx.ShutdownRecorders()

	tenantCtx := NewTenantL4ControllerContext(TenantL4ControllerContextParams{
		EventRecorderClient: fake.NewSimpleClientset(),
		Logger:              klog.TODO(),
	})
	if rec := tenantCtx.Recorder("ns-a"); rec == nil {
		t.Fatal("expected non-nil recorder for ns-a")
	}
	if rec := tenantCtx.Recorder("ns-b"); rec == nil {
		t.Fatal("expected non-nil recorder for ns-b")
	}

	// Idempotent shutdown.
	tenantCtx.ShutdownRecorders()
	tenantCtx.ShutdownRecorders()
}
