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
	"fmt"
	"slices"
	"strings"
	"time"

	nodetopologyv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/nodetopology/v1"
	apiv1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	v1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	unversionedcore "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/cloud-provider/service/helpers"
	"k8s.io/ingress-gce/pkg/annotations"
	negbindingv1beta1 "k8s.io/ingress-gce/pkg/apis/negbinding/v1beta1"
	svcnegv1beta1 "k8s.io/ingress-gce/pkg/apis/svcneg/v1beta1"
	"k8s.io/ingress-gce/pkg/controller/translator"
	"k8s.io/ingress-gce/pkg/flags"
	l4annotations "k8s.io/ingress-gce/pkg/l4/annotations"
	l4utils "k8s.io/ingress-gce/pkg/l4/utils"
	activecontrollermetrics "k8s.io/ingress-gce/pkg/metrics/activecontroller"
	metrics "k8s.io/ingress-gce/pkg/neg/metrics"
	"k8s.io/ingress-gce/pkg/neg/metrics/metricscollector"
	syncMetrics "k8s.io/ingress-gce/pkg/neg/metrics/metricscollector"
	"k8s.io/ingress-gce/pkg/neg/readiness"
	"k8s.io/ingress-gce/pkg/neg/syncers/labels"
	negtypes "k8s.io/ingress-gce/pkg/neg/types"
	"k8s.io/ingress-gce/pkg/negannotation"
	negbindingclient "k8s.io/ingress-gce/pkg/negbinding/client/clientset/versioned"
	"k8s.io/ingress-gce/pkg/network"
	svcnegclient "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/ingress-gce/pkg/utils/common"
	"k8s.io/ingress-gce/pkg/utils/consistency"
	"k8s.io/ingress-gce/pkg/utils/endpointslices"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/ingress-gce/pkg/utils/patch"
	"k8s.io/ingress-gce/pkg/utils/zonegetter"
	"k8s.io/klog/v2"
)

// Controller is network endpoint group controller.
// It determines whether NEG for a service port is needed, then signals NegSyncerManager to sync it.
type Controller struct {
	manager           negtypes.NegSyncerManager
	negBindingManager *negBindingManager
	gcPeriod          time.Duration
	recorder          record.EventRecorder
	namer             negtypes.NetworkEndpointGroupNamer
	l4Namer           namer.L4ResourcesNamer
	zoneGetter        *zonegetter.ZoneGetter
	networkResolver   network.Resolver
	cloud             negtypes.NetworkEndpointGroupCloud

	hasSynced             func() bool
	ingressLister         cache.Indexer
	serviceLister         cache.Indexer
	client                kubernetes.Interface
	defaultBackendService utils.ServicePort

	// serviceQueue takes service key as work item. Service key with format "namespace/name".
	serviceQueue workqueue.RateLimitingInterface
	// endpointQueue takes endpoint key as work item. Endpoint key with format "namespace/name".
	endpointQueue workqueue.RateLimitingInterface
	// nodeQueue takes node name as work item.
	nodeQueue workqueue.RateLimitingInterface
	// nodeTopologyQueue acts as an intermeidate queue to trigger sync on all
	// syncers on Node Topology resource updates.
	nodeTopologyQueue workqueue.RateLimitingInterface
	negBindingQueue   workqueue.RateLimitingInterface

	// syncTracker tracks the latest time that service and endpoint changes are processed
	syncTracker utils.TimeTracker
	// nodeSyncTracker tracks the latest time that node changes are processed
	nodeSyncTracker utils.TimeTracker

	// reflector handles NEG readiness gate and conditions for pods in NEG.
	reflector readiness.Reflector

	// syncerMetrics collects NEG controller metrics
	syncerMetrics *syncMetrics.SyncerMetrics

	// runL4ForILB indicates whether to run NEG controller that processes L4 ILB services
	runL4ForILB bool

	// enableIngressRegionalExternal indicates where NEG controller should process
	// gce-regional-external ingresses
	enableIngressRegionalExternal bool

	// enableMultiSubnetClusterPhase1 indicates whether NEG controller should create
	// additional NEGs in the non-default subnets.
	enableMultiSubnetClusterPhase1 bool

	// runL4ForNetLB indicates if the controller can create NEGs for L4 NetLB services.
	runL4ForNetLB bool

	// readOnlyMode indicates whether or not the controller will run in read only mode
	readOnlyMode bool

	// enableNEGsForIngress indicates whether the NEG controller will create NEGs for Ingress services
	enableNEGsForIngress bool

	// enableNEGBinding indicates whether the controller should process NEGBinding CRs
	enableNEGBinding bool

	// includeDrainNodesL4Local indicates whether to include draining nodes for NEGs with L4Local mode
	includeDrainNodesL4Local bool

	// nodeMembershipFilters is the deduplicated set of zone filters that decide
	// whether a node belongs in a NEG. The node update handler treats a node
	// change as relevant when the node's inclusion under any of these filters
	// flips. Precomputed at controller initialization so the handler has a single
	// source of truth and does not rebuild the set on every event.
	nodeMembershipFilters []zonegetter.Filter

	stopCh <-chan struct{}
	logger klog.Logger

	// negMetrics is used to collect metrics for NEG
	negMetrics *metrics.NegMetrics
}

// buildNodeMembershipFilters returns the deduplicated set of node filters that
// the NEG syncers use to decide whether a node belongs in a NEG. A node update
// is only worth a resync if it changes the node's inclusion under one of these.
// Dedup matters because several modes resolve to the same filter (L4 Cluster
// and VM_IP_PORT both use CandidateNodesFilter; with includeDrainNodesL4Local
// the L4 Local filter may coincide too), so we never evaluate a filter twice.
func buildNodeMembershipFilters(includeDrainNodesL4Local bool) []zonegetter.Filter {
	set := map[zonegetter.Filter]struct{}{
		negtypes.NodeFilterForEndpointCalculatorMode(negtypes.L4LocalMode, includeDrainNodesL4Local): {},
		negtypes.NodeFilterForEndpointCalculatorMode(negtypes.L4ClusterMode, false):                  {},
		zonegetter.CandidateNodesFilter: {},
	}
	filters := make([]zonegetter.Filter, 0, len(set))
	for f := range set {
		filters = append(filters, f)
	}
	return filters
}

// nodeUpdateRequiresResync reports whether the change from oldNode to
// currentNode could alter NEG membership and therefore needs a resync. The
// change is relevant when the node's inclusion under any membership filter
// flips.
func (c *Controller) nodeUpdateRequiresResync(oldNode, currentNode *apiv1.Node) bool {
	for _, filter := range c.nodeMembershipFilters {
		if c.zoneGetter.IsNodeSelectedByFilter(oldNode, filter, c.logger) !=
			c.zoneGetter.IsNodeSelectedByFilter(currentNode, filter, c.logger) {
			return true
		}
	}
	return false
}

// negBindingUpdateRequiresSync reports whether the change from old to cur
// requires enqueuing the NEGBinding for processing. Every syncer execution
// patches Status (e.g. LastSyncTime and Conditions), which triggers an
// informer Update event. Avoid enqueuing on status-only updates that do not
// change Status.NetworkEndpointGroups so we do not trigger
// EnsureSyncerForNEGBinding -> syncer.Sync() in a self-reinforcing loop that
// bypasses syncer exponential backoff and retries indefinitely after maxRetries.
func negBindingUpdateRequiresSync(old, cur *negbindingv1beta1.NetworkEndpointGroupBinding) bool {
	// CR was recreated with the same name (e.g. Delete+Add coalesced on relist);
	// enqueue to reconcile finalizer, NEG ownership, and syncer for the new object.
	if old.UID != cur.UID {
		return true
	}
	// Spec changed (CRD /status subresource bumps Generation only on Spec edits);
	// enqueue to update syncer config and NEG ownership.
	if old.Generation != cur.Generation {
		return true
	}

	// Deletion started (DeletionTimestamp transitioned from nil to non-nil);
	// enqueue so ReconcileDeletion can drain NEGs and remove the finalizer.
	if (old.DeletionTimestamp == nil) != (cur.DeletionTimestamp == nil) {
		return true
	}
	// NEGBindingFinalizer was removed from an active CR; enqueue to re-attach it
	// so future deletion cannot bypass NEG draining.
	if cur.DeletionTimestamp == nil &&
		slices.Contains(old.Finalizers, NEGBindingFinalizer) &&
		!slices.Contains(cur.Finalizers, NEGBindingFinalizer) {
		return true
	}

	// Status NEG count changed (e.g. active NEG rename/drain progress, deletion
	// drain completion, or external edits); enqueue to update ownership, syncer, or finalizer.
	if len(old.Status.NetworkEndpointGroups) != len(cur.Status.NetworkEndpointGroups) {
		return true
	}
	// Both old and cur have no status NEGs (lengths matched above); no status NEG
	// changed, so no sync is needed and set allocation is skipped.
	if len(old.Status.NetworkEndpointGroups) == 0 {
		return false
	}
	// Equal non-empty lengths: enqueue if any status NEG entry changed (e.g. same-count
	// replacement or zone/subnet edit, order-independent) to reconcile ownership and syncer.
	return !sets.New(old.Status.NetworkEndpointGroups...).Equal(sets.New(cur.Status.NetworkEndpointGroups...))
}

func buildClusterURL(cloud negtypes.NetworkEndpointGroupCloud) (string, error) {
	if cloud == nil {
		return "", fmt.Errorf("cloud provider is nil")
	}
	basePath := strings.TrimSuffix(cloud.ContainerAPIEndpoint(), "/")
	projectID := cloud.ProjectID()
	var location string
	if flags.F.GKEClusterType == "REGIONAL" {
		location = cloud.Region()
	} else {
		location = cloud.LocalZone()
	}
	clusterName := flags.F.GKEClusterName

	if basePath == "" || projectID == "" || location == "" || clusterName == "" {
		return "", fmt.Errorf("failed to build cluster URL: empty segment(s) (basePath=%q, projectID=%q, location=%q, clusterName=%q)", basePath, projectID, location, clusterName)
	}
	return fmt.Sprintf("%s/v1/projects/%s/locations/%s/clusters/%s", basePath, projectID, location, clusterName), nil
}

// NewController returns a network endpoint group controller.
func NewController(
	kubeClient kubernetes.Interface,
	svcNegClient svcnegclient.Interface,
	negBindingClient negbindingclient.Interface,
	eventRecorderClient kubernetes.Interface,
	kubeSystemUID types.UID,
	ingressInformer cache.SharedIndexInformer,
	serviceInformer cache.SharedIndexInformer,
	podInformer cache.SharedIndexInformer,
	nodeInformer cache.SharedIndexInformer,
	endpointSliceInformer cache.SharedIndexInformer,
	svcNegInformer cache.SharedIndexInformer,
	negBindingInformer cache.SharedIndexInformer,
	networkInformer cache.SharedIndexInformer,
	gkeNetworkParamSetInformer cache.SharedIndexInformer,
	nodeTopologyInformer cache.SharedIndexInformer,
	hasSynced func() bool,
	l4Namer namer.L4ResourcesNamer,
	defaultBackendService utils.ServicePort,
	cloud negtypes.NetworkEndpointGroupCloud,
	zoneGetter *zonegetter.ZoneGetter,
	namer negtypes.NetworkEndpointGroupNamer,
	resyncPeriod time.Duration,
	gcPeriod time.Duration,
	numGCWorkers int,
	enableReadinessReflector bool,
	runL4Controller bool,
	enableNonGcpMode bool,
	enableDualStackNEG bool,
	enableIPv6NodeNEGEndpoints bool,
	lpConfig labels.PodLabelPropagationConfig,
	enableMultiNetworking bool,
	enableIngressRegionalExternal bool,
	runL4ForNetLB bool,
	readOnlyMode bool,
	enableNEGsForIngress bool,
	enableNEGBinding bool,
	includeDrainNodesL4Local bool,
	stopCh <-chan struct{},
	logger klog.Logger,
	negMetrics *metrics.NegMetrics,
	syncerMetrics *syncMetrics.SyncerMetrics,
	svcNegConsistencyStore consistency.ConsistencyStore,
) (*Controller, error) {
	if svcNegClient == nil {
		return nil, fmt.Errorf("svcNegClient is nil")
	}
	// Every SvcNeg CR write made through this client is recorded in the
	// consistency store, so no write path has to remember to record.
	svcNegClient = negtypes.NewRecordingSvcNegClient(svcNegClient, svcNegConsistencyStore)
	// init event recorder
	// TODO: move event recorder initializer to main. Reuse it among controllers.
	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartStructuredLogging(0)
	eventBroadcaster.StartRecordingToSink(&unversionedcore.EventSinkImpl{
		Interface: eventRecorderClient.CoreV1().Events(""),
	})
	negScheme := runtime.NewScheme()
	err := scheme.AddToScheme(negScheme)
	if err != nil {
		logger.Error(err, "Errored adding default scheme to event recorder")
		negMetrics.PublishNegControllerErrorCountMetrics(err, true)
	}
	err = svcnegv1beta1.AddToScheme(negScheme)
	if err != nil {
		logger.Error(err, "Errored adding NEG CRD scheme to event recorder")
		negMetrics.PublishNegControllerErrorCountMetrics(err, true)
	}
	if enableNEGBinding {
		err = negbindingv1beta1.AddToScheme(negScheme)
		if err != nil {
			logger.Error(err, "Errored adding NEGBinding CRD scheme to event recorder")
			negMetrics.PublishNegControllerErrorCountMetrics(err, true)
		}
	}
	recorder := eventBroadcaster.NewRecorder(negScheme,
		apiv1.EventSource{Component: "neg-controller"})

	clusterURL := ""
	if enableNEGBinding {
		var err error
		clusterURL, err = buildClusterURL(cloud)
		if err != nil {
			return nil, err
		}
	}

	manager := newSyncerManager(
		namer,
		l4Namer,
		recorder,
		cloud,
		zoneGetter,
		svcNegClient,
		kubeSystemUID,
		clusterURL,
		podInformer.GetIndexer(),
		serviceInformer.GetIndexer(),
		endpointSliceInformer.GetIndexer(),
		nodeInformer.GetIndexer(),
		svcNegInformer.GetIndexer(),
		syncerMetrics,
		enableNonGcpMode,
		enableDualStackNEG,
		enableIPv6NodeNEGEndpoints,
		numGCWorkers,
		lpConfig,
		logger,
		negMetrics,
		includeDrainNodesL4Local,
		svcNegConsistencyStore,
	)

	negLookup := readiness.NewCompositeNegLookup(manager)
	var reflector readiness.Reflector
	if enableReadinessReflector {
		reflector = readiness.NewReadinessReflector(
			kubeClient,
			eventRecorderClient,
			podInformer.GetIndexer(),
			cloud,
			negLookup,
			zoneGetter,
			enableDualStackNEG,
			flags.F.EnableMultiSubnetCluster && !flags.F.EnableMultiSubnetClusterPhase1,
			logger,
			negMetrics,
		)
	} else {
		reflector = &readiness.NoopReflector{}
	}
	manager.reflector = reflector

	var networkIndexer cache.Indexer
	if networkInformer != nil {
		networkIndexer = networkInformer.GetIndexer()
	}
	var gkeNetworkParamSetIndexer cache.Indexer
	if gkeNetworkParamSetInformer != nil {
		gkeNetworkParamSetIndexer = gkeNetworkParamSetInformer.GetIndexer()
	}
	enableMultiSubnetClusterPhase1 := flags.F.EnableMultiSubnetClusterPhase1
	netResolver := network.NewNetworksResolver(networkIndexer, gkeNetworkParamSetIndexer, cloud, enableMultiNetworking, logger)

	var negBindingMgr *negBindingManager
	if enableNEGBinding {
		negBindingMgr = newNEGBindingManager(
			negBindingClient,
			negBindingInformer.GetIndexer(),
			podInformer.GetIndexer(),
			serviceInformer.GetIndexer(),
			endpointSliceInformer.GetIndexer(),
			nodeInformer.GetIndexer(),
			zoneGetter,
			netResolver,
			cloud,
			recorder,
			namer,
			negMetrics,
			syncerMetrics,
			reflector,
			kubeSystemUID,
			clusterURL,
			logger,
		)
		negLookup.AddLookup(negBindingMgr)
	}

	negController := &Controller{
		client:                         kubeClient,
		manager:                        manager,
		negBindingManager:              negBindingMgr,
		cloud:                          cloud,
		gcPeriod:                       gcPeriod,
		recorder:                       recorder,
		zoneGetter:                     zoneGetter,
		namer:                          namer,
		l4Namer:                        l4Namer,
		defaultBackendService:          defaultBackendService,
		hasSynced:                      hasSynced,
		ingressLister:                  ingressInformer.GetIndexer(),
		serviceLister:                  serviceInformer.GetIndexer(),
		networkResolver:                netResolver,
		serviceQueue:                   workqueue.NewNamedRateLimitingQueue(workqueue.DefaultControllerRateLimiter(), "neg_service_queue"),
		endpointQueue:                  workqueue.NewNamedRateLimitingQueue(workqueue.DefaultControllerRateLimiter(), "neg_endpoint_queue"),
		nodeQueue:                      workqueue.NewNamedRateLimitingQueue(workqueue.DefaultControllerRateLimiter(), "neg_node_queue"),
		syncTracker:                    utils.NewTimeTracker(),
		reflector:                      reflector,
		syncerMetrics:                  syncerMetrics,
		runL4ForILB:                    runL4Controller,
		enableIngressRegionalExternal:  enableIngressRegionalExternal,
		enableMultiSubnetClusterPhase1: enableMultiSubnetClusterPhase1,
		runL4ForNetLB:                  runL4ForNetLB,
		readOnlyMode:                   readOnlyMode,
		enableNEGsForIngress:           enableNEGsForIngress,
		enableNEGBinding:               enableNEGBinding,
		includeDrainNodesL4Local:       includeDrainNodesL4Local,
		nodeMembershipFilters:          buildNodeMembershipFilters(includeDrainNodesL4Local),
		stopCh:                         stopCh,
		logger:                         logger,
		negMetrics:                     negMetrics,
	}
	if enableNEGBinding {
		negController.negBindingQueue = workqueue.NewNamedRateLimitingQueue(workqueue.DefaultControllerRateLimiter(), "neg_binding_queue")
	}
	if enableMultiSubnetClusterPhase1 {
		negController.nodeTopologyQueue = workqueue.NewNamedRateLimitingQueue(workqueue.DefaultControllerRateLimiter(), "neg_node_topology_queue")
	}

	if enableNEGsForIngress {
		ingressInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj interface{}) {
				addIng := obj.(*v1.Ingress)
				if !utils.IsGLBCIngress(addIng) {
					logger.V(4).Info("Ignoring add for ingress based on annotation", "ingress", klog.KObj(addIng), "annotation", annotations.IngressClassKey)
					return
				}
				negController.enqueueIngressServices(addIng)
			},
			DeleteFunc: func(obj interface{}) {
				delIng := obj.(*v1.Ingress)
				if !utils.IsGLBCIngress(delIng) {
					logger.V(4).Info("Ignoring delete for ingress based on annotation", "ingress", klog.KObj(delIng), "annotation", annotations.IngressClassKey)
					return
				}
				negController.enqueueIngressServices(delIng)
			},
			UpdateFunc: func(old, cur interface{}) {
				oldIng := old.(*v1.Ingress)
				curIng := cur.(*v1.Ingress)
				// Check if ingress class changed and previous class was a GCE ingress
				// Ingress class change may require cleanup so enqueue related services
				if !utils.IsGLBCIngress(curIng) && !utils.IsGLBCIngress(oldIng) {
					logger.V(4).Info("Ignoring update for ingress based on annotation", "ingress", klog.KObj(curIng), "annotation", annotations.IngressClassKey)
					return
				}
				keys := gatherIngressServiceKeys(oldIng)
				keys = keys.Union(gatherIngressServiceKeys(curIng))
				for _, key := range keys.List() {
					negController.enqueueService(cache.ExplicitKey(key))
				}
			},
		})
	}
	podInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			pod := obj.(*apiv1.Pod)
			negController.reflector.SyncPod(pod)
		},
		UpdateFunc: func(old, cur interface{}) {
			pod := cur.(*apiv1.Pod)
			negController.reflector.SyncPod(pod)
		},
	})
	serviceInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    negController.enqueueService,
		DeleteFunc: negController.enqueueService,
		UpdateFunc: func(old, cur interface{}) {
			negController.enqueueService(cur)
		},
	})
	svcNegInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		// The informer observing that a CR is gone is the moment its record
		// stops mattering, and the only signal that covers deletions this
		// controller did not perform (kubectl, garbage collection), so the
		// record is cleared here rather than at the delete call sites.
		UpdateFunc: func(oldObj, newObj interface{}) {
			clearReplacedSvcNegConsistencyRecord(svcNegConsistencyStore, oldObj, newObj)
		},
		DeleteFunc: func(obj interface{}) {
			clearSvcNegConsistencyRecord(svcNegConsistencyStore, obj)
		},
	})
	endpointSliceInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    negController.enqueueEndpointSlice,
		DeleteFunc: negController.enqueueEndpointSlice,
		UpdateFunc: func(old, cur interface{}) {
			negController.enqueueEndpointSlice(cur)
		},
	})
	nodeInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			node := obj.(*apiv1.Node)
			negController.enqueueNode(node)
		},
		DeleteFunc: func(obj interface{}) {
			node := obj.(*apiv1.Node)
			negController.enqueueNode(node)
		},
		UpdateFunc: func(old, cur interface{}) {
			oldNode := old.(*apiv1.Node)
			currentNode := cur.(*apiv1.Node)

			if negController.nodeUpdateRequiresResync(oldNode, currentNode) {
				logger.Info("Node membership-relevant change, enqueueing", "node", currentNode.Name)
				negController.enqueueNode(currentNode)
			}
			// Trigger a sync when node provider ID changed.
			if oldNode.Spec.ProviderID != currentNode.Spec.ProviderID {
				logger.Info("Node provider ID changed, enqueueing", "node", currentNode.Name, "old providerID", oldNode.Spec.ProviderID, "new providerID", currentNode.Spec.ProviderID)
				negController.enqueueNode(currentNode)
			}
		},
	})
	if enableMultiSubnetClusterPhase1 {
		nodeTopologyInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc: func(obj interface{}) {
				crd := obj.(*nodetopologyv1.NodeTopology)
				negController.enqueueNodeTopology(crd)
			},
			UpdateFunc: func(old, cur interface{}) {
				oldCrd := old.(*nodetopologyv1.NodeTopology)
				currentCrd := cur.(*nodetopologyv1.NodeTopology)

				var zoneChanged, subnetChanged bool
				if isZoneChanged(oldCrd.Status.Zones, currentCrd.Status.Zones) {
					logger.Info("Zones in Node Topology CR have changed", "oldZones", oldCrd.Status.Zones, "currentZones", currentCrd.Status.Zones)
					zoneChanged = true
				}
				if isSubnetChanged(oldCrd.Status.Subnets, currentCrd.Status.Subnets) {
					logger.Info("Subnets in Node Topology CR have changed", "oldSubnets", oldCrd.Status.Subnets, "currentSubnets", currentCrd.Status.Subnets)
					subnetChanged = true
				}
				if zoneChanged || subnetChanged {
					negController.enqueueNodeTopology(currentCrd)
				}
			},
		})
	}
	if enableNEGBinding {
		negBindingInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    negController.enqueueNEGBinding,
			DeleteFunc: negController.enqueueNEGBinding,
			UpdateFunc: func(old, cur interface{}) {
				oldBinding, ok1 := old.(*negbindingv1beta1.NetworkEndpointGroupBinding)
				if !ok1 {
					logger.Error(nil, "Unexpected object type in NEGBinding update", "old", fmt.Sprintf("%T", old))
					return
				}
				curBinding, ok2 := cur.(*negbindingv1beta1.NetworkEndpointGroupBinding)
				if !ok2 {
					logger.Error(nil, "Unexpected object type in NEGBinding update", "cur", fmt.Sprintf("%T", cur))
					return
				}
				if negBindingUpdateRequiresSync(oldBinding, curBinding) {
					negController.enqueueNEGBinding(cur)
				}
			},
		})
	}
	return negController, nil
}

func (c *Controller) Run() {
	// An error means stopCh was closed while waiting; proceed anyway since the
	// workers below exit immediately and the deferred cleanup still runs.
	if err := wait.PollUntilContextCancel(wait.ContextForChannel(c.stopCh), 5*time.Second, false, func(context.Context) (bool, error) {
		c.logger.V(2).Info("Waiting for initial sync")
		return c.hasSynced(), nil
	}); err != nil {
		c.logger.Error(err, "Stopped waiting for initial sync")
	}

	if c.enableNEGBinding {
		if err := c.negBindingManager.InitializeOwnershipRegistry(); err != nil {
			c.logger.Error(err, "Failed to initialize NEG ownership registry")
		}
	}

	c.logger.V(2).Info("Starting network endpoint group controller")
	activecontrollermetrics.RecordRunningController(activecontrollermetrics.NEGControllerLabel)
	defer func() {
		c.logger.V(2).Info("Shutting down network endpoint group controller")
		c.stop()
		activecontrollermetrics.RecordStoppedController(activecontrollermetrics.NEGControllerLabel)
		c.logger.Info("Network Endpoint Group Controller Shutdown")
	}()

	go wait.Until(c.serviceWorker, time.Second, c.stopCh)
	go wait.Until(c.endpointWorker, time.Second, c.stopCh)
	go wait.Until(c.nodeWorker, time.Second, c.stopCh)
	if c.enableNEGBinding {
		go wait.Until(c.negBindingWorker, time.Second, c.stopCh)
	}
	if c.enableMultiSubnetClusterPhase1 {
		go wait.Until(c.nodeTopologyWorker, time.Second, c.stopCh)
	}
	go func() {
		// Wait for gcPeriod to run the first GC
		// This is to make sure that all services are fully processed before running GC.
		time.Sleep(c.gcPeriod)
		wait.Until(c.gc, c.gcPeriod, c.stopCh)
	}()
	go c.reflector.Run(c.stopCh)
	<-c.stopCh
}

func (c *Controller) IsHealthy() error {
	// log the last node sync
	c.logger.V(5).Info("Last node sync time", "time", c.nodeSyncTracker.Get())
	// check if last seen service and endpoint processing is more than an hour ago
	if c.syncTracker.Get().Before(time.Now().Add(-time.Hour)) {
		msg := fmt.Sprintf("NEG controller has not processed any service "+
			"and endpoint updates for more than an hour. Something went wrong. "+
			"Last sync was on %v", c.syncTracker.Get())
		c.logger.Error(nil, msg)
		return fmt.Errorf("%s", msg)
	}
	return nil
}

func (c *Controller) stop() {
	c.serviceQueue.ShutDown()
	c.endpointQueue.ShutDown()
	c.nodeQueue.ShutDown()
	if c.enableNEGBinding {
		c.negBindingQueue.ShutDown()
	}
	if c.enableMultiSubnetClusterPhase1 {
		c.nodeTopologyQueue.ShutDown()
	}
	c.manager.ShutDown()
	if c.enableNEGBinding {
		c.negBindingManager.ShutDown()
	}
}

func (c *Controller) endpointWorker() {
	for c.processNextEndpointWorkItem() {
	}
}

func (c *Controller) processNextEndpointWorkItem() bool {
	key, quit := c.endpointQueue.Get()
	if quit {
		return false
	}
	defer c.endpointQueue.Done(key)
	c.processEndpoint(key.(string))
	return true
}

func (c *Controller) nodeWorker() {
	for c.processNextNodeWorkItem() {
	}
}

func (c *Controller) processNextNodeWorkItem() bool {
	key, quit := c.nodeQueue.Get()
	if quit {
		return false
	}
	defer c.nodeQueue.Done(key)
	c.processNode()
	return true
}

// processNode finds the related syncers and signal it to sync
// use a semaphore approach where all vm_ip syncers can wake up.
func (c *Controller) processNode() {
	defer func() {
		now := c.nodeSyncTracker.Track()
		c.negMetrics.PublishLastSyncTimestamp(now)
	}()

	if c.readOnlyMode {
		c.logger.V(3).Info("Skipping syncing nodes since NEG controller is in read-only mode")
		return
	}

	c.manager.SyncNodes()
}

// processEndpoint finds the related syncers and signal it to sync
func (c *Controller) processEndpoint(key string) {
	defer func() {
		now := c.syncTracker.Track()
		c.negMetrics.PublishLastSyncTimestamp(now)
	}()

	if c.readOnlyMode {
		c.logger.V(3).Info("Skipping syncing endpoint since NEG controller is in read-only mode", "key", key)
		return
	}

	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		c.logger.Error(err, "Failed to split endpoint namespaced key", "key", key)
		c.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
		return
	}
	c.manager.Sync(namespace, name)
	if c.enableNEGBinding {
		_ = c.negBindingManager.EnsureSyncersForService(namespace, name)
	}
}

func (c *Controller) serviceWorker() {
	for c.processNextServiceWorkItem() {
	}
}

func (c *Controller) processNextServiceWorkItem() bool {
	key, quit := c.serviceQueue.Get()
	if quit {
		return false
	}
	defer c.serviceQueue.Done(key)
	err := c.processService(key.(string))
	c.handleErr(err, key)
	// A consistency stall is a requeue signal, not a controller error.
	if !consistency.IsStall(err) {
		c.negMetrics.PublishNegControllerErrorCountMetrics(err, false)
	}
	return true
}

// processService takes a service and determines whether it needs NEGs or not.
func (c *Controller) processService(key string) error {
	c.logger.V(3).Info("Processing service", "service", key)
	defer func() {
		now := c.syncTracker.Track()
		c.negMetrics.PublishLastSyncTimestamp(now)
		c.logger.V(3).Info("Finished processing service", "service", key)
	}()

	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return err
	}

	if c.readOnlyMode {
		c.manager.StopSyncer(namespace, name)
		c.logger.V(3).Info("Skipping syncing service since NEG controller is in read-only mode", "service", key)
		return nil
	}

	obj, exists, err := c.serviceLister.GetByKey(key)
	if err != nil {
		return err
	}

	if !exists {
		c.syncerMetrics.DeleteNegService(key)
		c.manager.StopSyncer(namespace, name)
		if c.enableNEGBinding {
			c.negBindingManager.ProcessServiceDeletion(namespace, name)
		}
		return nil
	}
	service := obj.(*apiv1.Service)
	if service == nil {
		return fmt.Errorf("cannot convert to Service (%T)", obj)
	}

	var bindingErr error
	if c.enableNEGBinding {
		bindingErr = c.negBindingManager.EnsureSyncersForService(namespace, name)
	}

	negUsage := metricscollector.NegServiceState{}
	svcPortInfoMap := make(negtypes.PortInfoMap)
	networkInfo, err := c.networkResolver.ServiceNetwork(service)
	if err != nil {
		return utilerrors.NewAggregate([]error{err, bindingErr})
	}
	if err := c.mergeDefaultBackendServicePortInfoMap(key, service, svcPortInfoMap, networkInfo); err != nil {
		return utilerrors.NewAggregate([]error{err, bindingErr})
	}
	negUsage.IngressNeg = len(svcPortInfoMap)
	if err := c.mergeIngressPortInfo(service, types.NamespacedName{Namespace: namespace, Name: name}, svcPortInfoMap, networkInfo); err != nil {
		return utilerrors.NewAggregate([]error{err, bindingErr})
	}
	negUsage.IngressNeg = len(svcPortInfoMap)
	if err := c.mergeStandaloneNEGsPortInfo(service, types.NamespacedName{Namespace: namespace, Name: name}, svcPortInfoMap, &negUsage, networkInfo); err != nil {
		return utilerrors.NewAggregate([]error{err, bindingErr})
	}
	negUsage.StandaloneNeg = len(svcPortInfoMap) - negUsage.IngressNeg

	// Create L4 PortInfo if ILB subsetting is enabled or a NetLB service needs NEG backends.
	if err := c.mergeVmIpNEGsPortInfo(service, types.NamespacedName{Namespace: namespace, Name: name}, svcPortInfoMap, &negUsage, networkInfo); err != nil {
		return utilerrors.NewAggregate([]error{err, bindingErr})
	}
	if len(svcPortInfoMap) != 0 {
		c.logger.V(2).Info("Syncing service", "service", key)
		if !flags.F.EnableIPV6OnlyNEG {
			if service.Spec.Type != apiv1.ServiceTypeLoadBalancer && isSingleStackIPv6Service(service) {
				return utilerrors.NewAggregate([]error{fmt.Errorf("NEG is not supported for ipv6 only service (%T)", service), bindingErr})
			}
		}

		if err = c.syncNegStatusAnnotation(namespace, name, svcPortInfoMap); err != nil {
			return utilerrors.NewAggregate([]error{err, bindingErr})
		}
		negUsage.SuccessfulNeg, negUsage.ErrorNeg, err = c.manager.EnsureSyncers(namespace, name, svcPortInfoMap)
		if !consistency.IsStall(err) {
			c.syncerMetrics.SetNegService(key, negUsage)
		}
		return utilerrors.NewAggregate([]error{err, bindingErr})
	}
	// do not need Neg
	c.logger.V(3).Info("Service does not need any NEG. Skipping", "service", key)
	c.syncerMetrics.DeleteNegService(key)
	// neg annotation is not found or NEG is not enabled
	c.manager.StopSyncer(namespace, name)

	// delete the annotation
	if err := c.syncNegStatusAnnotation(namespace, name, make(negtypes.PortInfoMap)); err != nil {
		return utilerrors.NewAggregate([]error{err, bindingErr})
	}
	return bindingErr
}

func (c *Controller) nodeTopologyWorker() {
	for c.processNextNodeTopologyWorkItem() {
	}
}

func (c *Controller) processNextNodeTopologyWorkItem() bool {
	key, quit := c.nodeTopologyQueue.Get()
	if quit {
		return false
	}
	// Node Topology CR is a cluster-wide resource, so the key will
	// always be the same.
	// Done() ensures that if the item is updated while it is being
	// process, it will be re-added to the queue for re-processing,
	// so we won't miss any updates.
	defer c.nodeTopologyQueue.Done(key)
	c.processNodeTopology()
	return true
}

// processNodeTopology signals all syncers to sync
func (c *Controller) processNodeTopology() {
	defer func() {
		now := c.syncTracker.Track()
		c.negMetrics.PublishLastSyncTimestamp(now)
	}()
	if c.readOnlyMode {
		c.logger.V(3).Info("Skipping syncing node topology since NEG controller is in read-only mode")
		return
	}
	c.manager.SyncAllSyncers()
	if c.enableNEGBinding {
		c.negBindingManager.SyncAllSyncers()
	}
}

// mergeIngressPortInfo merges Ingress PortInfo into portInfoMap if the service has Enable Ingress annotation.
func (c *Controller) mergeIngressPortInfo(service *apiv1.Service, name types.NamespacedName, portInfoMap negtypes.PortInfoMap, networkInfo *network.NetworkInfo) error {
	if !c.enableNEGsForIngress {
		return nil
	}

	negAnnotation, foundNEGAnnotation, err := negannotation.FromService(service).NEGAnnotation()
	if err != nil {
		return err
	}
	if !foundNEGAnnotation {
		return nil
	}

	// handle NEGs used by ingress
	if negAnnotation != nil && negAnnotation.NEGEnabledForIngress() {
		// Only service ports referenced by ingress are synced for NEG
		ings := getIngressServicesFromStore(c.ingressLister, service)
		ingressSvcPortTuples := gatherPortMappingUsedByIngress(ings, service, c.logger)
		ingressPortInfoMap := negtypes.NewPortInfoMap(name.Namespace, name.Name, ingressSvcPortTuples, c.namer, true, nil, networkInfo)
		if err := portInfoMap.Merge(ingressPortInfoMap); err != nil {
			return fmt.Errorf("failed to merge service ports referenced by ingress (%v): %w", ingressPortInfoMap, err)
		}
	}
	return nil
}

// mergeStandaloneNEGsPortInfo merge Standalone NEG PortInfo into portInfoMap
func (c *Controller) mergeStandaloneNEGsPortInfo(service *apiv1.Service, name types.NamespacedName, portInfoMap negtypes.PortInfoMap, negUsage *metricscollector.NegServiceState, networkInfo *network.NetworkInfo) error {
	negAnnotation, foundNEGAnnotation, err := negannotation.FromService(service).NEGAnnotation()
	if err != nil {
		return err
	}
	if !foundNEGAnnotation {
		return nil
	}
	// handle Exposed Standalone NEGs
	if negAnnotation != nil && negAnnotation.NEGExposed() {
		knowSvcPortSet := make(negtypes.SvcPortTupleSet)
		for _, sp := range service.Spec.Ports {
			knowSvcPortSet.Insert(
				negtypes.SvcPortTuple{
					Port:       sp.Port,
					Name:       sp.Name,
					TargetPort: sp.TargetPort.String(),
				},
			)
		}

		exposedNegSvcPort, customNames, err := negServicePorts(negAnnotation, knowSvcPortSet)
		if err != nil {
			return err
		}

		if negAnnotation.NEGEnabledForIngress() && len(customNames) != 0 {
			return fmt.Errorf("configuration for negs in service (%s) is invalid, custom neg name cannot be used with ingress enabled", name.String())
		}
		negUsage.CustomNamedNeg = len(customNames)
		if flags.F.EnableNEGPreprovisioning && len(negAnnotation.Zones) > 0 {
			negUsage.PreprovisionedNeg = len(exposedNegSvcPort)
		}

		if err := portInfoMap.Merge(negtypes.NewPortInfoMap(name.Namespace, name.Name, exposedNegSvcPort, c.namer, true, customNames, networkInfo)); err != nil {
			return fmt.Errorf("failed to merge service ports exposed as standalone NEGs (%v) into ingress referenced service ports (%v): %w", exposedNegSvcPort, portInfoMap, err)
		}
	}

	return nil
}

// mergeVmIpNEGsPortInfo merges the PortInfo for ILB, multinet NetLB and NetLB V3 (variant with NEG default) services using GCE_VM_IP NEGs into portInfoMap
func (c *Controller) mergeVmIpNEGsPortInfo(service *apiv1.Service, name types.NamespacedName, portInfoMap negtypes.PortInfoMap, negUsage *metricscollector.NegServiceState, networkInfo *network.NetworkInfo) error {
	wantsILB, _ := l4annotations.WantsL4ILB(service)
	wantsStandaloneNEGLB := flags.F.EnableL4StandaloneNEGs && l4annotations.HasLoadBalancerClass(service, l4annotations.StandalonePassthroughNegLoadBalancerClass)
	needsNEGForILB := c.runL4ForILB && wantsILB
	needsNEGForNetLB := c.netLBServiceNeedsNEG(service, networkInfo)
	if !needsNEGForILB && !needsNEGForNetLB && !wantsStandaloneNEGLB {
		return nil
	}
	// Only process ILB services after L4 controller has marked it with v2 finalizer.
	if needsNEGForILB && !utils.HasL4ILBFinalizerV2(service) {
		msg := fmt.Sprintf("Skip processing NEGs for ILB Service %s/%s because it does not have the %s finalizer set by the L4 controller", service.Namespace, service.Name, common.ILBFinalizerV2)
		c.logger.Info(msg)
		// Normal rather than Warning: a missing finalizer is an expected
		// state, not a failure.
		c.recorder.Event(service, apiv1.EventTypeNormal, "ProcessServiceSkipped", msg)
		return nil
	}

	// Ignore services with LoadBalancerClass different than "networking.gke.io/l4-regional-external",
	// "networking.gke.io/l4-regional-internal" or "networking.gke.io/standalone-passthrough-lb-neg"
	// used for L4 controllers that use GCE_VM_IP NEGs.
	if service.Spec.LoadBalancerClass != nil &&
		!l4annotations.HasLoadBalancerClass(service, l4annotations.RegionalExternalLoadBalancerClass) &&
		!l4annotations.HasLoadBalancerClass(service, l4annotations.RegionalInternalLoadBalancerClass) &&
		!l4annotations.HasLoadBalancerClass(service, l4annotations.StandalonePassthroughNegLoadBalancerClass) {
		msg := fmt.Sprintf("Ignoring Service %s, namespace %s as it uses a LoadBalancerClass %s", service.Name, service.Namespace, *service.Spec.LoadBalancerClass)
		c.logger.Info(msg)
		return nil
	}

	onlyLocal := helpers.RequestsOnlyLocalTraffic(service)
	// Update usage metrics.
	negUsage.VmIpNeg = metricscollector.NewVmIpNegType(onlyLocal)
	var l4LBType negtypes.L4LBType
	if wantsStandaloneNEGLB {
		l4LBType = negtypes.L4ExternalLB // for now treat this as external since it has higher limits for backend subset
	} else if needsNEGForILB {
		l4LBType = negtypes.L4InternalLB
	} else {
		l4LBType = negtypes.L4ExternalLB
	}

	var customNegName string
	if flags.F.EnableL4CustomStandaloneNEGNames && wantsStandaloneNEGLB {
		customName, err := l4annotations.StandaloneNEGName(service)
		if err != nil {
			err = l4utils.NewUserError(err)
			c.recorder.Event(service, apiv1.EventTypeWarning, "InvalidNEGName", err.Error())
			return err
		}
		// A custom name equal to the generated one is treated as the generated name, since the NEG
		// garbage collection identifies custom named NEGs by the name differing from the generated one.
		if customName != "" && customName != c.l4Namer.L4Backend(name.Namespace, name.Name) {
			negUsage.CustomNamedNeg = 1
			customNegName = customName
		}
	}

	if flags.F.EnableL4StandaloneNEGPreprovisioning && wantsStandaloneNEGLB {
		if zones, err := l4annotations.StandaloneNEGPreprovisioningZonesAnnotation(service); err == nil && len(zones) > 0 {
			negUsage.PreprovisionedNeg++
		}
	}

	return portInfoMap.Merge(negtypes.NewPortInfoMapForVMIPNEG(name.Namespace, name.Name, c.l4Namer, onlyLocal, customNegName, networkInfo, l4LBType))
}

// netLBServiceNeedsNEG determines if NEGs need to be created for L4 NetLB.
// - service must be an L4 External Load Balancer service
// - service is a multinetwork service on a non default network OR NEGs are enabled and V3 finalizer is present.
// - service has the ExternalLoadBalancer class (these will always use NEGs).
// - service has the V3 finalizer
// otherwise the service does not need NEGs.
func (c *Controller) netLBServiceNeedsNEG(service *apiv1.Service, networkInfo *network.NetworkInfo) bool {
	wantsNetLB, _ := l4annotations.WantsL4NetLB(service)
	if !wantsNetLB {
		return false
	}
	if !networkInfo.IsDefault {
		return true
	}
	// The multinet check should be above because the runL4ForNetLB decides if NEGs
	// should be used for non multinet services.
	if !c.runL4ForNetLB {
		return false
	}
	if l4annotations.HasLoadBalancerClass(service, l4annotations.RegionalExternalLoadBalancerClass) {
		return true
	}
	if utils.HasL4NetLBFinalizerV3(service) {
		return true
	}
	return false
}

// mergeDefaultBackendServicePortInfoMap merge the PortInfoMap for the default backend service into portInfoMap
// The default backend service needs special handling since it is not explicitly referenced
// in the ingress spec.  It is either inferred and then managed by the controller, or
// it is passed to the controller via a command line flag.
// Additionally, supporting NEGs for default backends is only for L7-ILB
func (c *Controller) mergeDefaultBackendServicePortInfoMap(key string, service *apiv1.Service, portInfoMap negtypes.PortInfoMap, networkInfo *network.NetworkInfo) error {
	if !c.enableNEGsForIngress {
		return nil
	}

	if c.defaultBackendService.ID.Service.String() != key {
		return nil
	}

	scanIngress := func(qualify func(*v1.Ingress) bool) error {
		for _, m := range c.ingressLister.List() {
			ing := *m.(*v1.Ingress)
			if qualify(&ing) && ing.Spec.DefaultBackend == nil {
				svcPortTupleSet := make(negtypes.SvcPortTupleSet)
				svcPortTupleSet.Insert(negtypes.SvcPortTuple{
					Name:       c.defaultBackendService.ID.Port.Name,
					Port:       c.defaultBackendService.Port,
					TargetPort: c.defaultBackendService.TargetPort.String(),
				})
				defaultServicePortInfoMap := negtypes.NewPortInfoMap(c.defaultBackendService.ID.Service.Namespace, c.defaultBackendService.ID.Service.Name, svcPortTupleSet, c.namer, false, nil, networkInfo)
				return portInfoMap.Merge(defaultServicePortInfoMap)
			}
		}
		return nil
	}

	// ILB always has neg enabled, regardless of neg annotation.
	if err := scanIngress(utils.IsGCEL7ILBIngress); err != nil {
		return err
	}
	if c.enableIngressRegionalExternal {
		// Regional XLB always has neg enabled, regardless of annotation.
		if err := scanIngress(utils.IsGCEL7XLBRegionalIngress); err != nil {
			return err
		}
	}

	// process default backend service for L7 XLB
	negAnnotation, foundNEGAnnotation, err := negannotation.FromService(service).NEGAnnotation()
	if err != nil {
		return err
	}
	if !foundNEGAnnotation {
		return nil
	}
	if negAnnotation.Ingress == false {
		return nil
	}
	return scanIngress(utils.IsGCEIngress)
}

// syncNegStatusAnnotation syncs the neg status annotation
// it takes service namespace, name and the expected service ports for NEGs.
func (c *Controller) syncNegStatusAnnotation(namespace, name string, portMap negtypes.PortInfoMap) error {

	obj, exists, err := c.serviceLister.GetByKey(getServiceKey(namespace, name).Key())
	if err != nil {
		return err
	}
	if !exists {
		// Service no longer exists so doesn't require any update.
		return nil
	}
	service, ok := obj.(*apiv1.Service)
	if !ok {
		return fmt.Errorf("cannot convert obj to Service; obj=%T", obj)
	}

	// Remove NEG Status Annotation when no NEG is needed
	if len(portMap) == 0 {
		if _, ok := service.Annotations[negannotation.NEGStatusKey]; ok {
			newSvcObjectMeta := service.ObjectMeta.DeepCopy()
			delete(newSvcObjectMeta.Annotations, negannotation.NEGStatusKey)
			c.logger.V(2).Info("Removing NEG status annotation from service", "service", klog.KRef(namespace, name))
			_, err = patch.PatchServiceObjectMetadata(c.client.CoreV1(), service, *newSvcObjectMeta)
			return err
		}
		// service doesn't have the expose NEG annotation and doesn't need update
		return nil
	}

	// Get zones with nodes
	zones, err := c.zoneGetter.ListZones(negtypes.NodeFilterForEndpointCalculatorMode(portMap.EndpointsCalculatorMode(), c.includeDrainNodesL4Local), c.logger)
	if err != nil {
		return err
	}

	if flags.F.EnableNEGPreprovisioning {
		// Get preprovisioning zones from neg annotation
		preprovisioningZones, preprovErr := negannotation.GetPreprovisioningZones(service, c.cloud)
		if preprovErr != nil {
			msg := "Ignore zone pre-provisioning annotation"
			c.logger.Error(preprovErr, msg, "service", klog.KRef(namespace, name))
			c.recorder.Event(service, apiv1.EventTypeWarning, "IgnoreZonePreprovisioningAnnotation", fmt.Sprintf("%s err: %v", msg, preprovErr))
		}

		// Merge zones with nodes and pre-provisioning zones
		zones = sets.NewString(zones...).Insert(preprovisioningZones...).List()
	}

	if flags.F.EnableL4StandaloneNEGs && flags.F.EnableL4StandaloneNEGPreprovisioning && l4annotations.HasLoadBalancerClass(service, l4annotations.StandalonePassthroughNegLoadBalancerClass) {
		preprovisioningZones, preprovErr := l4annotations.GetStandaloneNEGPreprovisioningZones(service, c.cloud)
		if preprovErr != nil {
			msg := "Ignore zone pre-provisioning annotation"
			c.logger.Error(preprovErr, msg, "service", klog.KRef(namespace, name))
			c.recorder.Event(service, apiv1.EventTypeWarning, "IgnoreZonePreprovisioningAnnotation", fmt.Sprintf("%s err: %v", msg, preprovErr))
		}

		zones = sets.List(sets.New(zones...).Insert(preprovisioningZones...))
	}

	negStatus := negannotation.NewNegStatus(zones, portMap.ToPortNegMap())
	annotation, err := negStatus.Marshal()
	if err != nil {
		return err
	}
	existingAnnotation, ok := service.Annotations[negannotation.NEGStatusKey]
	if ok && existingAnnotation == annotation {
		return nil
	}
	newSvcObjectMeta := service.ObjectMeta.DeepCopy()
	// If enableCSM=true, it's possible a service having nil Annotations.
	if newSvcObjectMeta.Annotations == nil {
		newSvcObjectMeta.Annotations = make(map[string]string)
	}
	newSvcObjectMeta.Annotations[negannotation.NEGStatusKey] = annotation
	c.logger.V(2).Info("Updating NEG visibility annotation on service", "annotation", annotation, "service", klog.KRef(namespace, name))
	_, err = patch.PatchServiceObjectMetadata(c.client.CoreV1(), service, *newSvcObjectMeta)
	return err
}

// clearSvcNegConsistencyRecord drops the consistency record for a deleted
// SvcNeg CR, unwrapping informer tombstones. SvcNeg CRs churn with the
// services that own them, so records left behind would accumulate for the
// lifetime of the controller. The UID guard keeps a deletion event for an old
// incarnation from dropping the record of a recreated CR.
func clearSvcNegConsistencyRecord(store consistency.ConsistencyStore, obj interface{}) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	cr, ok := obj.(*svcnegv1beta1.ServiceNetworkEndpointGroup)
	if !ok {
		return
	}
	store.Clear(negtypes.SvcNegRef(cr.Namespace, cr.Name), cr.UID)
}

// clearReplacedSvcNegConsistencyRecord drops the consistency record of a
// SvcNeg CR that was deleted and recreated under the same name without the
// informer observing the deletion. After a relist the informer reports that
// as an update whose old and new objects have different UIDs, not as a
// delete event.
func clearReplacedSvcNegConsistencyRecord(store consistency.ConsistencyStore, oldObj, newObj interface{}) {
	oldCR, ok := oldObj.(*svcnegv1beta1.ServiceNetworkEndpointGroup)
	if !ok {
		return
	}
	newCR, ok := newObj.(*svcnegv1beta1.ServiceNetworkEndpointGroup)
	if !ok || oldCR.UID == newCR.UID {
		return
	}
	store.Clear(negtypes.SvcNegRef(oldCR.Namespace, oldCR.Name), oldCR.UID)
}

func (c *Controller) handleErr(err error, key interface{}) {
	if err == nil {
		c.serviceQueue.Forget(key)
		return
	}

	// A stale cache is an expected, transient condition rather than a
	// failure: requeue quietly instead of warning on the service and
	// counting it as a processing error. processService aggregates its
	// errors, so the stall has to be recognized with IsStall rather than
	// errors.As; an error that also carries a real failure is not a stall.
	if consistency.IsStall(err) {
		c.logger.V(2).Info("Informer cache has not caught up with the controller's writes yet, requeuing service", "service", key, "reason", err.Error())
		c.serviceQueue.AddRateLimited(key)
		return
	}

	msg := fmt.Sprintf("error processing service %q: %v", key, err)
	c.logger.Error(nil, msg)
	if service, exists, err := c.serviceLister.GetByKey(key.(string)); err != nil {
		c.logger.Error(err, "Failed to retrieve service from store", "service", key.(string))
		c.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
	} else if exists {
		c.recorder.Event(service.(*apiv1.Service), apiv1.EventTypeWarning, "ProcessServiceFailed", msg)
	}
	c.serviceQueue.AddRateLimited(key)
}

func (c *Controller) handleNEGBindingErr(err error, key interface{}) {
	if !c.enableNEGBinding {
		return
	}
	if err == nil {
		c.negBindingQueue.Forget(key)
		return
	}

	msg := fmt.Sprintf("error processing NEGBinding %q: %v", key, err)
	c.logger.Error(err, "Error processing NEGBinding", "binding", key)
	if c.negBindingManager != nil {
		if obj, exists, getErr := c.negBindingManager.negBindingLister.GetByKey(key.(string)); getErr == nil && exists {
			binding, ok := obj.(*negbindingv1beta1.NetworkEndpointGroupBinding)
			if !ok {
				c.logger.Error(nil, "Unexpected object type in negBindingLister during error handling", "type", fmt.Sprintf("%T", obj))
			} else {
				c.recorder.Event(binding, apiv1.EventTypeWarning, "ProcessNEGBindingFailed", msg)
			}
		}
	}
	c.negBindingQueue.AddRateLimited(key)
}

func (c *Controller) enqueueEndpointSlice(obj interface{}) {
	endpointSlice, ok := obj.(*discovery.EndpointSlice)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			c.logger.Error(nil, "Unexpected object type, expected cache.DeletedFinalStateUnknown", "objectTypeFound", fmt.Sprintf("%T", obj))
			return
		}
		if endpointSlice, ok = tombstone.Obj.(*discovery.EndpointSlice); !ok {
			c.logger.Error(nil, "Unexpected tombstone object, expected *discovery.EndpointSlice", "objectTypeFound", fmt.Sprintf("%T", obj))
			return
		}
	}
	key, err := endpointslices.EndpointSlicesServiceKey(endpointSlice)
	if err != nil {
		c.logger.Error(err, "Failed to find a service label inside endpoint slice", "endpointSlice", klog.KObj(endpointSlice))
		c.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
		return
	}
	c.logger.V(3).Info("Adding EndpointSlice to endpointQueue for processing", "endpointSlice", key)
	c.endpointQueue.Add(key)
}

func (c *Controller) enqueueNode(obj interface{}) {
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		c.logger.Error(err, "Failed to generate node key")
		c.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
		return
	}
	c.logger.V(3).Info("Adding Node to nodeQueue for processing", "node", key)
	c.nodeQueue.Add(key)
}

func (c *Controller) enqueueService(obj interface{}) {
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		c.logger.Error(err, "Failed to generate service key")
		c.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
		return
	}
	c.logger.V(3).Info("Adding Service to serviceQueue for processing", "service", key)
	c.serviceQueue.Add(key)
}

func (c *Controller) enqueueIngressServices(ing *v1.Ingress) {
	// enqueue services referenced by ingress
	keys := gatherIngressServiceKeys(ing)
	for key := range keys {
		c.enqueueService(cache.ExplicitKey(key))
	}

	// Enqueue default backend service if it is not empty.
	emptyDefaultBackendServicePort := utils.ServicePort{}
	if ing.Spec.DefaultBackend == nil && c.defaultBackendService.ID.Service.String() != emptyDefaultBackendServicePort.ID.Service.String() {
		c.enqueueService(cache.ExplicitKey(c.defaultBackendService.ID.Service.String()))
	}
}

func (c *Controller) enqueueNodeTopology(obj interface{}) {
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		c.logger.Error(err, "Failed to generate Node Topology key")
		c.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
		return
	}
	c.logger.V(3).Info("Adding NodeTopology to nodeTopologyQueue for processing", "nodeTopology", key)
	c.nodeTopologyQueue.Add(key)
}

func (c *Controller) gc() {
	if err := c.manager.GC(); err != nil {
		c.logger.Error(err, "NEG controller garbage collection failed")
		c.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
	}
}

// gatherPortMappingUsedByIngress returns a map containing port:targetport
// of all service ports of the service that are referenced by ingresses
func gatherPortMappingUsedByIngress(ings []v1.Ingress, svc *apiv1.Service, logger klog.Logger) negtypes.SvcPortTupleSet {
	ingressSvcPortTuples := make(negtypes.SvcPortTupleSet)
	for _, ing := range ings {
		if utils.IsGLBCIngress(&ing) {
			utils.TraverseIngressBackends(&ing, func(id utils.ServicePortID) bool {
				if id.Service.Name == svc.Name && id.Service.Namespace == svc.Namespace {
					servicePort := translator.ServicePort(*svc, id.Port)
					if servicePort == nil {
						logger.Error(nil, "Port not found in service", "port", fmt.Sprintf("%+v", id.Port), "service", id.Service.String())
						return false
					}
					ingressSvcPortTuples.Insert(negtypes.SvcPortTuple{
						Port:       servicePort.Port,
						Name:       servicePort.Name,
						TargetPort: servicePort.TargetPort.String(),
					})
				}
				return false
			})
		}
	}
	return ingressSvcPortTuples
}

// gatherIngressServiceKeys returns all service key (formatted as namespace/name) referenced in the ingress
func gatherIngressServiceKeys(ing *v1.Ingress) sets.String {
	set := sets.NewString()
	if ing == nil {
		return set
	}
	utils.TraverseIngressBackends(ing, func(id utils.ServicePortID) bool {
		set.Insert(utils.ServiceKeyFunc(id.Service.Namespace, id.Service.Name))
		return false
	})
	return set
}

func getIngressServicesFromStore(store cache.Store, svc *apiv1.Service) (ings []v1.Ingress) {
	for _, m := range store.List() {
		ing := *m.(*v1.Ingress)
		if ing.Namespace != svc.Namespace {
			continue
		}

		if utils.IsGLBCIngress(&ing) {
			utils.TraverseIngressBackends(&ing, func(id utils.ServicePortID) bool {
				if id.Service.Name == svc.Name {
					ings = append(ings, ing)
					return true
				}
				return false
			})
		}

	}
	return
}

func (c *Controller) negBindingWorker() {
	for {
		func() {
			key, quit := c.negBindingQueue.Get()
			if quit {
				return
			}
			defer c.negBindingQueue.Done(key)
			err := c.processNEGBinding(key.(string))
			c.handleNEGBindingErr(err, key)
			c.negMetrics.PublishNegControllerErrorCountMetrics(err, false)
		}()
	}
}

func (c *Controller) processNEGBinding(key string) error {
	if !c.enableNEGBinding {
		return nil
	}
	c.logger.V(3).Info("Processing NEGBinding", "binding", key)
	defer func() {
		now := c.syncTracker.Track()
		c.negMetrics.PublishLastSyncTimestamp(now)
		c.logger.V(3).Info("Finished processing NEGBinding", "binding", key)
	}()

	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return err
	}

	if c.readOnlyMode {
		c.negBindingManager.StopSyncer(namespace, name)
		return nil
	}

	obj, exists, err := c.negBindingManager.negBindingLister.GetByKey(key)
	if err != nil {
		return err
	}
	if !exists {
		c.negBindingManager.StopSyncer(namespace, name)
		return nil
	}

	binding, ok := obj.(*negbindingv1beta1.NetworkEndpointGroupBinding)
	if !ok {
		return fmt.Errorf("cannot convert to NetworkEndpointGroupBinding (%T)", obj)
	}

	if binding.DeletionTimestamp != nil {
		return c.negBindingManager.ReconcileDeletion(binding)
	}

	return c.negBindingManager.EnsureSyncerForNEGBinding(binding)
}

func (c *Controller) enqueueNEGBinding(obj interface{}) {
	if !c.enableNEGBinding {
		return
	}
	key, err := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)
	if err != nil {
		c.logger.Error(err, "Failed to get key for NEGBinding object", "object", obj)
		return
	}
	c.negBindingQueue.Add(key)
}

// isSingleStackIPv6Service returns true if the given service is a single stack ipv6 service
func isSingleStackIPv6Service(service *apiv1.Service) bool {
	if service.Spec.IPFamilyPolicy != nil && *service.Spec.IPFamilyPolicy != apiv1.IPFamilyPolicySingleStack {
		return false
	}
	if len(service.Spec.IPFamilies) == 1 && service.Spec.IPFamilies[0] == apiv1.IPv6Protocol {
		return true
	}
	return false
}
