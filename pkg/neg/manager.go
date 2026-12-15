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
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	negv1beta1 "k8s.io/ingress-gce/pkg/apis/svcneg/v1beta1"
	"k8s.io/ingress-gce/pkg/flags"
	l4annotations "k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/neg/metrics"
	"k8s.io/ingress-gce/pkg/neg/metrics/metricscollector"
	"k8s.io/ingress-gce/pkg/neg/readiness"
	negsyncer "k8s.io/ingress-gce/pkg/neg/syncers"
	podlabels "k8s.io/ingress-gce/pkg/neg/syncers/labels"
	"k8s.io/ingress-gce/pkg/neg/syncers/negstatushandler"
	negtypes "k8s.io/ingress-gce/pkg/neg/types"
	"k8s.io/ingress-gce/pkg/negannotation"
	svcnegclient "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/ingress-gce/pkg/utils/common"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/ingress-gce/pkg/utils/patch"
	"k8s.io/ingress-gce/pkg/utils/zonegetter"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

var errNegGCInProgress = errors.New("NEG garbage collection is in progress")

type serviceKey struct {
	namespace string
	name      string
}

func (k serviceKey) Key() string {
	return fmt.Sprintf("%s/%s", k.namespace, k.name)
}

type preprovisioningZonesKey struct {
	serviceKey
	negType negtypes.NetworkEndpointType
}

// syncerManager contains all the active syncer goroutines and manage their lifecycle.
type syncerManager struct {
	namer      negtypes.NetworkEndpointGroupNamer
	l4Namer    namer.L4ResourcesNamer
	recorder   record.EventRecorder
	cloud      negtypes.NetworkEndpointGroupCloud
	zoneGetter *zonegetter.ZoneGetter

	nodeLister          cache.Indexer
	podLister           cache.Indexer
	serviceLister       cache.Indexer
	endpointSliceLister cache.Indexer
	svcNegLister        cache.Indexer

	// TODO: lock per service instead of global lock
	mu sync.Mutex
	// svcPortMap is the canonical indicator for whether a service needs NEG.
	// key consists of service namespace and name. Value is a map of ServicePort
	// Port:TargetPort, which represents ports that require NEG.
	// Must only be mutated via setServicePortsLocked or deleteServicePortsLocked
	// so desiredNegNames stays in sync.
	svcPortMap map[serviceKey]negtypes.PortInfoMap
	// desiredNegNames ref-counts NEG names currently desired in svcPortMap.
	// Protected by mu.
	desiredNegNames map[string]int
	// gcInProgress tracks NEG names with an in-flight GCE delete call.
	// Protected by mu.
	gcInProgress map[string]struct{}
	// svcPreprovisioningZonesMap keeps track of services with pre-provisioning zones annotations per NEG type.
	// Key consists of service namespace, name, and NEG type. Value contains the last known set of zone names.
	svcPreprovisioningZonesMap map[preprovisioningZonesKey]sets.Set[string]
	// syncerMap stores the NEG syncer
	// key consists of service namespace, name and targetPort. Value is the corresponding syncer.
	syncerMap map[negtypes.NegSyncerKey]negtypes.NegSyncer
	// syncCollector collect sync related metrics
	syncerMetrics *metricscollector.SyncerMetrics

	// reflector handles NEG readiness gate and conditions for pods in NEG.
	reflector readiness.Reflector
	//svcNegClient handles lifecycle operations for NEG CRs
	svcNegClient svcnegclient.Interface

	// kubeSystemUID is used to by syncers when NEG CRD is enabled
	kubeSystemUID types.UID

	// clusterURL is the URL of the cluster used in NEG descriptions
	clusterURL string

	// enableNonGcpMode indicates whether nonGcpMode have been enabled
	// This will make all NEGs created by NEG controller to be NON_GCP_PRIVATE_IP_PORT type.
	enableNonGcpMode bool

	// enableDualStackNEG indicates if IPv6 endpoints should be considered while
	// reconciling NEGs.
	enableDualStackNEG bool

	// Number of goroutines created for NEG garbage collection. This value
	// controls the maximum number of concurrent calls that can be made to the GCE
	// NEG Delete API.
	numGCWorkers int

	logger klog.Logger

	// zone maps keep track of the last set of zones the neg controller has seen
	// for their respective NEG types. zone maps are protected by the mu mutex.
	vmIpPortZoneMap map[string]struct{}

	// lpConfig configures the pod label to be propagated to NEG endpoints.
	lpConfig podlabels.PodLabelPropagationConfig

	// includeDrainNodesL4Local indicates whether to include draining nodes for L4 local mode NEGs
	includeDrainNodesL4Local bool

	negMetrics *metrics.NegMetrics

	// enableIPv6NodeNEGEndpoints indicates if IPv6 endpoints should be considered while
	// calculating subsets for GCE_VM_IP NEGs. This flag should only be enabled if
	// dual-stack NEGs are enabled.
	enableIPv6NodeNEGEndpoints bool
}

func newSyncerManager(namer negtypes.NetworkEndpointGroupNamer,
	l4Namer namer.L4ResourcesNamer,
	recorder record.EventRecorder,
	cloud negtypes.NetworkEndpointGroupCloud,
	zoneGetter *zonegetter.ZoneGetter,
	svcNegClient svcnegclient.Interface,
	kubeSystemUID types.UID,
	clusterURL string,
	podLister cache.Indexer,
	serviceLister cache.Indexer,
	endpointSliceLister cache.Indexer,
	nodeLister cache.Indexer,
	svcNegLister cache.Indexer,
	syncerMetrics *metricscollector.SyncerMetrics,
	enableNonGcpMode bool,
	enableDualStackNEG bool,
	enableIPv6NodeNEGEndpoints bool,
	numGCWorkers int,
	lpConfig podlabels.PodLabelPropagationConfig,
	logger klog.Logger,
	negMetrics *metrics.NegMetrics,
	includeDrainNodesL4Local bool) *syncerManager {

	var vmIpPortZoneMap map[string]struct{}
	updateZoneMap(&vmIpPortZoneMap, negtypes.NodeFilterForNetworkEndpointType(negtypes.VmIpPortEndpointType), zoneGetter, logger, negMetrics)

	return &syncerManager{
		namer:                      namer,
		l4Namer:                    l4Namer,
		recorder:                   recorder,
		cloud:                      cloud,
		zoneGetter:                 zoneGetter,
		nodeLister:                 nodeLister,
		podLister:                  podLister,
		serviceLister:              serviceLister,
		endpointSliceLister:        endpointSliceLister,
		svcNegLister:               svcNegLister,
		svcPortMap:                 make(map[serviceKey]negtypes.PortInfoMap),
		desiredNegNames:            make(map[string]int),
		gcInProgress:               make(map[string]struct{}),
		svcPreprovisioningZonesMap: make(map[preprovisioningZonesKey]sets.Set[string]),
		syncerMap:                  make(map[negtypes.NegSyncerKey]negtypes.NegSyncer),
		syncerMetrics:              syncerMetrics,
		svcNegClient:               svcNegClient,
		kubeSystemUID:              kubeSystemUID,
		clusterURL:                 clusterURL,
		enableNonGcpMode:           enableNonGcpMode,
		enableDualStackNEG:         enableDualStackNEG,
		enableIPv6NodeNEGEndpoints: enableIPv6NodeNEGEndpoints,
		numGCWorkers:               numGCWorkers,
		logger:                     logger,
		vmIpPortZoneMap:            vmIpPortZoneMap,
		lpConfig:                   lpConfig,
		includeDrainNodesL4Local:   includeDrainNodesL4Local,
		negMetrics:                 negMetrics,
	}
}

// InitializeDesiredState pre-populates desired NEG ports from existing Services
// so GC does not delete their NEGs before service workers process them.
func (manager *syncerManager) InitializeDesiredState(svcPorts map[types.NamespacedName]negtypes.PortInfoMap) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	for svc, portInfoMap := range svcPorts {
		if len(portInfoMap) == 0 {
			continue
		}
		key := getServiceKey(svc.Namespace, svc.Name)
		if _, exists := manager.svcPortMap[key]; exists {
			continue
		}
		manager.setServicePortsLocked(key, portInfoMap)
	}
}

func (manager *syncerManager) setServicePortsLocked(key serviceKey, newPorts negtypes.PortInfoMap) {
	if oldPorts, ok := manager.svcPortMap[key]; ok {
		manager.removeDesiredPortsLocked(oldPorts)
	}
	manager.svcPortMap[key] = newPorts
	manager.addDesiredPortsLocked(newPorts)
}

func (manager *syncerManager) deleteServicePortsLocked(key serviceKey) {
	if oldPorts, ok := manager.svcPortMap[key]; ok {
		manager.removeDesiredPortsLocked(oldPorts)
		delete(manager.svcPortMap, key)
	}
}

func (manager *syncerManager) addDesiredPortsLocked(ports negtypes.PortInfoMap) {
	for _, portInfo := range ports {
		manager.desiredNegNames[portInfo.NegName]++
	}
}

func (manager *syncerManager) removeDesiredPortsLocked(ports negtypes.PortInfoMap) {
	for _, portInfo := range ports {
		if count := manager.desiredNegNames[portInfo.NegName]; count <= 1 {
			delete(manager.desiredNegNames, portInfo.NegName)
		} else {
			manager.desiredNegNames[portInfo.NegName] = count - 1
		}
	}
}

func (manager *syncerManager) isNegDesiredLocked(negName string) bool {
	return manager.desiredNegNames[negName] > 0
}

func (manager *syncerManager) hasShuttingDownSyncerLocked(negName string) bool {
	for syncerKey, syncer := range manager.syncerMap {
		if syncerKey.NegName == negName && syncer.IsShuttingDown() {
			return true
		}
	}
	return false
}

func (manager *syncerManager) isNegDesiredOrShuttingDownLocked(negName string) bool {
	return manager.isNegDesiredLocked(negName) || manager.hasShuttingDownSyncerLocked(negName)
}

// EnsureSyncer starts and stops syncers based on the input service ports. Returns the number of
// syncers that were successfully created and the number of syncers that failed to be created
func (manager *syncerManager) EnsureSyncers(namespace, name string, newPorts negtypes.PortInfoMap) (int, int, error) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	start := time.Now()
	key := getServiceKey(namespace, name)

	preprovisioningZonesChanged := map[negtypes.NetworkEndpointType]bool{
		negtypes.VmIpPortEndpointType: flags.F.EnableNEGPreprovisioning && manager.updatePreprovisioningZones(key, negtypes.VmIpPortEndpointType),
		negtypes.VmIpEndpointType:     flags.F.EnableL4StandaloneNEGs && flags.F.EnableL4StandaloneNEGPreprovisioning && manager.updatePreprovisioningZones(key, negtypes.VmIpEndpointType),
	}

	currentPorts, ok := manager.svcPortMap[key]
	if !ok {
		currentPorts = make(negtypes.PortInfoMap)
	}

	removes := currentPorts.Difference(newPorts)
	adds := newPorts.Difference(currentPorts)
	// There may be duplicate ports in adds and removes due to difference in readinessGate flag
	// Service/Ingress config changes can cause readinessGate to be turn on or off for the same service port.
	// By removing the duplicate ports in removes and adds, this prevents disruption of NEG syncer due to the config changes
	// Hence, Existing NEG syncer for the service port will always work
	manager.removeCommonPorts(adds, removes)
	// Update desired state first so any concurrent GC sees these NEGs as desired
	// and aborts further deletions.
	manager.setServicePortsLocked(key, newPorts)
	manager.logger.V(3).Info("EnsureSyncer is syncing ports", "service", klog.KRef(namespace, name), "ports", fmt.Sprintf("%+v", newPorts), "portsToRemove", fmt.Sprintf("%+v", removes), "portsToAdd", fmt.Sprintf("%+v", adds))

	errList := []error{}

	// Stop syncers for ports that are removed
	for svcPort, portInfo := range removes {
		syncer, ok := manager.syncerMap[manager.getSyncerKey(namespace, name, svcPort, portInfo)]
		if ok {
			syncer.Stop()
		}

		err := manager.ensureDeleteSvcNegCR(namespace, portInfo.NegName)
		if err != nil {
			errList = append(errList, err)
		}
	}

	// Start/ensure a syncer is running for each port in newPorts.
	var wg sync.WaitGroup
	var stateMu sync.Mutex
	errListSyncerStart := []error{}
	var gcInProgressErrs []error
	for svcPort, portInfo := range newPorts {
		if _, deleting := manager.gcInProgress[portInfo.NegName]; deleting {
			manager.logger.V(2).Info("Deferring NEG syncer start while GC deletion is in progress", "service", klog.KRef(namespace, name), "negName", portInfo.NegName)
			gcInProgressErrs = append(gcInProgressErrs, fmt.Errorf("NEG %s: %w", portInfo.NegName, errNegGCInProgress))
			continue
		}

		// Start each syncer in parallel to avoid waiting for blocking ensureSvcNegCR()
		wg.Go(func() {

			// To ensure that a NEG CR always exists during the lifecycle of a NEG, do not create a
			// syncer for the NEG until the NEG CR is successfully created. This will reduce the
			// possibility of invalid states and reduces complexity of garbage collection
			// To reduce the possibility of NEGs being leaked, ensure a SvcNeg CR exists for every
			// desired port.
			err := manager.ensureSvcNegCR(key, portInfo)

			// acquire lock to update syncerMap and the error list
			stateMu.Lock()
			defer stateMu.Unlock()

			if err != nil {
				errListSyncerStart = append(errListSyncerStart, fmt.Errorf("failed to ensure svc neg cr %s/%s/%d for port: %w ", namespace, portInfo.NegName, svcPort.ServicePort, err))
				return
			}

			syncerKey := manager.getSyncerKey(namespace, name, svcPort, portInfo)
			syncer, ok := manager.syncerMap[syncerKey]
			if !ok {
				// determine the implementation that calculates NEG endpoints on each sync.
				epc := negsyncer.GetEndpointsCalculator(
					manager.podLister,
					manager.nodeLister,
					manager.serviceLister,
					manager.zoneGetter,
					syncerKey,
					portInfo.EpCalculatorMode,
					manager.logger.WithValues("service", klog.KRef(syncerKey.Namespace, syncerKey.Name), "negName", syncerKey.NegName),
					manager.enableDualStackNEG,
					manager.enableIPv6NodeNEGEndpoints,
					manager.syncerMetrics,
					&portInfo.NetworkInfo,
					portInfo.L4LBType,
					manager.negMetrics,
				)
				nonDefaultSubnetNEGNamer := manager.namer
				if syncerKey.NegType == negtypes.VmIpEndpointType {
					nonDefaultSubnetNEGNamer = manager.l4Namer
				}

				statusHandler := negstatushandler.NewSvcNegStatusHandler(
					manager.svcNegClient,
					manager.svcNegLister,
					syncerKey.Namespace,
					syncerKey.NegName,
					portInfo.NetworkInfo,
					manager.zoneGetter,
					manager.negMetrics,
					manager.logger,
				)

				syncer = negsyncer.NewTransactionSyncer(
					syncerKey,
					manager.recorder,
					manager.cloud,
					manager.zoneGetter,
					manager.podLister,
					manager.serviceLister,
					manager.endpointSliceLister,
					manager.nodeLister,
					statusHandler,
					manager.reflector,
					epc,
					string(manager.kubeSystemUID),
					manager.clusterURL,
					manager.syncerMetrics,
					portInfo.CustomName,
					true,
					manager.logger,
					manager.lpConfig,
					manager.enableDualStackNEG,
					portInfo.NetworkInfo,
					nonDefaultSubnetNEGNamer,
					manager.negMetrics,
				)
				manager.syncerMap[syncerKey] = syncer
			}

			if syncer.IsStopped() {
				if err := syncer.Start(); err != nil {
					errListSyncerStart = append(errListSyncerStart, err)
					return
				}
			} else if preprovisioningZonesChanged[syncerKey.NegType] {
				// directly run the sync if user changed pre-provisioning zones annotation
				syncer.Sync()
			}
		})
	}
	wg.Wait()
	errListSyncerStart = append(errListSyncerStart, gcInProgressErrs...)

	errorSyncers := len(errListSyncerStart)
	successfulSyncers := len(newPorts) - errorSyncers

	errList = append(errList, errListSyncerStart...)
	err := utilerrors.NewAggregate(errList)
	manager.negMetrics.PublishNegManagerProcessMetrics(metrics.SyncProcess, err, start)

	return successfulSyncers, errorSyncers, err
}

// updatePreprovisioningZones updates the tracked pre-provisioning zones for the service
// and NEG type, and returns true if they have changed.
func (manager *syncerManager) updatePreprovisioningZones(key serviceKey, negType negtypes.NetworkEndpointType) bool {
	// get preprovisioning zones from service annotation
	newZones := sets.New[string]()
	obj, exists, err := manager.serviceLister.GetByKey(key.Key())
	if err != nil {
		manager.logger.Error(err, "Failed to retrieve service from store when checking pre-provisioning zones", "service", key.Key(), "negType", negType)
	} else if exists {
		if service, ok := obj.(*v1.Service); ok && service != nil {
			var zones []string
			var parseErr error
			switch negType {
			case negtypes.VmIpPortEndpointType:
				zones, parseErr = negannotation.GetPreprovisioningZonesAnnotation(service)
			case negtypes.VmIpEndpointType:
				if l4annotations.HasLoadBalancerClass(service, l4annotations.StandalonePassthroughNegLoadBalancerClass) {
					zones, parseErr = l4annotations.StandaloneNEGPreprovisioningZonesAnnotation(service)
				}
			}
			if parseErr != nil {
				manager.logger.Error(parseErr, "Failed to parse pre-provisioning zones annotation", "service", key.Key(), "negType", negType)
			} else {
				newZones.Insert(zones...)
			}
		}
	}

	// get last known preprovisioning zones for the service
	mapKey := preprovisioningZonesKey{serviceKey: key, negType: negType}
	oldZones, ok := manager.svcPreprovisioningZonesMap[mapKey]
	if !ok {
		oldZones = sets.New[string]()
	}

	// compare and store them if there is a change
	zonesChanged := !oldZones.Equal(newZones)
	if zonesChanged {
		if newZones.Len() == 0 {
			delete(manager.svcPreprovisioningZonesMap, mapKey)
		} else {
			manager.svcPreprovisioningZonesMap[mapKey] = newZones
		}
	}
	return zonesChanged
}

// StopSyncer stops all syncers for the input service.
func (manager *syncerManager) StopSyncer(namespace, name string) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	key := getServiceKey(namespace, name)
	if ports, ok := manager.svcPortMap[key]; ok {
		for svcPort, portInfo := range ports {
			if syncer, ok := manager.syncerMap[manager.getSyncerKey(namespace, name, svcPort, portInfo)]; ok {
				syncer.Stop()
			}
		}
		manager.deleteServicePortsLocked(key)
		delete(manager.svcPreprovisioningZonesMap, preprovisioningZonesKey{serviceKey: key, negType: negtypes.VmIpPortEndpointType})
		delete(manager.svcPreprovisioningZonesMap, preprovisioningZonesKey{serviceKey: key, negType: negtypes.VmIpEndpointType})
	}
}

// Sync signals all syncers related to the service to sync.
func (manager *syncerManager) Sync(namespace, name string) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	key := getServiceKey(namespace, name)
	if portInfoMap, ok := manager.svcPortMap[key]; ok {
		for svcPort, portInfo := range portInfoMap {
			if syncer, ok := manager.syncerMap[manager.getSyncerKey(namespace, name, svcPort, portInfo)]; ok {
				if !syncer.IsStopped() {
					syncer.Sync()
				}
			}
		}
	}
}

// SyncNodes signals all GCE_VM_IP syncers to sync.
// Only these use nodes selected at random as endpoints and hence need to sync upon node updates.
func (manager *syncerManager) SyncNodes() {
	manager.mu.Lock()
	defer manager.mu.Unlock()

	// When a zone change occurs (new zone is added or deleted), a sync should be triggered
	isVmIpPortZoneChange := updateZoneMap(&manager.vmIpPortZoneMap, negtypes.NodeFilterForNetworkEndpointType(negtypes.VmIpPortEndpointType), manager.zoneGetter, manager.logger, manager.negMetrics)

	for key, syncer := range manager.syncerMap {
		manager.logger.V(1).Info("SyncNodes: Evaluating sync decision for syncer", "negSyncerKey", key.String())

		if syncer.IsStopped() {
			manager.logger.V(1).Info("SyncNodes: Syncer is already stopped; not syncing.", "negSyncerKey", key.String())
			continue
		}

		switch key.NegType {

		case negtypes.VmIpEndpointType:
			manager.logger.V(1).Info("SyncNodes: Triggering sync", "negSyncerKey", key.String(), "negSyncerType", key.NegType)
			syncer.Sync()

		case negtypes.VmIpPortEndpointType, negtypes.NonGCPPrivateEndpointType:
			if isVmIpPortZoneChange {
				manager.logger.V(1).Info("SyncNodes: Triggering sync because of zone change", "negSyncerKey", key.String(), "negSyncerType", key.NegType)
				syncer.Sync()
			} else {
				manager.logger.V(1).Info("SyncNodes: Not triggering sync since no zone change", "negSyncerKey", key.String(), "negSyncerType", key.NegType)
			}

		default:
			manager.logger.Error(nil, "SyncNodes: Not triggering sync for syncer of unknown type", "negSyncerType", key.NegType)
		}
	}
}

// SyncAllSyncers signals all syncers to sync.
func (manager *syncerManager) SyncAllSyncers() {
	manager.mu.Lock()
	defer manager.mu.Unlock()

	for key, syncer := range manager.syncerMap {
		if syncer.IsStopped() {
			manager.logger.V(1).Info("SyncAllSyncers: Syncer is already stopped; not syncing.", "negSyncerKey", key.String())
			continue
		}
		syncer.Sync()
	}
}

// updateZoneMap updates the existingZoneMap with the latest zones and returns
// true if the zones have changed. The caller must obtain mu mutex of the
// manager before calling this function since it modifies the passed
// existingZoneMap.
func updateZoneMap(existingZoneMap *map[string]struct{}, nodeFilter zonegetter.Filter, zoneGetter *zonegetter.ZoneGetter, logger klog.Logger, m *metrics.NegMetrics) bool {
	zones, err := zoneGetter.ListZones(nodeFilter, logger)
	if err != nil {
		logger.Error(err, "Unable to list zones")
		m.PublishNegControllerErrorCountMetrics(err, true)
		return false
	}

	newZoneMap := make(map[string]struct{})
	for _, zone := range zones {
		newZoneMap[zone] = struct{}{}
	}

	zoneChange := !reflect.DeepEqual(*existingZoneMap, newZoneMap)
	*existingZoneMap = newZoneMap

	return zoneChange
}

// ShutDown signals all syncers to stop
func (manager *syncerManager) ShutDown() {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	for _, s := range manager.syncerMap {
		s.Stop()
	}
}

// GC garbage collects syncers and NEGs.
func (manager *syncerManager) GC() error {
	manager.logger.V(2).Info("Start NEG garbage collection.")
	defer manager.logger.V(2).Info("NEG garbage collection finished.")
	start := time.Now()
	// Garbage collect Syncers
	manager.garbageCollectSyncer()

	// Garbage collect NEGs
	var err error
	err = manager.garbageCollectNEGWithCRD()
	if err != nil {
		err = fmt.Errorf("failed to garbage collect negs: %w", err)
	}
	manager.negMetrics.PublishNegManagerProcessMetrics(metrics.GCProcess, err, start)
	return err
}

// ReadinessGateEnabledNegs returns a list of NEGs which has readiness gate enabled for the input pod's namespace and labels.
func (manager *syncerManager) ReadinessGateEnabledNegs(namespace string, podLabels map[string]string) []string {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	ret := sets.NewString()
	for svcKey, portMap := range manager.svcPortMap {
		if svcKey.namespace != namespace {
			continue
		}

		obj, exists, err := manager.serviceLister.GetByKey(svcKey.Key())
		if err != nil {
			manager.logger.Error(err, "Failed to retrieve service from store", "service", svcKey.Key())
			manager.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
			continue
		}

		if !exists {
			continue
		}

		service := obj.(*v1.Service)

		if service.Spec.Selector == nil {
			// services with nil selectors match nothing, not everything.
			continue
		}

		selector := labels.Set(service.Spec.Selector).AsSelectorPreValidated()
		if selector.Matches(labels.Set(podLabels)) {
			ret = ret.Union(portMap.NegsWithReadinessGate())
		}
	}
	return ret.List()
}

// ReadinessGateEnabled returns true if the NEG requires readiness feedback
func (manager *syncerManager) ReadinessGateEnabled(syncerKey negtypes.NegSyncerKey) bool {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if v, ok := manager.svcPortMap[serviceKey{namespace: syncerKey.Namespace, name: syncerKey.Name}]; ok {
		if info, ok := v[negtypes.PortInfoMapKey{ServicePort: syncerKey.PortTuple.Port}]; ok {
			return info.ReadinessGate
		}
	}
	return false
}

// ensureDeleteSvcNegCR will set the deletion timestamp for the specified NEG CR based
// on the given neg name. If the Deletion timestamp has already been set on the CR, no
// change will occur.
func (manager *syncerManager) ensureDeleteSvcNegCR(namespace, negName string) error {
	obj, exists, err := manager.svcNegLister.GetByKey(fmt.Sprintf("%s/%s", namespace, negName))
	if err != nil {
		return fmt.Errorf("failed retrieving neg %s/%s to delete: %w", namespace, negName, err)
	}
	if !exists {
		return nil
	}
	neg := obj.(*negv1beta1.ServiceNetworkEndpointGroup)

	if neg.GetDeletionTimestamp().IsZero() {
		start := time.Now()
		err = manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(namespace).Delete(context.Background(), negName, metav1.DeleteOptions{})
		manager.negMetrics.PublishK8sRequestCountMetrics(start, metrics.DeleteRequest, err)
		if err != nil {
			return fmt.Errorf("errored while deleting neg cr %s/%s: %w", negName, namespace, err)
		}
		manager.logger.V(2).Info("Deleted neg cr", "svcneg", klog.KRef(namespace, negName))
	}
	return nil
}

// garbageCollectSyncer removes stopped syncer from syncerMap
func (manager *syncerManager) garbageCollectSyncer() {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	for key, syncer := range manager.syncerMap {
		if syncer.IsStopped() && !syncer.IsShuttingDown() {
			delete(manager.syncerMap, key)
			manager.syncerMetrics.DeleteSyncer(key)
		}
	}
}

type deletionCandidate struct {
	neg *negv1beta1.ServiceNetworkEndpointGroup
	// tbdOnly indicates that only the NEGs that are in the TBD state should be deleted
	tbdOnly bool
}

// garbageCollectNEGWithCRD uses the NEG CRs and the svcPortMap to determine which NEGs
// need to be garbage collected. Neg CRs that do not have a configuration in the svcPortMap will deleted
// along with all corresponding NEGs in the CR's list of NetworkEndpointGroups. If NEG deletion fails in
// the cloud, the corresponding Neg CR will not be deleted
func (manager *syncerManager) garbageCollectNEGWithCRD() error {

	deletionCandidates := map[string]deletionCandidate{}
	negCRs := manager.svcNegLister.List()
	for _, obj := range negCRs {
		neg := obj.(*negv1beta1.ServiceNetworkEndpointGroup)
		deletionCandidates[neg.Name] = deletionCandidate{neg: neg, tbdOnly: false}
	}

	func() {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		for _, portInfoMap := range manager.svcPortMap {
			for _, portInfo := range portInfoMap {
				// Manager svcPortMap replicates the desired state of services, so svcPortMap is the source of truth
				// and determining factor to find deletion candidates. In the best case, neg cr will have a deletion
				// timestamp, the neg config will not exist in the svcPortMap, and both CR and neg will be deleted.
				// In the situation a neg config is in the svcPortMap but the CR has a deletion timestamp, then
				// neither the neg nor CR will not be deleted. In the situation a neg config is not in the svcPortMap,
				// but the CR does not have a deletion timestamp, both CR and neg will be deleted.
				candidate, ok := deletionCandidates[portInfo.NegName]
				if ok {
					if !containsTBDNeg(candidate.neg) {
						delete(deletionCandidates, portInfo.NegName)
					} else {
						deletionCandidates[portInfo.NegName] = deletionCandidate{neg: candidate.neg, tbdOnly: true}
					}
				}
			}
		}
	}()

	var errList []error
	// errListMutex protects writes to errList. It should be acquired when one
	// expects concurrent writes to errList.
	var errListMutex sync.Mutex

	// Deletion candidate NEGs should be deleted from all zones, even ones that
	// currently don't have any Ready nodes.
	zones, err := manager.zoneGetter.ListZones(zonegetter.AllNodesFilter, manager.logger)
	if err != nil {
		errList = append(errList, fmt.Errorf("failed to get zones during garbage collection: %w", err))
	}

	deletionCandidatesChan := make(chan deletionCandidate, len(deletionCandidates))
	for _, dc := range deletionCandidates {
		deletionCandidatesChan <- dc
	}
	close(deletionCandidatesChan)

	wg := sync.WaitGroup{}
	wg.Add(len(deletionCandidates))
	for i := 0; i < manager.numGCWorkers; i++ {
		go func() {
			for svcNegCR := range deletionCandidatesChan {
				errs := manager.processNEGDeletionCandidate(svcNegCR, zones)

				errListMutex.Lock()
				errList = append(errList, errs...)
				errListMutex.Unlock()

				wg.Done()
			}
		}()
	}
	wg.Wait()

	return utilerrors.NewAggregate(errList)
}

func containsTBDNeg(negCR *negv1beta1.ServiceNetworkEndpointGroup) bool {
	for _, negRef := range negCR.Status.NetworkEndpointGroups {
		if negRef.State == negv1beta1.ToBeDeletedState {
			return true
		}
	}
	return false
}

// processNEGDeletionCandidate attempts to delete `svcNegCR` and all NEGs
// associated with it. In case when `svcNegCR` does not have ample information
// about the zones associated with this NEG, it will attempt to delete the NEG
// from all zones specified through the `zones` slice. If the candidate has the
// tbdObly flag set to true, then only the NEGs in the candidate that have the
// state TO_BE_DELETED will be deleted. At the end, the SvcNeg resource is updated
// with the current state of NEGs that the neg controller is aware about.
func (manager *syncerManager) processNEGDeletionCandidate(candidate deletionCandidate, zones []string) []error {
	svcNegCR := candidate.neg
	manager.logger.Info("Count of NEGs referenced by SvcNegCR", "svcneg", klog.KObj(svcNegCR), "count", len(svcNegCR.Status.NetworkEndpointGroups), "tbdOnly", candidate.tbdOnly)
	var errList []error
	shouldDeleteNegCR := true

	deleteByZone := len(svcNegCR.Status.NetworkEndpointGroups) == 0
	// Change this to a map from NEG name to sets once we allow multiple NEGs
	// in a specific zone(multi-subnet cluster).
	deletedNegs := make(map[negtypes.NegInfo]struct{})

	for _, negRef := range svcNegCR.Status.NetworkEndpointGroups {
		if candidate.tbdOnly {
			if negRef.State != negv1beta1.ToBeDeletedState {
				continue
			}
			if !manager.isNegRefStillTBD(svcNegCR, negRef.SelfLink) {
				manager.logger.V(2).Info("Skipping TO_BE_DELETED NEG deletion because reference is no longer TO_BE_DELETED", "svcneg", klog.KObj(svcNegCR), "selfLink", negRef.SelfLink)
				continue
			}
		}
		resourceID, err := cloud.ParseResourceURL(negRef.SelfLink)
		// ParseResourceURL returns no key and no error for a project URL.
		if err == nil && resourceID.Key == nil {
			err = fmt.Errorf("selflink %q does not contain a resource name", negRef.SelfLink)
		}
		if err != nil {
			errList = append(errList, fmt.Errorf("failed to parse selflink for neg cr %s/%s: %s", svcNegCR.Namespace, svcNegCR.Name, err))
			if candidate.tbdOnly {

				// This case should not be possible and likely means someone has manually manipulated the
				// svcneg resource. We do not have a good way of detecting what is wrong and believe user
				// intervention is safer than accidentally deleting a NEG that is being used.
				eventMsg := fmt.Sprintf("Detected TO_BE_DELETED NEGs, but unable to parse selflink %s. Please manually delete the NEG and remove the corresponding reference from the svcneg resource", negRef.SelfLink)
				manager.recorder.Event(svcNegCR, v1.EventTypeWarning, negtypes.NegGCError, eventMsg)
				continue
			}
			deleteByZone = true
			continue
		}
		negType := negTypeFromCR(svcNegCR, negRef.NetworkEndpointType)
		var negDeleted bool
		if candidate.tbdOnly {
			negDeleted = manager.deleteNegOrReportErr(resourceID.Key.Name, resourceID.Key.Zone, svcNegCR, negType, &errList)
		} else {
			var aborted bool
			negDeleted, aborted = manager.deleteNegIfStillUnused(resourceID.Key.Name, resourceID.Key.Zone, svcNegCR, negType, &errList)
			if aborted {
				return errList
			}
		}
		if negDeleted {
			deletedNegs[negtypes.NegInfo{Name: resourceID.Key.Name, Zone: resourceID.Key.Zone}] = struct{}{}
		}
		shouldDeleteNegCR = shouldDeleteNegCR && negDeleted
	}

	if deleteByZone {
		// There are no NEG references with the NEG type, so it must be inferred from the CR labels.
		negType := negTypeFromCR(svcNegCR, "")
		manager.logger.V(2).Info("Deletion candidate has 0 NEG reference", "svcneg", klog.KObj(svcNegCR), "svcNegCR", svcNegCR)
		for _, zone := range zones {
			negDeleted, aborted := manager.deleteNegIfStillUnused(svcNegCR.Name, zone, svcNegCR, negType, &errList)
			if aborted {
				return errList
			}
			if negDeleted {
				deletedNegs[negtypes.NegInfo{Name: svcNegCR.Name, Zone: zone}] = struct{}{}
			}
			shouldDeleteNegCR = shouldDeleteNegCR && negDeleted
		}
	}

	if !shouldDeleteNegCR || candidate.tbdOnly {
		// Since no more NEG deletion will be happening at this point, and NEG
		// CR will not be deleted, clear the reference for deleted NEGs in the
		// NEG CR.
		if len(deletedNegs) != 0 {
			if !candidate.tbdOnly && manager.isNegDesiredOrShuttingDown(svcNegCR.Name) {
				manager.logger.V(2).Info("NEG CR is still desired or syncer is shutting down, skipping status patch", "svcneg", klog.KObj(svcNegCR))
				return errList
			}
			obj, exists, err := manager.svcNegLister.GetByKey(fmt.Sprintf("%s/%s", svcNegCR.Namespace, svcNegCR.Name))
			if err != nil {
				errList = append(errList, err)
				return errList
			}
			if !exists {
				return errList
			}
			latestCR, ok := obj.(*negv1beta1.ServiceNetworkEndpointGroup)
			if !ok {
				errList = append(errList, fmt.Errorf("unexpected type %T for svcneg %s/%s", obj, svcNegCR.Namespace, svcNegCR.Name))
				return errList
			}
			updatedCR := latestCR.DeepCopy()

			if errs := ensureExistingNegRef(updatedCR, deletedNegs); len(errs) != 0 {
				errList = append(errList, errs...)
			}
			if _, err := patchNegStatus(manager.svcNegClient, *latestCR, *updatedCR, manager.negMetrics); err != nil {
				errList = append(errList, err)
			}
		}
		return errList
	}

	func() {
		manager.mu.Lock()
		defer manager.mu.Unlock()

		// Verify that the NEG is still not wanted before deleting the CR.
		if manager.isNegDesiredOrShuttingDownLocked(svcNegCR.Name) {
			manager.logger.V(2).Info("NEG CR is still desired or syncer is shutting down, skipping deletion", "svcneg", klog.KObj(svcNegCR))
			return
		}

		manager.logger.V(2).Info("Deleting NEG CR", "svcneg", klog.KObj(svcNegCR))
		err := deleteSvcNegCR(manager.svcNegClient, svcNegCR, manager.logger, manager.negMetrics)
		if err != nil {
			manager.logger.V(2).Error(err, "Error when deleting NEG CR", "svcneg", klog.KObj(svcNegCR))
			errList = append(errList, err)
			return
		}
		manager.logger.V(2).Info("Deleted NEG CR", "svcneg", klog.KObj(svcNegCR))
	}()

	return errList
}

func (manager *syncerManager) isNegDesiredOrShuttingDown(negName string) bool {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	return manager.isNegDesiredOrShuttingDownLocked(negName)
}

func (manager *syncerManager) tryStartNegGC(negName string) bool {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.isNegDesiredOrShuttingDownLocked(negName) {
		return false
	}
	manager.gcInProgress[negName] = struct{}{}
	return true
}

func (manager *syncerManager) finishNegGC(negName string) {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	delete(manager.gcInProgress, negName)
}

// deleteNegIfStillUnused re-checks under mu that the NEG is neither desired nor
// shutting down, marks it as gcInProgress for the single-zone cloud delete, and
// clears gcInProgress when the delete returns.
func (manager *syncerManager) deleteNegIfStillUnused(name, zone string, svcNegCR *negv1beta1.ServiceNetworkEndpointGroup, negType negv1beta1.NetworkEndpointType, errList *[]error) (deleted bool, aborted bool) {
	if !manager.tryStartNegGC(svcNegCR.Name) {
		manager.logger.V(2).Info("Aborting NEG deletion because NEG is desired or syncer is still shutting down", "svcneg", klog.KObj(svcNegCR), "negName", name, "zone", zone)
		return false, true
	}
	defer manager.finishNegGC(svcNegCR.Name)

	return manager.deleteNegOrReportErr(name, zone, svcNegCR, negType, errList), false
}

// isNegRefStillTBD checks the latest cached SvcNEG CR to verify the given
// NEG reference is still in TO_BE_DELETED state.
func (manager *syncerManager) isNegRefStillTBD(svcNegCR *negv1beta1.ServiceNetworkEndpointGroup, selfLink string) bool {
	obj, exists, err := manager.svcNegLister.GetByKey(fmt.Sprintf("%s/%s", svcNegCR.Namespace, svcNegCR.Name))
	if err != nil || !exists {
		return false
	}
	latestCR, ok := obj.(*negv1beta1.ServiceNetworkEndpointGroup)
	if !ok {
		return false
	}
	for _, ref := range latestCR.Status.NetworkEndpointGroups {
		if ref.SelfLink == selfLink {
			return ref.State == negv1beta1.ToBeDeletedState
		}
	}
	return false
}

// deleteNegOrReportErr will attempt to delete the specified NEG resource in the
// cloud. Successful deletion is indicated by returning `true` and a failure
// would return `false`. In addition, if the deletion failed, the error will be
// reported as an event on the given CR and added to the passed `errList`.
func (manager *syncerManager) deleteNegOrReportErr(name, zone string, svcNegCR *negv1beta1.ServiceNetworkEndpointGroup, negType negv1beta1.NetworkEndpointType, errList *[]error) bool {
	standardDesc := utils.StandardNEGDescription{
		ClusterUID:  string(manager.kubeSystemUID),
		Namespace:   svcNegCR.Namespace,
		ServiceName: svcNegCR.GetLabels()[negtypes.NegCRServiceNameKey],
		Port:        svcNegCR.GetLabels()[negtypes.NegCRServicePortKey],
	}
	var expectedDesc utils.NEGDescription = standardDesc
	if manager.isCustomNamedVmIpNEGCR(svcNegCR, negType) {
		// Custom named GCE_VM_IP NEGs could have been created outside of the cluster,
		// they must only be deleted if the description proves the service owns them.
		expectedDesc = utils.CustomL4PassthroughNEGDescription{Desc: standardDesc}
	}
	if err := manager.ensureDeleteNetworkEndpointGroup(name, zone, expectedDesc); err != nil {
		err = fmt.Errorf("failed to delete NEG %s in %s: %s", name, zone, err)
		manager.recorder.Event(svcNegCR, v1.EventTypeWarning, negtypes.NegGCError, err.Error())
		*errList = append(*errList, err)

		return false
	}

	return true
}

// ensureExistingNegRef removes NEG refs in NEG CR for NEGs that have been
// deleted successfully.
func ensureExistingNegRef(neg *negv1beta1.ServiceNetworkEndpointGroup, deletedNegs map[negtypes.NegInfo]struct{}) []error {
	var updatedNegRef []negv1beta1.NegObjectReference
	var errList []error
	for _, negRef := range neg.Status.NetworkEndpointGroups {
		negInfo, err := negtypes.NegInfoFromNegRef(negRef)
		if err != nil {
			errList = append(errList, err)
			continue
		}
		if _, exists := deletedNegs[negInfo]; !exists {
			updatedNegRef = append(updatedNegRef, negRef)
		}
	}
	neg.Status.NetworkEndpointGroups = updatedNegRef
	return errList
}

// negTypeFromCR returns the type of the NEGs tracked by the svcneg CR. The type stored in
// the NEG reference is used if available. Otherwise it is inferred from the service port
// label, since GCE_VM_IP NEGs are the only ones with service port 0.
func negTypeFromCR(svcNegCR *negv1beta1.ServiceNetworkEndpointGroup, refNEGType negv1beta1.NetworkEndpointType) negv1beta1.NetworkEndpointType {
	if refNEGType != "" {
		return refNEGType
	}
	if svcNegCR.GetLabels()[negtypes.NegCRServicePortKey] == negtypes.NegCRServicePortVmIp {
		return negv1beta1.VmIpEndpointType
	}
	return negv1beta1.VmIpPortEndpointType
}

// isCustomNamedVmIpNEGCR returns true if the svcneg CR tracks GCE_VM_IP NEGs which name
// was provided by the user (L4 Standalone NEG services with the custom NEG name annotation).
// The CR is named after the base NEG name, which is the custom name or the generated L4
// backend name. The CR name is used instead of the NEG name, since NEGs in non-default
// subnets have names derived from the base name and the subnet.
func (manager *syncerManager) isCustomNamedVmIpNEGCR(svcNegCR *negv1beta1.ServiceNetworkEndpointGroup, negType negv1beta1.NetworkEndpointType) bool {
	if negType != negv1beta1.VmIpEndpointType {
		return false
	}
	return svcNegCR.Name != manager.l4Namer.L4Backend(svcNegCR.Namespace, svcNegCR.GetLabels()[negtypes.NegCRServiceNameKey])
}

// ensureDeleteNetworkEndpointGroup ensures neg is delete from zone.
// If expectedDesc is set, the NEG is only deleted if its description matches it.
func (manager *syncerManager) ensureDeleteNetworkEndpointGroup(name, zone string, expectedDesc utils.NEGDescription) error {
	neg, err := manager.cloud.GetNetworkEndpointGroup(name, zone, meta.VersionGA, manager.logger)
	if err != nil {
		if utils.IsNotFoundError(err) || utils.IsHTTPErrorCode(err, http.StatusBadRequest) {
			manager.logger.V(2).Info("Ignoring error when querying for neg during GC", "negName", name, "zone", zone, "err", err)
			manager.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
			return nil
		}
		return err
	}

	if expectedDesc != nil {
		// Controller managed custom named negs will always have a populated description, so do not delete custom named
		// negs with empty descriptions.
		isCustomName := !manager.namer.IsNEG(name) && !manager.l4Namer.IsNEG(name)
		if isCustomName && neg.Description == "" {
			manager.logger.V(2).Info("Skipping deletion of Neg because name was not generated and empty description", "negName", name, "zone", zone)
			return nil
		}
		if matches, err := expectedDesc.MatchesString(neg.Description, name, zone); !matches {
			manager.logger.V(2).Info("Skipping deletion of Neg because of conflicting description", "negName", name, "zone", zone, "err", err)
			return nil
		}
	}

	manager.logger.V(2).Info("Deleting NEG", "negName", name, "zone", zone)
	return manager.cloud.DeleteNetworkEndpointGroup(name, zone, meta.VersionGA, manager.logger)
}

// ensureSvcNegCR ensures that if neg crd is enabled, a Neg CR exists for every
// desired Neg if it does not already exist. If an NEG CR already exists, and has the required labels
// its Object Meta will be updated if necessary. If the NEG CR does not have required labels an error is thrown.
func (manager *syncerManager) ensureSvcNegCR(svcKey serviceKey, portInfo negtypes.PortInfo) error {
	obj, exists, err := manager.serviceLister.GetByKey(svcKey.Key())
	if err != nil {
		manager.logger.Error(err, "Failed to retrieve service from store", "service", svcKey.Key())
	}

	if !exists {
		return fmt.Errorf("Service not found")
	}

	service := obj.(*v1.Service)

	gvk := schema.GroupVersionKind{Version: "v1", Kind: "Service"}
	ownerReference := metav1.NewControllerRef(service, gvk)
	ownerReference.BlockOwnerDeletion = ptr.To(false)
	labels := map[string]string{
		negtypes.NegCRManagedByKey:   negtypes.NegCRControllerValue,
		negtypes.NegCRServiceNameKey: svcKey.name,
		negtypes.NegCRServicePortKey: fmt.Sprint(portInfo.PortTuple.Port),
	}

	newCR := negv1beta1.ServiceNetworkEndpointGroup{
		ObjectMeta: metav1.ObjectMeta{
			Name:            portInfo.NegName,
			Namespace:       svcKey.namespace,
			OwnerReferences: []metav1.OwnerReference{*ownerReference},
			Labels:          labels,
			Finalizers:      []string{common.NegFinalizerKey},
		},
	}

	svcnegKey := fmt.Sprintf("%s/%s", svcKey.namespace, portInfo.NegName)
	obj, exists, err = manager.svcNegLister.GetByKey(svcnegKey)
	if err != nil {
		return fmt.Errorf("Error retrieving existing negs: %s", err)
	}
	if !exists {
		// Neg does not exist so create it
		start := time.Now()
		_, err = manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svcKey.namespace).Create(context.Background(), &newCR, metav1.CreateOptions{})
		manager.negMetrics.PublishK8sRequestCountMetrics(start, metrics.CreateRequest, err)
		manager.logger.V(2).Info("Created ServiceNetworkEndpointGroup CR for neg", "svcneg", klog.KRef(svcKey.namespace, portInfo.NegName), "service", svcKey.Key())
		if err != nil {
			return err
		}

		// Try to wait until svneg becomes available in the local svcNegLister
		waitTime := 5 * time.Second
		pollErr := wait.PollUntilContextTimeout(context.Background(), 200*time.Millisecond, waitTime, true, func(ctx context.Context) (bool, error) {
			_, newObjExists, getErr := manager.svcNegLister.GetByKey(svcnegKey)
			if newObjExists {
				return true, nil
			}
			return false, getErr
		})
		if pollErr != nil {
			// not a flow blocking error, still can proceed with the reconciliation loop
			manager.logger.Error(pollErr, fmt.Sprintf("Timed out (%s) waiting for svcneg to be available in the local store", waitTime), "svcneg", klog.KRef(svcKey.namespace, portInfo.NegName), "service", svcKey.Key())
		}
		return nil
	}
	negCR := obj.(*negv1beta1.ServiceNetworkEndpointGroup)

	needUpdate, err := ensureNegCRLabels(negCR, labels, manager.logger)
	if err != nil {
		manager.logger.Error(err, "failed to ensure labels for neg", "svcneg", klog.KRef(negCR.Namespace, negCR.Name), "service", svcKey.Key())
		return err
	}
	needUpdate = ensureNegCROwnerRef(negCR, newCR.OwnerReferences) || needUpdate

	if needUpdate {
		start := time.Now()
		_, err = manager.svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(svcKey.namespace).Update(context.Background(), negCR, metav1.UpdateOptions{})
		manager.negMetrics.PublishK8sRequestCountMetrics(start, metrics.UpdateRequest, err)
		return err
	}
	return nil
}

func ensureNegCRLabels(negCR *negv1beta1.ServiceNetworkEndpointGroup, labels map[string]string, logger klog.Logger) (bool, error) {
	needsUpdate := false
	existingLabels := negCR.GetLabels()
	logger.V(4).Info("Ensuring NEG CR labels", "svcneg", klog.KRef(negCR.Namespace, negCR.Name), "existingLabels", existingLabels)

	//Check that required labels exist and are matching
	for key, value := range labels {
		existingVal, ok := existingLabels[key]
		if !ok {
			negCR.Labels[key] = value
			needsUpdate = true
		} else if existingVal != value {
			svcName := ""
			if len(negCR.OwnerReferences) == 1 {
				svcName = negCR.OwnerReferences[0].Name
			}
			return false, fmt.Errorf("Neg %s/%s has a label mismatch. Expected key %s to have the value %s but found %s. Neg is likely taken by %s service. Please remove previous neg before creating this configuration", negCR.Namespace, negCR.Name, key, value, existingVal, svcName)
		}
	}

	return needsUpdate, nil
}

func ensureNegCROwnerRef(negCR *negv1beta1.ServiceNetworkEndpointGroup, expectedOwnerRef []metav1.OwnerReference) bool {
	if !reflect.DeepEqual(negCR.OwnerReferences, expectedOwnerRef) {
		negCR.OwnerReferences = expectedOwnerRef
		return true
	}
	return false
}

// deleteSvcNegCR will remove finalizers on the given negCR and if deletion timestamp is not set, will delete it as well
func deleteSvcNegCR(svcNegClient svcnegclient.Interface, negCR *negv1beta1.ServiceNetworkEndpointGroup, logger klog.Logger, m *metrics.NegMetrics) error {
	updatedCR := negCR.DeepCopy()
	updatedCR.Finalizers = []string{}
	if _, err := patchNegStatus(svcNegClient, *negCR, *updatedCR, m); err != nil {
		return fmt.Errorf("failed to patch neg status: %w", err)
	}

	logger.Info("Removed finalizer on ServiceNetworkEndpointGroup CR", "svcneg", klog.KRef(negCR.Namespace, negCR.Name))

	// If CR does not have a deletion timestamp, delete
	if negCR.GetDeletionTimestamp().IsZero() {
		logger.Info("Deleting ServiceNetworkEndpointGroup CR", "svcneg", klog.KRef(negCR.Namespace, negCR.Name))
		start := time.Now()
		err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(negCR.Namespace).Delete(context.Background(), negCR.Name, metav1.DeleteOptions{})
		m.PublishK8sRequestCountMetrics(start, metrics.DeleteRequest, err)
		if err != nil {
			logger.Error(err, "Failed to delete ServiceNetworkEndpointGroup CR", "svcneg", klog.KRef(negCR.Namespace, negCR.Name))
			return err
		}
	}
	return nil
}

// patchNegStatus patches the specified NegCR status with the provided new status
func patchNegStatus(svcNegClient svcnegclient.Interface, oldNeg, newNeg negv1beta1.ServiceNetworkEndpointGroup, m *metrics.NegMetrics) (*negv1beta1.ServiceNetworkEndpointGroup, error) {
	patchBytes, err := patch.MergePatchBytes(oldNeg, newNeg)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare patch bytes: %s", err)
	}
	start := time.Now()
	neg, err := svcNegClient.NetworkingV1beta1().ServiceNetworkEndpointGroups(oldNeg.Namespace).Patch(context.Background(), oldNeg.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{})
	m.PublishK8sRequestCountMetrics(start, metrics.PatchRequest, err)
	return neg, err
}

// getSyncerKey encodes a service namespace, name, service port and targetPort into a string key
func (manager *syncerManager) getSyncerKey(namespace, name string, servicePortKey negtypes.PortInfoMapKey, portInfo negtypes.PortInfo) negtypes.NegSyncerKey {
	networkEndpointType := negtypes.VmIpPortEndpointType
	calculatorMode := negtypes.L7Mode
	if manager.enableNonGcpMode {
		networkEndpointType = negtypes.NonGCPPrivateEndpointType
	}
	if portInfo.PortTuple.Empty() {
		networkEndpointType = negtypes.VmIpEndpointType
		calculatorMode = portInfo.EpCalculatorMode
	}

	return negtypes.NegSyncerKey{
		Namespace:                namespace,
		Name:                     name,
		NegName:                  portInfo.NegName,
		PortTuple:                portInfo.PortTuple,
		NegType:                  networkEndpointType,
		EpCalculatorMode:         calculatorMode,
		L4LBType:                 portInfo.L4LBType,
		IncludeDrainNodesL4Local: manager.includeDrainNodesL4Local,
	}
}

func getServiceKey(namespace, name string) serviceKey {
	return serviceKey{
		namespace: namespace,
		name:      name,
	}
}

// removeCommonPorts removes duplicate ports in p1 and p2 if the corresponding port info is converted to the same syncerKey.
// When both ports can be converted to the same syncerKey, that means the underlying NEG syncer and NEG configuration is exactly the same.
// For example, this function effectively removes duplicate port with different readiness gate flag if the rest of the field in port info is the same.
func (manager *syncerManager) removeCommonPorts(p1, p2 negtypes.PortInfoMap) {
	for port, portInfo1 := range p1 {
		portInfo2, ok := p2[port]
		if !ok {
			continue
		}

		syncerKey1 := manager.getSyncerKey("", "", port, portInfo1)
		syncerKey2 := manager.getSyncerKey("", "", port, portInfo2)
		if reflect.DeepEqual(syncerKey1, syncerKey2) {
			delete(p1, port)
			delete(p2, port)
		}
	}
}
