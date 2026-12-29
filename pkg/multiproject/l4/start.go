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
	"fmt"
	"math/rand"

	framework "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/framework"
	providerconfigcr "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/providerconfigcr"
	networkclient "github.com/GoogleCloudPlatform/gke-networking-api/client/network/clientset/versioned"
	nodetopologyclient "github.com/GoogleCloudPlatform/gke-networking-api/client/nodetopology/clientset/versioned"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	ingctx "k8s.io/ingress-gce/pkg/context"
	"k8s.io/ingress-gce/pkg/flags"
	l4metrics "k8s.io/ingress-gce/pkg/l4/metrics"
	l4lbconfigclient "k8s.io/ingress-gce/pkg/l4lbconfig/client/clientset/versioned"
	"k8s.io/ingress-gce/pkg/multiproject/common/gce"
	"k8s.io/ingress-gce/pkg/multiproject/l4/informerset"
	"k8s.io/ingress-gce/pkg/recorders"
	svcnegclient "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/klog/v2"
)

const (
	// L4LeaderElectionLockName is the dedicated leader-election lease name for
	// the multi-project L4 controller, independent of MT NEG's lock.
	L4LeaderElectionLockName = "l4-lb-controller-mt-lock"

	// ProviderConfigL4CleanupFinalizer is the dedicated ProviderConfig finalizer
	// managed by the multi-project L4 controller, independent of MT NEG's finalizer.
	ProviderConfigL4CleanupFinalizer = "multiproject.networking.gke.io/l4-cleanup"
)

// StartConfig holds all dependencies required to run the multi-project L4
// controller via Start or StartWithLeaderElection.
type StartConfig struct {
	LeaderElectKubeClient kubernetes.Interface
	Hostname              string
	KubeClient            kubernetes.Interface
	SvcNegClient          svcnegclient.Interface
	NetworkClient         networkclient.Interface
	NodeTopologyClient    nodetopologyclient.Interface
	L4LBConfigClient      l4lbconfigclient.Interface
	KubeSystemUID         types.UID
	EventRecorderClient   kubernetes.Interface
	DynamicClient         dynamic.Interface
	GCECreator            gce.GCECreator
	RootNamer             *namer.Namer
	CtxConfig             ingctx.ControllerContextConfig
	Logger                klog.Logger
}

// StartWithLeaderElection runs the multi-project L4 controller behind a
// dedicated leader-election lease (L4LeaderElectionLockName). When stopCh is
// closed or the lease is lost, leader election exits cleanly so the caller can
// trigger process shutdown.
func StartWithLeaderElection(parentCtx context.Context, cfg StartConfig, stopCh <-chan struct{}) error {
	logger := cfg.Logger.WithName("MultiProjectL4")
	logger.V(1).Info("Starting multi-project L4 controller with leader election", "host", cfg.Hostname, "lockName", L4LeaderElectionLockName)

	recordersManager := recorders.NewManager(cfg.EventRecorderClient, logger)
	leConfig, err := makeLeaderElectionConfig(cfg, recordersManager, logger)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()
	go func() {
		<-stopCh
		logger.V(1).Info("Received stop signal; canceling multi-project L4 leader election context")
		cancel()
	}()

	logger.V(1).Info("Starting multi-project L4 leader election loop")
	leaderelection.RunOrDie(ctx, *leConfig)
	logger.V(1).Info("Multi-project L4 controller exited")
	return nil
}

func makeLeaderElectionConfig(
	cfg StartConfig,
	recordersManager *recorders.Manager,
	logger klog.Logger,
) (*leaderelection.LeaderElectionConfig, error) {
	recorder := recordersManager.Recorder(flags.F.LeaderElection.LockObjectNamespace)
	id := fmt.Sprintf("%v_%x", cfg.Hostname, rand.Intn(1e6))

	rl, err := resourcelock.New(
		resourcelock.LeasesResourceLock,
		flags.F.LeaderElection.LockObjectNamespace,
		L4LeaderElectionLockName,
		cfg.LeaderElectKubeClient.CoreV1(),
		cfg.LeaderElectKubeClient.CoordinationV1(),
		resourcelock.ResourceLockConfig{
			Identity:      id,
			EventRecorder: recorder,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("couldn't create L4 resource lock: %w", err)
	}
	logger.V(2).Info("Created resource lock for multi-project L4 leader election", "id", id, "lockName", L4LeaderElectionLockName)

	return &leaderelection.LeaderElectionConfig{
		Lock:            rl,
		LeaseDuration:   flags.F.LeaderElection.LeaseDuration.Duration,
		RenewDeadline:   flags.F.LeaderElection.RenewDeadline.Duration,
		RetryPeriod:     flags.F.LeaderElection.RetryPeriod.Duration,
		ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				logger.Info("Became leader, starting multi-project L4 controller")
				Start(cfg, ctx.Done())
			},
			OnStoppedLeading: func() {
				logger.Info("Stopped leading multi-project L4 controller")
			},
		},
	}, nil
}

// Start initializes the pod-wide L4 InformerSet, shared pod-wide L4Metrics
// collector, ProviderConfig informer, and gke-enterprise-mt framework
// controller, and blocks until stopCh is closed.
func Start(cfg StartConfig, stopCh <-chan struct{}) {
	logger := cfg.Logger.WithName("MultiProjectL4")
	logger.V(1).Info("Starting multi-project L4 ProviderConfig controller")

	infSet := informerset.NewInformerSet(
		cfg.KubeClient,
		cfg.SvcNegClient,
		cfg.NetworkClient,
		cfg.NodeTopologyClient,
		cfg.L4LBConfigClient,
		metav1.Duration{Duration: flags.F.ResyncPeriod},
	)
	if err := infSet.Start(stopCh, logger); err != nil {
		logger.Error(err, "Failed to start L4 informers")
		return
	}

	sharedL4Metrics := l4metrics.NewCollector(
		flags.F.MetricsExportInterval,
		flags.F.L4NetLBProvisionDeadline,
		cfg.CtxConfig.EnableL4NetLBDualStack,
		cfg.CtxConfig.EnableL4ILBDualStack,
		logger,
	)
	go sharedL4Metrics.Run(stopCh)

	l4Starter := NewL4ControllerStarter(StarterConfig{
		Informers:           infSet,
		KubeClient:          cfg.KubeClient,
		EventRecorderClient: cfg.EventRecorderClient,
		KubeSystemUID:       cfg.KubeSystemUID,
		ClusterNamer:        cfg.RootNamer,
		GCECreator:          cfg.GCECreator,
		L4Metrics:           sharedL4Metrics,
		CtxConfig:           cfg.CtxConfig,
		GlobalStopCh:        stopCh,
		Logger:              logger,
	})

	providerConfigInformer := providerconfigcr.NewInformer(cfg.DynamicClient, flags.F.ResyncPeriod)
	logger.V(2).Info("Starting ProviderConfig informer for multi-project L4")
	go providerConfigInformer.Run(stopCh)

	logger.Info("Waiting for ProviderConfig informer to sync")
	if !cache.WaitForCacheSync(stopCh, providerConfigInformer.HasSynced) {
		logger.Error(fmt.Errorf("failed to sync ProviderConfig informer"), "Failed to sync ProviderConfig informer")
		return
	}
	logger.Info("ProviderConfig informer synced successfully")

	ctrl := framework.New(
		cfg.DynamicClient,
		providerConfigInformer,
		ProviderConfigL4CleanupFinalizer,
		NewFrameworkStarter(l4Starter),
		stopCh,
	)

	logger.V(1).Info("Running multi-project L4 ProviderConfig controller")
	ctrl.Run()
	logger.V(1).Info("Multi-project L4 ProviderConfig controller stopped")
}
