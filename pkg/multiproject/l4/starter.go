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
	"fmt"
	"sync"

	framework "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/framework"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	providerconfig "k8s.io/ingress-gce/pkg/apis/providerconfig/v1"
	ingctx "k8s.io/ingress-gce/pkg/context"
	"k8s.io/ingress-gce/pkg/l4/controllers"
	"k8s.io/ingress-gce/pkg/l4/controllers/standaloneneg"
	l4metrics "k8s.io/ingress-gce/pkg/l4/metrics"
	"k8s.io/ingress-gce/pkg/multiproject/common/gce"
	"k8s.io/ingress-gce/pkg/multiproject/l4/informerset"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/ingress-gce/pkg/utils/zonegetter"
	"k8s.io/klog/v2"
)

type controllerRunner func(ctx *ingctx.ControllerContext, stopCh <-chan struct{}, logger klog.Logger)

// StarterConfig holds the dependencies for constructing an L4ControllerStarter.
type StarterConfig struct {
	Informers           *informerset.InformerSet
	KubeClient          kubernetes.Interface
	EventRecorderClient kubernetes.Interface
	KubeSystemUID       types.UID
	ClusterNamer        *namer.Namer
	GCECreator          gce.GCECreator
	L4Metrics           *l4metrics.Collector
	CtxConfig           ingctx.ControllerContextConfig
	GlobalStopCh        <-chan struct{}
	Logger              klog.Logger
}

// L4ControllerStarter starts per-tenant L4 controllers (ILB, NetLB, and
// Standalone NEG) for a ProviderConfig. Use NewFrameworkStarter to plug it into
// the shared gke-enterprise-mt/pkg/framework orchestrator.
type L4ControllerStarter struct {
	informers           *informerset.InformerSet
	kubeClient          kubernetes.Interface
	eventRecorderClient kubernetes.Interface
	kubeSystemUID       types.UID
	clusterNamer        *namer.Namer
	gceCreator          gce.GCECreator
	l4Metrics           *l4metrics.Collector
	ctxConfig           ingctx.ControllerContextConfig
	globalStopCh        <-chan struct{}
	logger              klog.Logger

	// Controller launcher hooks (overridden in unit tests). Each hook must run
	// synchronously and return only after stopCh closes and workers exit.
	runILB           controllerRunner
	runNetLB         controllerRunner
	runStandaloneNEG controllerRunner

	// Optional test hook invoked after full per-tenant teardown finishes.
	onTeardownDone func()
}

// NewL4ControllerStarter creates an L4ControllerStarter with the given config.
func NewL4ControllerStarter(cfg StarterConfig) *L4ControllerStarter {
	return &L4ControllerStarter{
		informers:           cfg.Informers,
		kubeClient:          cfg.KubeClient,
		eventRecorderClient: cfg.EventRecorderClient,
		kubeSystemUID:       cfg.KubeSystemUID,
		clusterNamer:        cfg.ClusterNamer,
		gceCreator:          cfg.GCECreator,
		l4Metrics:           cfg.L4Metrics,
		ctxConfig:           cfg.CtxConfig,
		globalStopCh:        cfg.GlobalStopCh,
		logger:              cfg.Logger,
		runILB: func(ctx *ingctx.ControllerContext, stopCh <-chan struct{}, logger klog.Logger) {
			controllers.NewILBController(ctx, stopCh, logger).Run()
		},
		runNetLB: func(ctx *ingctx.ControllerContext, stopCh <-chan struct{}, logger klog.Logger) {
			controllers.NewL4NetLBController(ctx, stopCh, logger).Run()
		},
		runStandaloneNEG: func(ctx *ingctx.ControllerContext, stopCh <-chan struct{}, logger klog.Logger) {
			standaloneneg.NewController(ctx, stopCh, logger).Run()
		},
	}
}

// StartController creates per-tenant L4 dependencies (GCE cloud client,
// filtered informers, ZoneGetter, L4MTNamer, and tenant ControllerContext) and
// starts the enabled L4 controllers.
//
// Setup errors return before any controller goroutines start so the
// ProviderConfig controller can roll back the finalizer and retry cleanly.
// Closing the returned stop channel (tenant deletion) or GlobalStopCh (process
// shutdown / lease loss) runs an ordered teardown: unregister filtered informer
// handlers, close the controllers' stop channel, wait for controller goroutines
// to exit, and shut down per-namespace EventBroadcasters.
func (s *L4ControllerStarter) StartController(pc *providerconfig.ProviderConfig) (chan<- struct{}, error) {
	if pc == nil {
		return nil, fmt.Errorf("providerConfig cannot be nil")
	}
	logger := s.logger.WithValues("providerConfigId", pc.Name)

	tenantUID, err := namer.ResolveTenantUID(pc, string(s.kubeSystemUID))
	if err != nil {
		return nil, fmt.Errorf("failed to resolve tenant UID for provider config %q: %w", pc.Name, err)
	}

	cloud, err := s.gceCreator.GCEForProviderConfig(pc, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to create GCE client for provider config %q: %w", pc.Name, err)
	}

	filtered := s.informers.FilterByProviderConfig(pc)

	zoneGetter, err := zonegetter.NewZoneGetter(filtered.Node, filtered.NodeTopology, cloud.SubnetworkURL())
	if err != nil {
		filtered.Cleanup()
		return nil, fmt.Errorf("failed to create ZoneGetter for provider config %q: %w", pc.Name, err)
	}

	l4Namer := namer.NewL4MTNamer(tenantUID, s.clusterNamer, logger)
	tenantCtx := ingctx.NewTenantL4ControllerContext(ingctx.TenantL4ControllerContextParams{
		KubeClient:          s.kubeClient,
		EventRecorderClient: s.eventRecorderClient,
		Cloud:               cloud,
		L4Namer:             l4Namer,
		ZoneGetter:          zoneGetter,
		L4Metrics:           s.l4Metrics,
		Informers: ingctx.TenantL4Informers{
			Service:          filtered.Service,
			Node:             filtered.Node,
			SvcNeg:           filtered.SvcNeg,
			Network:          filtered.Network,
			GKENetworkParams: filtered.GKENetworkParams,
			NodeTopology:     filtered.NodeTopology,
			L4LBConfig:       filtered.L4LBConfig,
		},
		Config: s.ctxConfig,
		Logger: logger,
	})

	pcStopCh := make(chan struct{})
	joinedStopCh := make(chan struct{})

	var wg sync.WaitGroup
	launch := func(run controllerRunner) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run(tenantCtx, joinedStopCh, logger)
		}()
	}
	if s.ctxConfig.RunL4ILBController {
		launch(s.runILB)
	}
	if s.ctxConfig.RunL4NetLBController {
		launch(s.runNetLB)
	}
	if s.ctxConfig.RunL4StandaloneNEGController {
		launch(s.runStandaloneNEG)
	}

	go func() {
		select {
		case <-s.globalStopCh:
		case <-pcStopCh:
		}
		// 1. Stop new informer events from enqueueing into this tenant's queues.
		filtered.Cleanup()
		// 2. Signal all per-tenant L4 controllers to shut down and drain workers.
		close(joinedStopCh)
		// 3. Wait until all per-tenant controller goroutines have exited.
		wg.Wait()
		// 4. Shut down per-namespace EventBroadcasters now that no workers emit events.
		tenantCtx.ShutdownRecorders()
		if s.onTeardownDone != nil {
			s.onTeardownDone()
		}
	}()

	return pcStopCh, nil
}

// FrameworkStarter adapts L4ControllerStarter to the shared
// gke-enterprise-mt/pkg/framework.ControllerStarter interface, which passes
// ProviderConfigs as unstructured objects.
type FrameworkStarter struct {
	starter *L4ControllerStarter
}

var _ framework.ControllerStarter = (*FrameworkStarter)(nil)

// NewFrameworkStarter returns a framework.ControllerStarter backed by starter.
func NewFrameworkStarter(starter *L4ControllerStarter) *FrameworkStarter {
	return &FrameworkStarter{starter: starter}
}

// StartController converts the unstructured ProviderConfig and delegates to
// L4ControllerStarter.StartController.
func (f *FrameworkStarter) StartController(u *unstructured.Unstructured) (chan<- struct{}, error) {
	if u == nil {
		return nil, fmt.Errorf("unstructured ProviderConfig cannot be nil")
	}
	pc, err := providerConfigFromUnstructured(u)
	if err != nil {
		return nil, err
	}
	return f.starter.StartController(pc)
}

func providerConfigFromUnstructured(u *unstructured.Unstructured) (*providerconfig.ProviderConfig, error) {
	pc := &providerconfig.ProviderConfig{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, pc); err != nil {
		return nil, fmt.Errorf("failed to convert ProviderConfig %q: %w", u.GetName(), err)
	}
	return pc, nil
}
