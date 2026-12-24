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

package informerset

import (
	"fmt"

	filteredinformer "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/filteredinformer"
	networkclient "github.com/GoogleCloudPlatform/gke-networking-api/client/network/clientset/versioned"
	networkinformers "github.com/GoogleCloudPlatform/gke-networking-api/client/network/informers/externalversions"
	nodetopologyclient "github.com/GoogleCloudPlatform/gke-networking-api/client/nodetopology/clientset/versioned"
	nodetopologyinformers "github.com/GoogleCloudPlatform/gke-networking-api/client/nodetopology/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	providerconfig "k8s.io/ingress-gce/pkg/apis/providerconfig/v1"
	"k8s.io/ingress-gce/pkg/flags"
	l4lbconfigclient "k8s.io/ingress-gce/pkg/l4lbconfig/client/clientset/versioned"
	l4lbconfiginformers "k8s.io/ingress-gce/pkg/l4lbconfig/client/informers/externalversions"
	negtypes "k8s.io/ingress-gce/pkg/neg/types"
	svcnegclient "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned"
	svcneginformers "k8s.io/ingress-gce/pkg/svcneg/client/informers/externalversions"
	"k8s.io/klog/v2"
)

const (
	accessLevelLabel      = "tenancy.gke.io/access-level"
	supervisorAccessLevel = "supervisor"
)

// InformerSet manages the pod-wide shared informers used by the multi-project
// L4 controller (ILB, NetLB, and Standalone NEG). It watches only L4 resources
// (no Ingress, Pod, EndpointSlice, or NEGBinding) and delegates per-tenant
// filtering and handler cleanup to gke-enterprise-mt/pkg/filteredinformer.
type InformerSet struct {
	kubeFactory         informers.SharedInformerFactory
	svcNegFactory       svcneginformers.SharedInformerFactory
	networkFactory      networkinformers.SharedInformerFactory
	nodetopologyFactory nodetopologyinformers.SharedInformerFactory
	l4LBConfigFactory   l4lbconfiginformers.SharedInformerFactory

	// Core Kubernetes informers (always present).
	Service cache.SharedIndexInformer
	Node    cache.SharedIndexInformer

	// Optional CRD informers (created only when corresponding clients are non-nil).
	SvcNeg           cache.SharedIndexInformer
	Network          cache.SharedIndexInformer
	GKENetworkParams cache.SharedIndexInformer
	NodeTopology     cache.SharedIndexInformer
	L4LBConfig       cache.SharedIndexInformer

	// filtered tracks wrapped informers created by FilterByProviderConfig so
	// Cleanup can unregister all tenant event handlers on teardown.
	filtered []*filteredinformer.ProviderConfigFilteredInformer

	started bool
}

// NewInformerSet creates and initializes the pod-wide L4 InformerSet.
// Optional CRD informers are created only when their clients are non-nil.
func NewInformerSet(
	kubeClient kubernetes.Interface,
	svcNegClient svcnegclient.Interface,
	networkClient networkclient.Interface,
	nodeTopologyClient nodetopologyclient.Interface,
	l4LBConfigClient l4lbconfigclient.Interface,
	resyncPeriod metav1.Duration,
) *InformerSet {
	infSet := &InformerSet{}

	infSet.kubeFactory = informers.NewSharedInformerFactory(kubeClient, resyncPeriod.Duration)
	if svcNegClient != nil {
		infSet.svcNegFactory = svcneginformers.NewSharedInformerFactory(svcNegClient, resyncPeriod.Duration)
	}
	if networkClient != nil {
		infSet.networkFactory = networkinformers.NewSharedInformerFactory(networkClient, resyncPeriod.Duration)
	}
	if nodeTopologyClient != nil {
		infSet.nodetopologyFactory = nodetopologyinformers.NewSharedInformerFactory(nodeTopologyClient, resyncPeriod.Duration)
	}
	if l4LBConfigClient != nil {
		infSet.l4LBConfigFactory = l4lbconfiginformers.NewSharedInformerFactory(l4LBConfigClient, resyncPeriod.Duration)
	}

	// Core L4 informers.
	infSet.Service = infSet.kubeFactory.Core().V1().Services().Informer()
	infSet.Node = infSet.kubeFactory.Core().V1().Nodes().Informer()

	// Optional CRD informers.
	if infSet.svcNegFactory != nil {
		svcNegInf := infSet.svcNegFactory.Networking().V1beta1().ServiceNetworkEndpointGroups().Informer()
		if err := svcNegInf.AddIndexers(cache.Indexers{
			negtypes.SvcNegServiceIndex: negtypes.SvcNegServiceIndexFunc,
		}); err != nil {
			klog.Fatalf("failed to add SvcNegServiceIndex to SvcNeg informer: %v", err)
		}
		infSet.SvcNeg = svcNegInf
	}
	if infSet.networkFactory != nil {
		infSet.Network = infSet.networkFactory.Networking().V1().Networks().Informer()
		infSet.GKENetworkParams = infSet.networkFactory.Networking().V1().GKENetworkParamSets().Informer()
	}
	if infSet.nodetopologyFactory != nil {
		infSet.NodeTopology = infSet.nodetopologyFactory.Networking().V1().NodeTopologies().Informer()
	}
	if infSet.l4LBConfigFactory != nil {
		infSet.L4LBConfig = infSet.l4LBConfigFactory.Networking().V1().L4LBConfigs().Informer()
	}

	// Register the ProviderConfig label indexer up front so filtered informers
	// created per ProviderConfig can list by index.
	for _, inf := range infSet.allInformers() {
		if err := addProviderConfigIndexer(inf); err != nil {
			klog.Fatalf("failed to add ProviderConfig indexer: %v", err)
		}
	}

	return infSet
}

func (i *InformerSet) allInformers() []cache.SharedIndexInformer {
	var all []cache.SharedIndexInformer
	for _, inf := range []cache.SharedIndexInformer{
		i.Service,
		i.Node,
		i.SvcNeg,
		i.Network,
		i.GKENetworkParams,
		i.NodeTopology,
		i.L4LBConfig,
	} {
		if inf != nil {
			all = append(all, inf)
		}
	}
	return all
}

func addProviderConfigIndexer(inf cache.SharedIndexInformer) error {
	key := flags.F.ProviderConfigNameLabelKey
	if _, ok := inf.GetIndexer().GetIndexers()[key]; ok {
		return nil
	}
	return inf.AddIndexers(cache.Indexers{key: filteredinformer.NewLabelIndexFunc(key)})
}

// Start starts all underlying informer factories and waits for caches to sync.
// It is idempotent: repeated calls return nil once informers have started.
func (i *InformerSet) Start(stopCh <-chan struct{}, logger klog.Logger) error {
	if i.started {
		logger.V(3).Info("L4 InformerSet already started; skipping")
		return nil
	}

	select {
	case <-stopCh:
		err := fmt.Errorf("stop channel closed before start")
		logger.Error(err, "Cannot start L4 informers")
		return err
	default:
	}

	if i.kubeFactory != nil {
		i.kubeFactory.Start(stopCh)
	}
	if i.svcNegFactory != nil {
		i.svcNegFactory.Start(stopCh)
	}
	if i.networkFactory != nil {
		i.networkFactory.Start(stopCh)
	}
	if i.nodetopologyFactory != nil {
		i.nodetopologyFactory.Start(stopCh)
	}
	if i.l4LBConfigFactory != nil {
		i.l4LBConfigFactory.Start(stopCh)
	}

	i.started = true

	logger.V(2).Info("Waiting for L4 informer caches to sync")
	if !cache.WaitForCacheSync(stopCh, i.CombinedHasSynced()) {
		err := fmt.Errorf("failed to sync L4 informer caches")
		logger.Error(err, "Failed to sync L4 informer caches")
		return err
	}

	logger.V(2).Info("L4 informer caches synced successfully")
	return nil
}

// FilterByProviderConfig returns a new InformerSet whose informers are wrapped
// with ProviderConfig-scoped filtered informers from gke-enterprise-mt.
//
// Only the Node informer sets allowMissing = isSupervisor(pc) so the Supervisor
// sees unlabeled cluster/system nodes while tenant controllers see only their
// own labeled nodes. All remaining informers set allowMissing = false.
func (i *InformerSet) FilterByProviderConfig(pc *providerconfig.ProviderConfig) *InformerSet {
	pcName := ""
	allowMissingNodes := false
	if pc != nil {
		pcName = pc.Name
		allowMissingNodes = isSupervisorProviderConfig(pc)
	}

	filteredSet := &InformerSet{
		started: i.started,
	}

	if i.Service != nil {
		filteredSet.Service = filteredSet.wrap(i.Service, pcName, false)
	}
	if i.Node != nil {
		filteredSet.Node = filteredSet.wrap(i.Node, pcName, allowMissingNodes)
	}
	if i.SvcNeg != nil {
		filteredSet.SvcNeg = filteredSet.wrap(i.SvcNeg, pcName, false)
	}
	if i.Network != nil {
		filteredSet.Network = filteredSet.wrap(i.Network, pcName, false)
	}
	if i.GKENetworkParams != nil {
		filteredSet.GKENetworkParams = filteredSet.wrap(i.GKENetworkParams, pcName, false)
	}
	if i.NodeTopology != nil {
		filteredSet.NodeTopology = filteredSet.wrap(i.NodeTopology, pcName, false)
	}
	if i.L4LBConfig != nil {
		filteredSet.L4LBConfig = filteredSet.wrap(i.L4LBConfig, pcName, false)
	}

	return filteredSet
}

func (i *InformerSet) wrap(inf cache.SharedIndexInformer, providerConfigName string, allowMissing bool) cache.SharedIndexInformer {
	f := filteredinformer.NewFilteredInformer(inf, flags.F.ProviderConfigNameLabelKey, providerConfigName, allowMissing)
	i.filtered = append(i.filtered, f)
	return f
}

// Cleanup unregisters all event handlers registered through the filtered
// informers of a set returned by FilterByProviderConfig. It is safe to call
// more than once.
func (i *InformerSet) Cleanup() {
	for _, f := range i.filtered {
		f.Cleanup()
	}
}

// CombinedHasSynced returns a function that reports true when all non-nil
// informers in the set have synced.
func (i *InformerSet) CombinedHasSynced() func() bool {
	var funcs []func() bool
	for _, inf := range i.allInformers() {
		funcs = append(funcs, inf.HasSynced)
	}
	return func() bool {
		for _, hasSynced := range funcs {
			if !hasSynced() {
				return false
			}
		}
		return true
	}
}

func isSupervisorProviderConfig(pc *providerconfig.ProviderConfig) bool {
	if pc == nil {
		return false
	}
	return pc.Labels[accessLevelLabel] == supervisorAccessLevel
}
