/*
Copyright 2018 The Kubernetes Authors.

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

package syncers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	"google.golang.org/api/googleapi"
	v1 "k8s.io/api/core/v1"
	discovery "k8s.io/api/discovery/v1"
	"k8s.io/ingress-gce/pkg/flags"
	l4annotations "k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/network"
	"k8s.io/ingress-gce/pkg/nodetopology"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/ingress-gce/pkg/utils/endpointslices"
	"k8s.io/ingress-gce/pkg/utils/namer"

	nodetopologyv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/nodetopology/v1"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/ingress-gce/pkg/backoff"
	"k8s.io/ingress-gce/pkg/composite"
	"k8s.io/ingress-gce/pkg/neg/metrics"
	"k8s.io/ingress-gce/pkg/neg/metrics/metricscollector"
	"k8s.io/ingress-gce/pkg/neg/readiness"
	"k8s.io/ingress-gce/pkg/neg/syncers/dualstack"
	"k8s.io/ingress-gce/pkg/neg/syncers/labels"
	negtypes "k8s.io/ingress-gce/pkg/neg/types"
	"k8s.io/ingress-gce/pkg/neg/types/shared"
	"k8s.io/ingress-gce/pkg/negannotation"
	"k8s.io/ingress-gce/pkg/utils/zonegetter"
	"k8s.io/klog/v2"
)

type transactionSyncer struct {
	// metadata
	negtypes.NegSyncerKey

	// syncer provides syncer life cycle interfaces
	syncer negtypes.NegSyncer

	// syncLock ensures state transitions are thread safe
	syncLock sync.Mutex
	// needInit indicates if the NEG resources needed to be initialized.
	// needInit will be set to true under 3 conditions:
	// 1. transaction syncer is newly created
	// 2. the syncInternal function returns an error other than a quota error
	// 3. a NEG operation fails, except for quota errors and for 400 Bad
	//    Request errors of a sync that did not start in error state (see
	//    commitTransaction)
	needInit bool
	// transactions stores each transaction
	transactions networkEndpointTransactionTable

	podLister           cache.Indexer
	serviceLister       cache.Indexer
	endpointSliceLister cache.Indexer
	nodeLister          cache.Indexer
	recorder            record.EventRecorder
	cloud               negtypes.NetworkEndpointGroupCloud
	topologyProvider    negtypes.TopologyProvider
	endpointsCalculator negtypes.NetworkEndpointsCalculator

	// retry handles back off retry for NEG API operations
	retry backoff.RetryHandler

	// reflector handles NEG readiness gate and conditions for pods in NEG.
	reflector readiness.Reflector

	//kubeSystemUID used to populate Cluster UID on Neg Description when using NEG CRD
	kubeSystemUID string
	// clusterURL is used to populate ClusterURL on BoundNEGDescription
	clusterURL string

	// statusHandler is used to manage reporting and retrieving current status of NEGs
	statusHandler negtypes.NEGStatusHandler

	// customName indicates whether the NEG name is a generated one or custom one
	customName bool
	// manageLifecycle indicates whether the syncer manages creation of NEGs.
	manageLifecycle bool

	logger klog.Logger

	// errorState indicates if the syncer is in any of 4 error scenarios
	// 1. Endpoint counts from EPS is different from calculated endpoint list
	// 2. EndpontSlice has missing or invalid data
	// 3. Attach/Detach EP fails due to incorrect batch information
	// 4. Endpoint count from EPS or calculated endpoint list is 0
	// Writers hold syncLock so errorState cannot change mid-sync between
	// syncInternalImpl's reads and resetErrorState; atomic.Bool allows
	// lock-free reads (e.g. for metrics).
	errorState atomic.Bool

	// syncMetricsCollector collect sync related metrics
	syncMetricsCollector metricscollector.SyncerMetricsCollector

	// enableDegradedMode indicates whether we do endpoint calculation using degraded mode procedures
	enableDegradedMode bool
	// enableDegradedModeMetrics indicates whether we enable metrics collection for degraded mode.
	// Degraded mode calculation results will not be used when error state is triggered.
	enableDegradedModeMetrics bool
	// Enables support for Dual-Stack NEGs within the NEG Controller.
	enableDualStackNEG bool
	// enableL4NEGDetachCancel enables re-attachment logic for endpoints that are
	// detaching. This will allow the controller to call attach even if a detach
	// operation is ongoing.
	enableL4NEGDetachCancel bool

	// podLabelPropagationConfig configures the pod label to be propagated to NEG endpoints
	podLabelPropagationConfig labels.PodLabelPropagationConfig

	dsMigrator *dualstack.Migrator

	// networkInfo contains the network information to use in GCP resources (VPC URL, Subnetwork URL).
	// and the k8s network name (can be used in endpoints calculation).
	networkInfo network.NetworkInfo

	namer namer.NonDefaultSubnetNEGNamer

	// negMetrics is used to collect metrics per NEG instance
	negMetrics *metrics.NegMetrics
}

func NewTransactionSyncer(
	negSyncerKey negtypes.NegSyncerKey,
	recorder record.EventRecorder,
	cloud negtypes.NetworkEndpointGroupCloud,
	topologyProvider negtypes.TopologyProvider,
	podLister cache.Indexer,
	serviceLister cache.Indexer,
	endpointSliceLister cache.Indexer,
	nodeLister cache.Indexer,
	statusHandler negtypes.NEGStatusHandler,
	reflector readiness.Reflector,
	epc negtypes.NetworkEndpointsCalculator,
	kubeSystemUID string,
	clusterURL string,
	syncerMetrics *metricscollector.SyncerMetrics,
	customName bool,
	manageLifecycle bool,
	log klog.Logger,
	lpConfig labels.PodLabelPropagationConfig,
	enableDualStackNEG bool,
	networkInfo network.NetworkInfo,
	namer namer.NonDefaultSubnetNEGNamer,
	negMetrics *metrics.NegMetrics,
) negtypes.NegSyncer {

	logger := log.WithName("Syncer").WithValues("service", klog.KRef(negSyncerKey.Namespace, negSyncerKey.Name))
	if negSyncerKey.IsBindingKey() {
		logger = logger.WithValues("negBindingName", negSyncerKey.NEGBindingName)
	} else {
		logger = logger.WithValues("primaryNEGName", negSyncerKey.NegName)
	}

	// TransactionSyncer implements the syncer core
	ts := &transactionSyncer{
		NegSyncerKey:              negSyncerKey,
		needInit:                  true,
		transactions:              NewTransactionTable(),
		nodeLister:                nodeLister,
		podLister:                 podLister,
		serviceLister:             serviceLister,
		endpointSliceLister:       endpointSliceLister,
		recorder:                  recorder,
		cloud:                     cloud,
		topologyProvider:          topologyProvider,
		endpointsCalculator:       epc,
		reflector:                 reflector,
		kubeSystemUID:             kubeSystemUID,
		clusterURL:                clusterURL,
		statusHandler:             statusHandler,
		syncMetricsCollector:      syncerMetrics,
		customName:                customName,
		manageLifecycle:           manageLifecycle,
		logger:                    logger,
		enableDegradedMode:        flags.F.EnableDegradedMode,
		enableDegradedModeMetrics: flags.F.EnableDegradedModeMetrics,
		enableL4NEGDetachCancel:   flags.F.EnableL4NEGDetachCancel,
		enableDualStackNEG:        enableDualStackNEG,
		podLabelPropagationConfig: lpConfig,
		networkInfo:               networkInfo,
		namer:                     namer,
		negMetrics:                negMetrics,
	}
	// Syncer implements life cycle logic
	syncer := newSyncer(negSyncerKey, serviceLister, recorder, ts, logger, negMetrics)
	// transactionSyncer needs syncer interface for internals
	ts.syncer = syncer
	ts.retry = backoff.NewDelayRetryHandler(func() { syncer.Sync() }, backoff.NewExponentialBackoffHandler(maxRetries, minRetryDelay, maxRetryDelay))
	ts.dsMigrator = dualstack.NewMigrator(enableDualStackNEG, syncer, negSyncerKey, syncerMetrics, ts, logger)
	return syncer
}

func GetEndpointsCalculator(podLister, nodeLister, serviceLister cache.Indexer, zoneGetter *zonegetter.ZoneGetter, syncerKey negtypes.NegSyncerKey, mode negtypes.EndpointsCalculatorMode, logger klog.Logger, enableDualStackNEG bool, enableIPv6NodeNEGEndpoints bool, syncMetricsCollector *metricscollector.SyncerMetrics, networkInfo *network.NetworkInfo, l4LBType negtypes.L4LBType, negMetrics *metrics.NegMetrics) negtypes.NetworkEndpointsCalculator {
	serviceKey := strings.Join([]string{syncerKey.Name, syncerKey.Namespace}, "/")
	if syncerKey.NegType == negtypes.VmIpEndpointType {
		nodeLister := listers.NewNodeLister(nodeLister)
		switch mode {
		case negtypes.L4LocalMode:
			return NewLocalL4EndpointsCalculator(LocalL4EndpointsCalculatorParams{
				NodeLister:               nodeLister,
				ZoneGetter:               zoneGetter,
				SvcId:                    serviceKey,
				NetworkInfo:              networkInfo,
				LbType:                   l4LBType,
				NegMetrics:               negMetrics,
				IncludeDrainNodesL4Local: syncerKey.IncludeDrainNodesL4Local,
				AllowIPv6Fallback:        enableIPv6NodeNEGEndpoints,
			}, logger)
		default:
			return NewClusterL4EndpointsCalculator(ClusterL4EndpointsCalculatorParams{
				NodeLister:        nodeLister,
				ZoneGetter:        zoneGetter,
				SvcId:             serviceKey,
				NetworkInfo:       networkInfo,
				LbType:            l4LBType,
				NegMetrics:        negMetrics,
				AllowIPv6Fallback: enableIPv6NodeNEGEndpoints,
			}, logger)
		}
	}
	return NewL7EndpointsCalculator(
		zoneGetter,
		podLister,
		nodeLister,
		serviceLister,
		syncerKey,
		logger,
		enableDualStackNEG,
		syncMetricsCollector,
		negMetrics,
	)
}

// syncWave is the state shared by the transactions that a single
// syncNetworkEndpoints call starts. Transactions of different waves can be in
// flight at the same time. syncLock must be held to read or write its fields.
type syncWave struct {
	// startedInErrorState is whether the sync that started the wave began in
	// error state.
	startedInErrorState bool
	// failed is whether any transaction of the wave has failed so far.
	failed bool
	// pending is the number of transactions of the wave that have not been
	// committed yet.
	pending int
}

func (s *transactionSyncer) sync() error {
	err := s.syncInternal()
	if err != nil {
		s.syncLock.Lock()
		// Skip re-initializing on single quota errors (e.g. ListNetworkEndpoints).
		// utilerrors.Aggregate is not unwrapped by errors.As, so combined errors
		// (such as ensureErr + syncErr) still set needInit.
		if !utils.IsQuotaExceededError(err) && !negtypes.IsStrategyQuotaError(err) {
			s.needInit = true
		}
		s.syncLock.Unlock()
	}
	return err
}

func (s *transactionSyncer) syncInternal() error {
	s.syncLock.Lock()
	defer s.syncLock.Unlock()

	start := time.Now()
	err := s.syncInternalImpl()
	if err != nil {
		if syncErr := negtypes.ClassifyError(err); syncErr.IsErrorState {
			s.logger.Info("Enter degraded mode", "reason", syncErr.Reason)
			if s.enableDegradedMode {
				s.recordEvent(v1.EventTypeWarning, "EnterDegradedMode", fmt.Sprintf("Entering degraded mode for NEG %s due to sync err: %v", s.NegSyncerKey.String(), syncErr))
			}
			s.setErrorState()
		}
	}
	needInit, reportErr := s.statusHandler.ReportSyncStatus(err)
	if reportErr != nil {
		s.logger.Error(reportErr, "Failed to report sync status on Status reporter")
	}
	if needInit {
		s.needInit = true
	}
	s.negMetrics.PublishNegSyncMetrics(string(s.NegSyncerKey.NegType), string(s.endpointsCalculator.Mode()), err, start)
	s.syncMetricsCollector.UpdateSyncerStatusInMetrics(s.NegSyncerKey, err, s.inErrorState())
	return err
}

func (s *transactionSyncer) syncInternalImpl() error {
	isStopped := s.syncer.IsStopped()
	isShuttingDown := s.syncer.IsShuttingDown()
	if isStopped || isShuttingDown {
		s.logger.Info("Skip syncing NEG", "negSyncerKey", s.NegSyncerKey.String(), "syncerStopped", isStopped, "syncerShuttingDown", isShuttingDown)
		return nil
	}
	topologyChange := s.isTopologyChange()
	// Decide if endpoint health should be retrieved when listing endpoints.
	// Only matters for L4 Local mode.
	needInitDrainStatus := s.needInit && s.enableL4NEGDetachCancel && s.endpointsCalculator.Mode() == negtypes.L4LocalMode

	var ensureErr error
	var ensuredSubnetZones map[string]sets.Set[string]
	if s.needInit || topologyChange || s.NegSyncerKey.IsBindingKey() {
		s.logger.Info("Need to ensure network endpoint groups", "needInit", s.needInit, "topologyChange", topologyChange)

		// Passing ensured NEGs forward from ensureNetworkEndpointGroups() if called during this sync as reading from statusHandler in the same sync might result in reading stale data.
		ensuredSubnetZones, ensureErr = s.ensureNetworkEndpointGroups()
		if ensureErr == nil {
			s.needInit = false
		} else {
			// Resync will be triggered only after this iteration will complete syncing ensured NEGs.
			ensureErr = fmt.Errorf("%w: %v", negtypes.ErrNegNotFound, ensureErr)
			s.needInit = true

			// if not a single NEG ensured - no need to continue resync
			if len(ensuredSubnetZones) == 0 {
				return ensureErr
			}
		}
	} else {
		var err error
		ensuredSubnetZones, err = s.statusHandler.SubnetToZonesMap()
		if err != nil {
			return fmt.Errorf("failed to get subnet to zones map from status handler: %w", err)
		}
	}
	s.logger.V(2).Info("Sync NEG", "negSyncerKey", s.NegSyncerKey.String(), "endpointsCalculatorMode", s.endpointsCalculator.Mode())

	subnetConfigs := s.topologyProvider.ListSubnetsInDefaultNetwork(s.logger)
	subnetToNegMapping, err := s.generateSubnetToNegNameMap(subnetConfigs)
	if err != nil {
		s.logger.Error(err, "failed to generate subnet to neg name mapping")
		return err
	}

	currentMap, currentPodLabelMap, drainingEndpoints, err := retrieveExistingZoneNetworkEndpointMap(subnetToNegMapping, s.topologyProvider, ensuredSubnetZones, s.cloud, s.NegSyncerKey.GetAPIVersion(), s.enableDualStackNEG, s.networkInfo, s.logger, s.negMetrics, needInitDrainStatus, !s.NegSyncerKey.IsBindingKey())
	if err != nil {
		return fmt.Errorf("%w: %w", negtypes.ErrCurrentNegEPNotFound, err)
	}
	s.logStats(currentMap, "current NEG endpoints")

	// Merge the current state from cloud with the transaction table together
	// The combined state represents the eventual result when all transactions completed
	mergeTransactionIntoZoneEndpointMap(currentMap, s.transactions, s.logger)
	s.logStats(currentMap, "after in-progress operations have completed, NEG endpoints")

	var targetMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
	var endpointPodMap negtypes.EndpointPodMap
	slices, err := s.endpointSliceLister.ByIndex(endpointslices.EndpointSlicesByServiceIndex, endpointslices.FormatEndpointSlicesServiceKey(s.Namespace, s.Name))
	if err != nil {
		return fmt.Errorf("%w: %v", negtypes.ErrEPSNotFound, err)
	}
	if len(slices) < 1 {
		s.logger.Error(nil, "Endpoint slices for the service doesn't exist. Skipping NEG sync")
		return nil
	}
	endpointSlices := convertUntypedToEPS(slices)
	s.computeEPSStaleness(endpointSlices)

	endpointsData := negtypes.EndpointsDataFromEndpointSlices(endpointSlices)
	targetMap, endpointPodMap, err = s.getEndpointsCalculation(endpointsData, currentMap)

	var degradedTargetMap, notInDegraded, onlyInDegraded map[negtypes.NEGLocation]negtypes.NetworkEndpointSet
	var degradedPodMap negtypes.EndpointPodMap
	var degradedModeErr error
	if s.enableDegradedModeMetrics || s.enableDegradedMode {
		degradedTargetMap, degradedPodMap, degradedModeErr = s.endpointsCalculator.CalculateEndpointsDegradedMode(endpointsData, currentMap)
		if degradedModeErr == nil { // we collect metrics when the normal calculation doesn't run into error
			s.logStats(targetMap, "normal mode desired NEG endpoints")
			s.logStats(degradedTargetMap, "degraded mode desired NEG endpoints")
			notInDegraded, onlyInDegraded = calculateNetworkEndpointDifference(targetMap, degradedTargetMap)
			if err == nil {
				computeDegradedModeCorrectness(notInDegraded, onlyInDegraded, string(s.NegSyncerKey.NegType), s.logger, s.negMetrics)
			}
		}
	}

	if !s.enableDegradedMode {
		if err != nil {
			return err
		}
		s.logger.Info("Using normal mode endpoint calculation")
	} else {
		if !s.inErrorState() && err != nil {
			return err // if we encounter an error, we will return and run the next sync in degraded mode
		}
		if degradedModeErr != nil {
			return degradedModeErr
		}
		if s.inErrorState() {
			s.logger.Info("Using degraded mode endpoint calculation")
			targetMap = degradedTargetMap
			endpointPodMap = degradedPodMap
		} else {
			s.logger.Info("Using normal mode endpoint calculation")
		}
	}

	// Filter out locations without NEGs to prevent attaching endpoints in locations where is no NEG
	targetMap = s.dropLocationsWithoutNEGs(targetMap, currentMap)
	targetMap = s.cleanOldNEGs(targetMap)

	// The error state may be reset below, so capture whether this sync started
	// in it. commitTransaction uses it to tell a NEG operation that is rejected
	// for the first time from one that is rejected again.
	startedInErrorState := s.inErrorState()

	// When the flags are not enabled, error state should be reset when no
	// error occurs in the sync.
	// notInDegraded and onlyInDegraded are not populated when the flags are
	// not enabled, so they would always be empty and reset error state.
	if len(notInDegraded) == 0 && len(onlyInDegraded) == 0 {
		s.logger.Info("Exit degraded mode")
		if s.enableDegradedMode && s.inErrorState() {
			s.recordEvent(v1.EventTypeNormal, "ExitDegradedMode", fmt.Sprintf("NEG %s is no longer in degraded mode", s.NegSyncerKey.String()))
		}
		s.resetErrorState()
	}
	s.logStats(targetMap, "desired NEG endpoints")

	if s.NegType == negtypes.VmIpEndpointType {
		s.syncMetricsCollector.UpdateL4BackendPods(s.NegSyncerKey, l4BackendPods(s.EpCalculatorMode, endpointsData, targetMap))
	}

	// Calculate the endpoints to add and delete to transform the current state to desire state
	addEndpoints, removeEndpoints := calculateNetworkEndpointDifference(targetMap, currentMap)
	// Calculate Pods that are already in the NEG
	_, committedEndpoints := calculateNetworkEndpointDifference(addEndpoints, targetMap)

	// Filtering of migration endpoints should happen before we filter out
	// the transaction endpoints. Not doing so could result in an attempt to
	// attach an endpoint which is still undergoing detachment-due-to-migration.
	migrationZone := s.dsMigrator.Filter(addEndpoints, removeEndpoints, committedEndpoints)

	// Filter out the endpoints with existing transaction
	// This mostly happens when transaction entry require reconciliation but the transaction is still progress
	// e.g. endpoint A is in the process of adding to NEG N, and the new desire state is not to have A in N.
	// This ensures the endpoint that requires reconciliation to wait till the existing transaction to complete.
	if s.enableL4NEGDetachCancel && s.endpointsCalculator.Mode() == negtypes.L4LocalMode {
		filterEndpointByTransactionExclDetach(addEndpoints, s.transactions, s.logger)
		if len(drainingEndpoints) > 0 {
			reAddDrainingEndpointsThatAreInTargetMap(addEndpoints, targetMap, drainingEndpoints, s.logger)
		}
	} else {
		filterEndpointByTransaction(addEndpoints, s.transactions, s.logger)
	}
	filterEndpointByTransaction(removeEndpoints, s.transactions, s.logger)
	// filter out the endpoints that are in transaction
	filterEndpointByTransaction(committedEndpoints, s.transactions, s.logger)

	var endpointPodLabelMap labels.EndpointPodLabelMap
	// Only fetch label from pod for L7 endpoints
	if flags.F.EnableNEGLabelPropagation && s.NegType == negtypes.VmIpPortEndpointType {
		endpointPodLabelMap = getEndpointPodLabelMap(addEndpoints, endpointPodMap, s.podLister, s.podLabelPropagationConfig, s.recorder, s.logger, s.negMetrics)
		publishAnnotationSizeMetrics(addEndpoints, endpointPodLabelMap, s.negMetrics)
	}

	s.syncMetricsCollector.SetLabelPropagationStats(s.NegSyncerKey, collectLabelStats(currentPodLabelMap, endpointPodLabelMap, targetMap))

	if s.needCommit() {
		s.commitPods(committedEndpoints, endpointPodMap)
	}

	if len(addEndpoints) == 0 && len(removeEndpoints) == 0 {
		s.logger.V(3).Info("No endpoint change. Skip syncing NEG.", s.Namespace, s.Name)
		return ensureErr
	}

	s.logEndpoints(addEndpoints, "adding endpoint")
	s.logEndpoints(removeEndpoints, "removing endpoint")
	if syncErr := s.syncNetworkEndpoints(addEndpoints, removeEndpoints, endpointPodLabelMap, migrationZone, startedInErrorState); syncErr != nil {
		return utilerrors.NewAggregate([]error{ensureErr, syncErr})
	}
	return ensureErr
}

// reAddDrainingEndpointsThatAreInTargetMap will make sure that endpoints that are draining
// are added if they are in the targetMap (the intended state from k8s)
// There could be cases where there is no detach entry in the transactionTable
// but the endpoint is in fact detaching (after controller restart for example).
// We need the controller to be able to detect this, re-attach and effectively cancel the drain if needed.
func reAddDrainingEndpointsThatAreInTargetMap(addEndpoints, targetMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, drainingEndpoints map[negtypes.NetworkEndpoint]string, logger klog.Logger) {
	for zoneSubnet, endpointSet := range targetMap {
		for _, endpoint := range endpointSet.List() {
			if healthStatus, ok := drainingEndpoints[endpoint]; ok {
				logger.V(2).Info("Re-adding endpoint since it has a health status indicating draining but should be kept in the NEG", "endpoint", endpoint, "healthStatus", healthStatus)
				if addEndpoints[zoneSubnet] == nil {
					addEndpoints[zoneSubnet] = negtypes.NewNetworkEndpointSet()
				}
				addEndpoints[zoneSubnet].Insert(endpoint)
			}
		}
	}
}

func (s *transactionSyncer) generateSubnetToNegNameMap(subnetConfigs []nodetopologyv1.SubnetConfig) (map[string]string, error) {
	defaultSubnet, err := utils.KeyName(s.networkInfo.SubnetworkURL)
	if err != nil {
		s.logger.Error(err, "Errored getting default subnet from NetworkInfo when retrieving existing endpoints")
		return nil, err
	}

	subnetToNegMapping := make(map[string]string)
	// If networkInfo is not on the default subnet, then this service is using
	// multi-networking which cannot be used with multi subnet clusters. Even though
	// multi-networking subnet is using a non default subnet name, we use the default
	// neg naming which differs from how multi subnet cluster non default NEG names are
	// handled.
	if !s.networkInfo.IsDefault {
		negName, err := s.getNEGName(defaultSubnet)
		if err != nil {
			return nil, err
		}
		subnetToNegMapping[defaultSubnet] = negName
		return subnetToNegMapping, nil
	}

	for _, subnetConfig := range subnetConfigs {
		negName, err := s.getNEGName(subnetConfig.Name)
		if err != nil {
			s.logger.Error(err, "Errored when getting NEG name when retrieving existing endpoints", "subnet", subnetConfig.Name)
			return nil, err
		}
		subnetToNegMapping[subnetConfig.Name] = negName
	}

	return subnetToNegMapping, nil
}

func (s *transactionSyncer) getEndpointsCalculation(
	endpointsData []negtypes.EndpointsData,
	currentMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet,
) (map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negtypes.EndpointPodMap, error) {
	targetMap, endpointPodMap, endpointsExcludedInCalculation, err := s.endpointsCalculator.CalculateEndpoints(endpointsData, currentMap)
	if err != nil {
		return nil, nil, err
	}
	if s.enableDegradedMode {
		err = s.endpointsCalculator.ValidateEndpoints(endpointsData, endpointPodMap, endpointsExcludedInCalculation)
		if err != nil {
			return nil, nil, err
		}
	}
	return targetMap, endpointPodMap, nil
}

func (s *transactionSyncer) inErrorState() bool {
	return s.errorState.Load()
}

// InErrorState is a wrapper for exporting inErrorState().
func (s *transactionSyncer) InErrorState() bool {
	return s.inErrorState()
}

// syncLock must already be acquired before execution
func (s *transactionSyncer) setErrorState() {
	s.errorState.Store(true)
}

// syncLock must already be acquired before execution
func (s *transactionSyncer) resetErrorState() {
	s.errorState.Store(false)
}

// candidateNodeFilter returns the zone filter appropriate for this syncer's
// endpoint calculator mode. Centralises the derivation used by both
// ensureNetworkEndpointGroups and isZoneChange so they always agree.
func (s *transactionSyncer) candidateNodeFilter() zonegetter.Filter {
	return negtypes.NodeFilterForEndpointCalculatorMode(s.EpCalculatorMode, s.NegSyncerKey.IncludeDrainNodesL4Local)
}

// listTargetZonesPerSubnet lists all zones with candidate nodes and merges them with pre-provisioning zones.
func (s *transactionSyncer) listTargetZonesPerSubnet() (shared.ZonesPerSubnetMap, error) {
	// NEGs should be created in zones with candidate nodes only.
	zonesPerSubnet, err := s.topologyProvider.ListZonesPerSubnet(s.candidateNodeFilter(), s.networkInfo, s.logger)
	if err != nil {
		return nil, err
	}

	// All zones to manage should be set in NEGBinding CR directly
	if s.NegSyncerKey.IsBindingKey() {
		return zonesPerSubnet, nil
	}

	preprovisioningZones := s.getPreprovisioningZones()
	if len(preprovisioningZones) == 0 {
		return zonesPerSubnet, nil
	}

	// If there are no candidate nodes yet, ListZonesPerSubnet returns an empty map.
	// Populate the cluster subnets so pre-provisioned NEGs are still created.
	if len(zonesPerSubnet) == 0 {
		if s.networkInfo.IsDefault {
			for _, subnetConfig := range s.topologyProvider.ListSubnetsInDefaultNetwork(s.logger) {
				zonesPerSubnet[subnetConfig.Name] = sets.New[string]()
			}
		} else {
			subnetName, err := utils.KeyName(s.networkInfo.SubnetworkURL)
			if err != nil {
				return nil, fmt.Errorf("failed to parse subnet name from SubnetworkURL %q: %w", s.networkInfo.SubnetworkURL, err)
			}
			zonesPerSubnet[subnetName] = sets.New[string]()
		}
	}

	// Merge workload zones with pre-provisioning zones.
	for subnetConfig, zones := range zonesPerSubnet {
		zonesPerSubnet[subnetConfig] = zones.Insert(preprovisioningZones...)
	}

	return zonesPerSubnet, nil
}

// getPreprovisioningZones resolves pre-provisioning zones from the Service annotation
// appropriate for this syncer's NEG type. On error, it logs, emits a Warning event on
// the Service, and returns nil to fall back to node zones.
func (s *transactionSyncer) getPreprovisioningZones() []string {
	var preprovisioningZones []string
	var preprovErr error

	switch s.NegSyncerKey.NegType {
	case negtypes.VmIpEndpointType:
		if !flags.F.EnableL4StandaloneNEGs || !flags.F.EnableL4StandaloneNEGPreprovisioning {
			return nil
		}
		service := getService(s.serviceLister, s.Namespace, s.Name, s.logger, s.negMetrics)
		if !l4annotations.WantsL4StandaloneNEG(service) {
			return nil
		}
		preprovisioningZones, preprovErr = l4annotations.GetStandaloneNEGPreprovisioningZones(service, s.cloud)
	case negtypes.VmIpPortEndpointType:
		if !flags.F.EnableNEGPreprovisioning {
			return nil
		}
		service := getService(s.serviceLister, s.Namespace, s.Name, s.logger, s.negMetrics)
		preprovisioningZones, preprovErr = negannotation.GetPreprovisioningZones(service, s.cloud)
	default:
		return nil
	}

	if preprovErr != nil {
		msg := "Ignore zone pre-provisioning annotation"
		s.logger.Error(preprovErr, msg)
		s.recordEvent(v1.EventTypeWarning, "IgnoreZonePreprovisioningAnnotation", fmt.Sprintf("%s err: %v", msg, preprovErr))
		return nil
	}
	return preprovisioningZones
}

type negZoneKey struct {
	negName string
	zone    string
}

// ensureNetworkEndpointGroups ensures NEGs are created and configured correctly in the corresponding zones.
func (s *transactionSyncer) ensureNetworkEndpointGroups() (shared.ZonesPerSubnetMap, error) {

	zonesPerSubnet, err := s.listTargetZonesPerSubnet()
	if err != nil {
		return nil, err
	}

	var errList []error
	var negObjs []*composite.NetworkEndpointGroup
	updateNEGStatus := true
	negsByLocation := make(map[string]int)
	ensuredSubnetZones := make(shared.ZonesPerSubnetMap)
	checkedNEGs := sets.New[negZoneKey]()

	// Get default subnet from syncer's networkInfo.
	defaultSubnet, err := utils.KeyName(s.networkInfo.SubnetworkURL)
	if err != nil {
		s.logger.Error(err, "Errored getting default subnet from NetworkInfo when ensuring NEGs")
		return nil, err
	}

	var subnetConfigs []nodetopologyv1.SubnetConfig
	// Handle scenario for multi-networking
	if s.networkInfo.IsDefault {
		// This is the non-multi-networking case. Evaluate all subnets using the
		// zoneGetter.

		// List all existing subnets from the cluster.
		subnetConfigs = s.topologyProvider.ListSubnetsInDefaultNetwork(s.logger)
	} else {
		// This is the multi-networking case where the VPC under consideration
		// is not the default. Use the pre configured subnet from the
		// networkInfo, effectively disregarding any concept of multi-subnets in
		// this case.

		subnetConfig, err := nodetopology.SubnetConfigFromSubnetURL(s.networkInfo.SubnetworkURL)
		if err != nil {
			return nil, err
		}
		subnetConfigs = []nodetopologyv1.SubnetConfig{subnetConfig}
	}

	expectedNEGDesc := s.expectedNEGDescription()

	for _, subnetConfig := range subnetConfigs {
		zones, ok := zonesPerSubnet[subnetConfig.Name]
		if !ok {
			// s.topologyProvider.ListSubnetsInDefaultNetwork and s.topologyProvider.ListZonesPerSubnet should return same set of subnets for Multi-Subnet.
			// Therefore this condition should be true only for multi-networking where we don't want NEGs in default subnet
			continue
		}
		negName, err := s.getNEGName(subnetConfig.Name)
		if err != nil {
			s.logger.Error(err, "Unable to get the name of the NEG based on the subnet name", "subnetName", subnetConfig.Name)
			errList = append(errList, err)
			continue
		}
		networkInfo := s.networkInfo

		if subnetConfig.Name != defaultSubnet {

			// Determine the networkInfo for the non-default subnet NEGs.
			resourceID, err := cloud.ParseResourceURL(subnetConfig.SubnetPath)
			if err != nil {
				s.logger.Error(err, "Failed to parse subnet path", "subnetPath", subnetConfig.SubnetPath)
				errList = append(errList, err)
				continue
			}
			// Add compute and version GA prefix.
			networkInfo.SubnetworkURL = cloud.SelfLink(meta.VersionGA, resourceID.ProjectID, resourceID.Resource, resourceID.Key)
		}

		for zone := range zones {
			key := negZoneKey{negName: negName, zone: zone}
			if checkedNEGs.Has(key) {
				continue
			}
			checkedNEGs.Insert(key)

			var negObj *composite.NetworkEndpointGroup
			negObj, err = ensureNetworkEndpointGroup(
				s.Namespace,
				s.Name,
				negName,
				zone,
				s.NegSyncerKey.String(),
				expectedNEGDesc,
				s.NegSyncerKey.NegType,
				s.cloud,
				s.serviceLister,
				s.recorder,
				s.NegSyncerKey.GetAPIVersion(),
				s.customName,
				s.manageLifecycle,
				networkInfo,
				s.logger,
				s.negMetrics,
			)
			if err != nil {
				errList = append(errList, err)
				// Do not modify NEG Status if there is conflict within the same cluster
				// and namespace because the CR is owned by a different syncer.
				if errors.Is(err, utils.ErrNEGUsedByAnotherSyncer) {
					updateNEGStatus = false
					break
				}
			}

			if err == nil {
				negObjs = append(negObjs, negObj)
				negsByLocation[zone]++
				if _, ok := ensuredSubnetZones[subnetConfig.Name]; !ok {
					ensuredSubnetZones[subnetConfig.Name] = sets.New[string]()
				}
				ensuredSubnetZones[subnetConfig.Name].Insert(zone)
			}
		}
	}

	ensuredOldNegs, statusOnlyOldNegs, oldNegErrs := s.getNEGsToKeepInStatus(checkedNEGs)
	for _, negObj := range ensuredOldNegs {
		subnet, err := utils.KeyName(negObj.Subnetwork)
		if err != nil {
			s.logger.Error(err, "Failed to extract subnet name from old NEG subnetwork URL", "subnetwork", negObj.Subnetwork)
			errList = append(errList, err)
			continue
		}
		negID, err := cloud.ParseResourceURL(negObj.SelfLink)
		if err != nil {
			s.logger.Error(err, "Failed to parse old NEG selfLink", "selfLink", negObj.SelfLink)
			errList = append(errList, err)
			continue
		}
		if _, ok := ensuredSubnetZones[subnet]; !ok {
			ensuredSubnetZones[subnet] = sets.New[string]()
		}
		ensuredSubnetZones[subnet].Insert(negID.Key.Zone)
	}
	negObjs = append(negObjs, ensuredOldNegs...)
	negObjs = append(negObjs, statusOnlyOldNegs...)
	errList = append(errList, oldNegErrs...)

	// Zones are iterated over from a map, so negObjs and errList order is non-deterministic.
	// Sort them to avoid unnecessary status patches and duplicate event series with reordered error messages.
	slices.SortFunc(negObjs, func(a, b *composite.NetworkEndpointGroup) int {
		return cmp.Compare(a.SelfLink, b.SelfLink)
	})
	slices.SortFunc(errList, func(a, b error) int {
		return cmp.Compare(a.Error(), b.Error())
	})

	if updateNEGStatus {
		if err := s.statusHandler.ReportStatus(negObjs, errList); err != nil {
			s.logger.Error(err, "Failed to report ensured NEGs on Status reporter")
		}
	}

	s.syncMetricsCollector.UpdateSyncerNegCount(s.NegSyncerKey, negsByLocation)
	return ensuredSubnetZones, utilerrors.NewAggregate(errList)
}

// syncNetworkEndpoints spins off go routines to execute NEG operations. The
// transactions it starts form one wave: one go routine per NEG and operation,
// each sending its endpoints in batches one after the other.
// startedInErrorState is whether the calling sync began in error state.
func (s *transactionSyncer) syncNetworkEndpoints(addEndpoints, removeEndpoints map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, endpointPodLabelMap labels.EndpointPodLabelMap, migrationZone negtypes.NEGLocation, startedInErrorState bool) error {
	// One transaction is started per NEG location with endpoints and operation.
	// They are counted before any of them starts, so that none can see the wave
	// as complete while others are still to be started.
	wave := &syncWave{
		startedInErrorState: startedInErrorState,
		pending:             nonEmptyEndpointSets(addEndpoints) + nonEmptyEndpointSets(removeEndpoints),
	}
	syncFunc := func(endpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, operation transactionOp) error {
		for negLocation, endpointSet := range endpointMap {
			zone := negLocation.Zone
			subnet := negLocation.Subnet
			if endpointSet.Len() == 0 {
				s.logger.V(2).Info("0 endpoints in the endpoint list. Skipping operation", "operation", attachOp, "negSyncerKey", s.NegSyncerKey.String(), "zone", zone, "subnet", subnet)
				continue
			}

			batches, err := makeEndpointBatches(endpointSet, s.NegType, endpointPodLabelMap, s.logger)
			if err != nil {
				return err
			}

			transEntry := transactionEntry{
				Operation: operation,
				Zone:      zone,
				Subnet:    subnet,
			}

			// Insert networkEndpoint into transaction table
			for _, batch := range batches {
				for networkEndpoint := range batch {
					s.transactions.Put(networkEndpoint, transEntry)
				}
			}

			if operation == attachOp {
				go s.attachNetworkEndpoints(negLocation, batches, wave)
			}
			if operation == detachOp {
				isMigrationDetach := zone == migrationZone.Zone && subnet == migrationZone.Subnet
				if isMigrationDetach {
					// Prevent any further migration-detachments from starting while one
					// is already in progress.
					s.dsMigrator.Pause()
				}
				go s.detachNetworkEndpoints(negLocation, batches, isMigrationDetach, wave)
			}
		}
		return nil
	}

	if err := syncFunc(addEndpoints, attachOp); err != nil {
		return err
	}

	if err := syncFunc(removeEndpoints, detachOp); err != nil {
		return err
	}
	return nil
}

// attachNetworkEndpoints attaches the batches of network endpoints to the NEG
// and then commits the transactions that are still pending.
func (s *transactionSyncer) attachNetworkEndpoints(negLocation negtypes.NEGLocation, batches []map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint, wave *syncWave) {
	s.logger.V(2).Info("Attaching endpoints to NEG.", "countOfEndpointsBeingAttached", endpointCount(batches), "batchCount", len(batches), "negSyncerKey", s.NegSyncerKey.String(), "zone", negLocation.Zone, "subnet", negLocation.Subnet)
	pendingEndpoints, err := s.applyEndpointBatches(attachOp, negLocation, batches)

	// WARNING: commitTransaction must be called at last for analyzing the operation result
	s.commitTransaction(attachOp, err, pendingEndpoints, wave)
}

// detachNetworkEndpoints detaches the batches of network endpoints from the
// NEG and then commits the transactions that are still pending.
func (s *transactionSyncer) detachNetworkEndpoints(negLocation negtypes.NEGLocation, batches []map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint, hasMigrationDetachments bool, wave *syncWave) {
	s.logger.V(2).Info("Detaching endpoints from NEG.", "countOfEndpointsBeingDetached", endpointCount(batches), "batchCount", len(batches), "negSyncerKey", s.NegSyncerKey.String(), "zone", negLocation.Zone, "subnet", negLocation.Subnet)
	pendingEndpoints, err := s.applyEndpointBatches(detachOp, negLocation, batches)

	if hasMigrationDetachments {
		// Unpause the migration since the ongoing migration-detachments have
		// concluded.
		s.dsMigrator.Continue(err)
	}

	// WARNING: commitTransaction must be called at last for analyzing the operation result
	s.commitTransaction(detachOp, err, pendingEndpoints, wave)
}

// applyEndpointBatches runs operation against the NEG once per batch, in
// order, and stops at the first error. Sending the batches one after the other
// avoids concurrent mutating calls to the same NEG within a wave.
//
// With detach cancellation in L4 Local mode, endpoints whose detach transaction
// is no longer in the table (a later sync re-attached the endpoint, whether
// that attach is still in flight or has already committed) are removed from
// each detach batch before it is sent, so that a later batch does not undo a
// newer attach.
//
// For multi-batch calls, each intermediate batch is cleared as soon as its
// operation succeeds, so that the next sync can commit its pods and reconcile
// its endpoints without waiting for the remaining batches. No sync is triggered
// per batch. The last batch is left uncleared in the transaction table for the
// caller to commit.
// It returns the endpoints whose transactions are still pending: on failure,
// the failed batch and all unsent batches; on success, the last batch (or nil
// if batches is empty or all endpoints in the last batch were cancelled).
func (s *transactionSyncer) applyEndpointBatches(operation transactionOp, negLocation negtypes.NEGLocation, batches []map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint) (map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint, error) {
	filterCancelledDetaches := operation == detachOp && s.enableL4NEGDetachCancel && s.endpointsCalculator.Mode() == negtypes.L4LocalMode
	for i, batch := range batches {
		if filterCancelledDetaches {
			s.syncLock.Lock()
			cancelled := 0
			for networkEndpoint := range batch {
				if tr, ok := s.transactions.Get(networkEndpoint); !ok || tr.Operation != detachOp {
					delete(batch, networkEndpoint)
					cancelled++
				}
			}
			s.syncLock.Unlock()
			if cancelled > 0 {
				s.logger.Info("Removed endpoints whose detach was cancelled from the batch", "cancelledEndpoints", cancelled, "remainingEndpoints", len(batch), "negSyncerKey", s.NegSyncerKey.String(), "zone", negLocation.Zone, "subnet", negLocation.Subnet)
			}
			if len(batch) == 0 {
				continue
			}
		}
		if err := s.operationInternal(operation, negLocation, batch, s.logger); err != nil {
			return mergeEndpointBatches(batches[i:]), err
		}
		// Leave the last batch for the caller so it can clear transactions and
		// trigger the follow-up sync atomically under one syncLock.
		if i == len(batches)-1 {
			return batch, nil
		}
		s.syncLock.Lock()
		s.clearTransactions(operation, batch)
		s.syncLock.Unlock()
	}
	return nil, nil
}

// mergeEndpointBatches returns the union of batches.
func mergeEndpointBatches(batches []map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint) map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint {
	merged := map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint{}
	for _, batch := range batches {
		maps.Copy(merged, batch)
	}
	return merged
}

// endpointCount returns the number of endpoints in batches.
func endpointCount(batches []map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint) int {
	count := 0
	for _, batch := range batches {
		count += len(batch)
	}
	return count
}

// nonEmptyEndpointSets returns the number of NEG locations in endpointMap that
// have at least one endpoint.
func nonEmptyEndpointSets(endpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet) int {
	count := 0
	for _, endpointSet := range endpointMap {
		if endpointSet.Len() > 0 {
			count++
		}
	}
	return count
}

// operationInternal executes a single NEG attach or detach API call, publishes
// operation metrics, records Kubernetes events, and sets errorState on invalid
// endpoint batch responses.
func (s *transactionSyncer) operationInternal(operation transactionOp, negLocation negtypes.NEGLocation, networkEndpointMap map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint, logger klog.Logger) error {
	var err error
	start := time.Now()
	networkEndpoints := []*composite.NetworkEndpoint{}
	for _, ne := range networkEndpointMap {
		networkEndpoints = append(networkEndpoints, ne)
	}
	zone := negLocation.Zone
	negName, err := s.getNEGName(negLocation.Subnet)
	if err != nil {
		s.logger.Error(err, "Errored getting NEG name when updating NEG endpoints", "subnet", negLocation.Subnet)
		return err
	}
	if operation == attachOp {
		err = s.cloud.AttachNetworkEndpoints(negName, zone, networkEndpoints, s.NegSyncerKey.GetAPIVersion(), logger)
	}
	if operation == detachOp {
		err = s.cloud.DetachNetworkEndpoints(negName, zone, networkEndpoints, s.NegSyncerKey.GetAPIVersion(), logger)
	}

	// Publish operation latency before taking syncLock so lock contention with
	// an in-progress sync is not counted as GCE API duration.
	s.negMetrics.PublishNegOperationMetrics(operation.String(), string(s.NegSyncerKey.NegType), string(s.NegSyncerKey.GetAPIVersion()), err, len(networkEndpointMap), start)

	if err == nil {
		s.recordEvent(v1.EventTypeNormal, operation.String(), fmt.Sprintf("%s %d network endpoint(s) (NEG %q in zone %q)", operation.String(), len(networkEndpointMap), negName, zone))
		s.syncMetricsCollector.UpdateSyncerStatusInMetrics(s.NegSyncerKey, nil, s.inErrorState())
		return nil
	}

	s.recordEvent(v1.EventTypeWarning, operation.String()+"Failed", fmt.Sprintf("Failed to %s %d network endpoint(s) (NEG %q in zone %q): %v", operation.String(), len(networkEndpointMap), negName, zone, err))
	err = checkEndpointBatchErr(err, operation)
	syncErr := negtypes.ClassifyError(err)
	// Only invalid endpoint batch errors enter error state; other failures leave
	// errorState unchanged without taking syncLock.
	if !syncErr.IsErrorState {
		s.syncMetricsCollector.UpdateSyncerStatusInMetrics(s.NegSyncerKey, syncErr, s.inErrorState())
		return err
	}

	s.logger.Error(err, "Detected unexpected error when checking endpoint update response", "operation", operation)
	s.syncLock.Lock()
	defer s.syncLock.Unlock()
	s.logger.Info("Enter degraded mode", "reason", syncErr.Reason)
	if s.enableDegradedMode {
		s.recordEvent(v1.EventTypeWarning, "EnterDegradedMode", fmt.Sprintf("Entering degraded mode for NEG %s due to sync err: %v", s.NegSyncerKey.String(), syncErr))
	}
	s.setErrorState()
	s.syncMetricsCollector.UpdateSyncerStatusInMetrics(s.NegSyncerKey, syncErr, true)
	return err
}

// checkEndpointBatchErr checks the error from endpoint batch response
// it returns an error-state error if NEG API error is due to bad endpoint batch request
// otherwise, it returns the error unmodified
func checkEndpointBatchErr(err error, operation transactionOp) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	var gerr *googleapi.Error
	if !errors.As(err, &gerr) {
		return fmt.Errorf("%w: %w", negtypes.ErrInvalidAPIResponse, err)
	}
	if gerr.Code == http.StatusBadRequest {
		if operation == attachOp {
			return fmt.Errorf("%w: %w", negtypes.ErrInvalidEPAttach, err)
		}
		if operation == detachOp {
			return fmt.Errorf("%w: %w", negtypes.ErrInvalidEPDetach, err)
		}
	}
	return err
}

func (s *transactionSyncer) recordEvent(eventType, reason, eventDesc string) {
	if svc := getService(s.serviceLister, s.Namespace, s.Name, s.logger, s.negMetrics); svc != nil {
		s.recorder.Event(svc, eventType, reason, eventDesc)
	}
}

// commitTransaction commits the transactions for the input endpoints.
// It will trigger syncer retry in the following conditions:
// 1. Any of the transaction committed needed to be reconciled
// 2. Input error was not nil
// wave is the wave the transactions belong to. The retry backoff is reset only
// when the last transaction of a wave without failures is committed.
func (s *transactionSyncer) commitTransaction(op transactionOp, err error, networkEndpointMap map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint, wave *syncWave) {
	s.syncLock.Lock()
	defer s.syncLock.Unlock()

	// If error is not nil, trigger backoff retry
	// If any transaction needs reconciliation, trigger resync.
	// needRetry indicates if the transaction needs to backoff and retry
	needRetry := false

	if err != nil {
		// Trigger NEG initialization if the error can be explained by the NEG
		// object being deleted or misconfigured.
		isBadRequest := utils.IsHTTPErrorCode(err, http.StatusBadRequest)
		switch {
		case utils.IsQuotaExceededError(err) || negtypes.IsStrategyQuotaError(err):
			// The NEG is not at fault, and initializing it would spend more
			// read quota.
		case isBadRequest && op == attachOp && wave.startedInErrorState:
			// The attach was rejected again after the previous sync had
			// already put the syncer in error state, so the NEG itself may be
			// misconfigured.
			s.needInit = true
		case isBadRequest:
			// Most likely an invalid endpoint in the request, for example a VM
			// that disappeared during a node drain. operationInternal has put
			// the syncer in error state for the next sync.
		default:
			s.needInit = true
		}
		needRetry = true
		wave.failed = true
		s.negMetrics.PublishNegControllerErrorCountMetrics(err, false)
	}

	s.clearTransactions(op, networkEndpointMap)
	wave.pending--

	if needRetry {
		if negtypes.IsStrategyQuotaError(err) {
			s.syncer.Sync()
		} else {
			if retryErr := s.retry.Retry(); retryErr != nil {
				s.recordEvent(v1.EventTypeWarning, "RetryFailed", fmt.Sprintf("Failed to retry NEG sync for %q: %v", s.NegSyncerKey.String(), retryErr))
				s.negMetrics.PublishNegControllerErrorCountMetrics(retryErr, false)
			}
		}
		return
	}
	// Reset the retry backoff only once every transaction of the wave has
	// succeeded, whatever order they commit in.
	if !wave.failed && wave.pending == 0 {
		s.retry.Reset()
	}
	// always trigger Sync to commit pods
	s.syncer.Sync()
}

// clearTransactions removes the transactions of the input endpoints for the
// operation from the transaction table.
// syncLock must already be acquired before execution
func (s *transactionSyncer) clearTransactions(op transactionOp, networkEndpointMap map[negtypes.NetworkEndpoint]*composite.NetworkEndpoint) {
	for networkEndpoint := range networkEndpointMap {
		tr, ok := s.transactions.Get(networkEndpoint)
		// do not remove if the operation types don't match. There is an edge case where the endpoint could be in an ongoing long detach but we allow an attach to stop detachment.
		// In this case the attach will overwrite the transaction entry. One of these operations will finish earlier and we don't want it to remove the entry.
		if s.enableL4NEGDetachCancel && s.endpointsCalculator.Mode() == negtypes.L4LocalMode && ok && tr.Operation != op {
			s.logger.Info("Mismatched transaction operation type. Likely re-attaching an endpoint.", "endpoint", networkEndpoint)
			continue
		}
		// clear transaction
		if !ok {
			s.logger.Error(nil, "Endpoint was not found in the transaction table.", "endpoint", networkEndpoint)
			continue
		}
		s.transactions.Delete(networkEndpoint)
	}
}

// needCommit determines if commitPods need to be invoked.
func (s *transactionSyncer) needCommit() bool {
	// commitPods will be a no-op in case of VM_IP NEGs, but skip it to avoid printing non-relevant warning logs.
	return s.NegType != negtypes.VmIpEndpointType
}

// commitPods groups the endpoints by zone and signals the readiness reflector to poll pods of the NEG
func (s *transactionSyncer) commitPods(endpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, endpointPodMap negtypes.EndpointPodMap) {
	for negLocation, endpointSet := range endpointMap {
		zoneEndpointMap := negtypes.EndpointPodMap{}
		for _, endpoint := range endpointSet.List() {
			podName, ok := endpointPodMap[endpoint]
			if !ok {
				s.logger.Error(nil, "Endpoint is not included in the endpointPodMap", "endpoint", endpoint, "endpointPodMap", fmt.Sprintf("%+v", endpointPodMap))
				continue
			}
			zoneEndpointMap[endpoint] = podName
		}
		negName, err := s.getNEGName(negLocation.Subnet)
		if err != nil {
			s.logger.Error(err, "Errored getting NEG name when committing pods", "subnet", negLocation.Subnet)
			continue
		}
		syncerKey := s.NegSyncerKey
		syncerKey.NegName = negName
		s.reflector.CommitPods(syncerKey, negName, negLocation.Zone, zoneEndpointMap)
	}
}

// isTopologyChange returns true if a topology (zones/subnets) change has occurred by comparing which zones/subnets have NEGs are initialized in
// to zones/subnets NEGs are expected to be in
func (s *transactionSyncer) isTopologyChange() bool {
	existingSubnetZones, err := s.statusHandler.SubnetToZonesMap()
	if err != nil {
		s.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
		s.logger.Error(err, "unable to retrieve subnet-zones mapping from status handler")
		return false
	}

	wantSubnetZones, err := s.listTargetZonesPerSubnet()
	if err != nil {
		s.logger.Error(err, "unable to list zones")
		s.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
		return false
	}

	return !wantSubnetZones.Equal(existingSubnetZones)
}

// dropLocationsWithoutNEGs excludes locations from targetMap that do not exist in currentMap.
func (s *transactionSyncer) dropLocationsWithoutNEGs(targetMap, currentMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet) map[negtypes.NEGLocation]negtypes.NetworkEndpointSet {
	filteredMap := make(map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, len(targetMap))
	for loc, endpoints := range targetMap {
		if _, ok := currentMap[loc]; ok {
			filteredMap[loc] = endpoints
		} else {
			s.logger.Info("Excluding target endpoints for location as there is no NEG", "location", loc)
		}
	}
	return filteredMap
}

// cleanOldNEGs filters the targetMap and forces 0 desired endpoints for locations
// that are no longer desired (i.e. not in the spec or not owned due to conflict).
func (s *transactionSyncer) cleanOldNEGs(targetMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet) map[negtypes.NEGLocation]negtypes.NetworkEndpointSet {
	desiredZones, err := s.listTargetZonesPerSubnet()
	if err != nil {
		s.logger.Error(err, "Failed to list target zones per subnet, skipping cleanOldNEGs")
		return targetMap
	}

	resultMap := make(map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, len(targetMap))
	for loc, endpoints := range targetMap {
		zones, ok := desiredZones[loc.Subnet]
		if ok && zones.Has(loc.Zone) {
			resultMap[loc] = endpoints
		} else {
			s.logger.Info("Location is not desired, forcing empty endpoints to trigger drain", "location", loc)
			resultMap[loc] = negtypes.NewNetworkEndpointSet()
		}
	}
	return resultMap
}

// filterEndpointByTransaction removes the all endpoints from endpoint map if they exists in the transaction table
func filterEndpointByTransaction(endpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, table networkEndpointTransactionTable, logger klog.Logger) {
	for _, endpointSet := range endpointMap {
		for _, endpoint := range endpointSet.List() {
			if entry, ok := table.Get(endpoint); ok {
				logger.V(2).Info("Endpoint is removed from the endpoint set as transaction still exists.", "endpoint", endpoint, "transactionEntry", entry)
				endpointSet.Delete(endpoint)
			}
		}
	}
}

func filterEndpointByTransactionExclDetach(endpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, table networkEndpointTransactionTable, logger klog.Logger) {
	for zoneSubnet, endpointSet := range endpointMap {
		for _, endpoint := range endpointSet.List() {
			if entry, ok := table.Get(endpoint); ok {
				if entry.Operation == detachOp {
					logger.V(2).Info("Endpoint is NOT removed from the endpoint set as existing transaction is DELETE. Detach should be cancelled", "endpoint", endpoint, "transactionEntry", entry)
					continue
				}
				logger.V(2).Info("Endpoint is removed from the endpoint set as transaction still exists.", "endpoint", endpoint, "transactionEntry", entry)
				endpointSet.Delete(endpoint)
				if len(endpointSet) == 0 {
					delete(endpointMap, zoneSubnet)
				}
			}
		}
	}
}

// mergeTransactionIntoZoneEndpointMap merges the ongoing transaction into the endpointMap.
// This converts the existing endpointMap to the state when all transactions completed
func mergeTransactionIntoZoneEndpointMap(endpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, transactions networkEndpointTransactionTable, logger klog.Logger) {
	for _, endpointKey := range transactions.Keys() {
		entry, ok := transactions.Get(endpointKey)
		// If called in syncInternal, as the transaction table
		if !ok {
			logger.V(2).Info("Transaction entry of key was not found.", "endpointKey", endpointKey)
			continue
		}
		key := negtypes.NEGLocation{Zone: entry.Zone, Subnet: entry.Subnet}
		// Add endpoints in attach transaction
		if entry.Operation == attachOp {
			if _, ok := endpointMap[key]; !ok {
				endpointMap[key] = negtypes.NewNetworkEndpointSet()
			}
			endpointMap[key].Insert(endpointKey)
		}
		// Remove endpoints in detach transaction
		if entry.Operation == detachOp {
			if _, ok := endpointMap[key]; !ok {
				continue
			}
			endpointMap[key].Delete(endpointKey)
		}
	}
}

// logStats logs aggregated stats of the input endpointMap
func (s *transactionSyncer) logStats(endpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, desc string) {
	var keyAndValues []any
	keyAndValues = append(keyAndValues, "description" /* key */, desc /* value */)
	for negLocation, endpointSet := range endpointMap {
		key := fmt.Sprintf("{zone:'%v',subnet:'%v'}", negLocation.Zone, negLocation.Subnet)
		value := fmt.Sprintf("%d endpoints", endpointSet.Len())
		keyAndValues = append(keyAndValues, key, value)
	}
	s.logger.V(3).Info("Stats for NEGs", keyAndValues...)
}

// logEndpoints logs individual endpoint in the input endpointMap
func (s *transactionSyncer) logEndpoints(endpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, desc string) {
	s.logger.V(3).Info("Endpoints for NEG", "description", desc, "endpointMap", fmt.Sprintf("%+v", endpointMap))
}

func convertUntypedToEPS(endpointSliceUntyped []interface{}) []*discovery.EndpointSlice {
	endpointSlices := make([]*discovery.EndpointSlice, len(endpointSliceUntyped))
	for i, slice := range endpointSliceUntyped {
		endpointslice := slice.(*discovery.EndpointSlice)
		endpointSlices[i] = endpointslice
	}
	return endpointSlices
}

func (s *transactionSyncer) computeEPSStaleness(endpointSlices []*discovery.EndpointSlice) {
	lastSyncTimestamp, err := s.statusHandler.LastSyncTime()
	if err != nil {
		s.logger.Error(err, "unable to retrieve last sync time from status reporter")
		s.negMetrics.PublishNegControllerErrorCountMetrics(err, true)
		return
	}
	for _, endpointSlice := range endpointSlices {
		epsCreationTimestamp := endpointSlice.ObjectMeta.CreationTimestamp

		epsStaleness := time.Since(lastSyncTimestamp)
		// if this endpoint slice is newly created/created after last sync
		if lastSyncTimestamp.Before(epsCreationTimestamp.Time) {
			epsStaleness = time.Since(epsCreationTimestamp.Time)
		}
		s.negMetrics.PublishNegEPSStalenessMetrics(epsStaleness)
		s.logger.V(3).Info("Endpoint slice syncs", "Namespace", endpointSlice.Namespace, "Name", endpointSlice.Name, "staleness", epsStaleness)
	}
}

// expectedNEGDescription returns the description of the NEGs managed by the syncer,
// used both to create the NEGs and to verify the ownership of existing ones.
func (s *transactionSyncer) expectedNEGDescription() utils.NEGDescription {
	if s.NegSyncerKey.IsBindingKey() {
		return utils.BoundNEGDescription{
			ClusterURL: s.clusterURL,
			Namespace:  s.Namespace,
			BackendRef: s.NegSyncerKey.Name,
		}
	}
	standardNEGDesc := utils.StandardNEGDescription{
		ClusterUID:  s.kubeSystemUID,
		Namespace:   s.Namespace,
		ServiceName: s.Name,
		Port:        fmt.Sprint(s.NegSyncerKey.PortTuple.Port),
	}
	if isCustomNamedVmIpNEG(s.customName, s.NegSyncerKey.NegType) {
		// Custom named GCE_VM_IP NEGs could have been created outside of the cluster,
		// the strict description ensures they are only used if owned by the service.
		return utils.CustomL4PassthroughNEGDescription{Desc: standardNEGDesc}
	}
	return standardNEGDesc
}

// getNEGName returns the name of the NEG for the given subnet.
func (s *transactionSyncer) getNEGName(subnet string) (string, error) {
	// NEG name for binding syncer should be get from namer only, as there might not be name for default network
	// or it can be changed during the syncer lifecycle.
	if s.NegSyncerKey.IsBindingKey() {
		return s.getNonDefaultSubnetNEGName(subnet)
	}

	// For multi-net or in case multi-subnet is disabled - default NEG name used (as there is only single subnet then, therefore no need for multiple NEG names)
	if !flags.F.EnableMultiSubnetClusterPhase1 || !s.networkInfo.IsDefault {
		return s.NegSyncerKey.NegName, nil
	}

	defaultSubnet, err := utils.KeyName(s.networkInfo.SubnetworkURL)
	if err != nil {
		return "", err
	}

	// For non-binding syncer namer used for non-default subnet only; NEG name for default is stored in syncer key
	if subnet != defaultSubnet {
		return s.getNonDefaultSubnetNEGName(subnet)
	}
	return s.NegSyncerKey.NegName, nil
}

// getNonDefaultSubnetNEGName returns the name of the NEG based on the subnet name.
func (s *transactionSyncer) getNonDefaultSubnetNEGName(subnet string) (string, error) {
	if s.customName {
		negName, err := s.namer.NonDefaultSubnetCustomNEG(s.NegSyncerKey.NegName, subnet)
		if err != nil {
			return "", err
		}
		return negName, nil
	}

	return s.namer.NonDefaultSubnetNEG(s.NegSyncerKey.Namespace, s.NegSyncerKey.Name, subnet, s.NegSyncerKey.PortTuple.Port)
}

// computeDegradedModeCorrectness computes degraded mode correctness metrics based on the difference between degraded mode and normal calculation
func computeDegradedModeCorrectness(notInDegraded, onlyInDegraded map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, negType string, logger klog.Logger, m *metrics.NegMetrics) {
	logger.Info("Exporting degraded mode correctness metrics", "notInDegraded", fmt.Sprintf("%+v", notInDegraded), "onlyInDegraded", fmt.Sprintf("%+v", onlyInDegraded))
	notInDegradedEndpoints := 0
	for _, val := range notInDegraded {
		notInDegradedEndpoints += len(val)
	}
	m.PublishDegradedModeCorrectnessMetrics(notInDegradedEndpoints, metrics.NotInDegradedEndpoints, negType)
	onlyInDegradedEndpoints := 0
	for _, val := range onlyInDegraded {
		onlyInDegradedEndpoints += len(val)
	}
	m.PublishDegradedModeCorrectnessMetrics(onlyInDegradedEndpoints, metrics.OnlyInDegradedEndpoints, negType)
}

// getEndpointPodLabelMap goes through all the endpoints to be attached and fetches the labels from the endpoint pods.
func getEndpointPodLabelMap(endpoints map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, endpointPodMap negtypes.EndpointPodMap, podLister cache.Store, lpConfig labels.PodLabelPropagationConfig, recorder record.EventRecorder, logger klog.Logger, m *metrics.NegMetrics) labels.EndpointPodLabelMap {
	endpointPodLabelMap := labels.EndpointPodLabelMap{}
	for _, endpointSet := range endpoints {
		for endpoint := range endpointSet {
			key := fmt.Sprintf("%s/%s", endpointPodMap[endpoint].Namespace, endpointPodMap[endpoint].Name)
			obj, ok, err := podLister.GetByKey(key)
			if err != nil || !ok {
				m.PublishLabelPropagationError(labels.OtherError)
				logger.Error(err, "getEndpointPodLabelMap: error getting pod", "pod", key, "exist", ok)
				m.PublishNegControllerErrorCountMetrics(err, true)
				continue
			}
			pod, ok := obj.(*v1.Pod)
			if !ok {
				m.PublishLabelPropagationError(labels.OtherError)
				logger.Error(nil, "expected type *v1.Pod", "pod", key, "type", fmt.Sprintf("%T", obj))
				continue
			}
			labelMap, err := labels.GetPodLabelMap(pod, lpConfig, m)
			if err != nil {
				recorder.Eventf(pod, v1.EventTypeWarning, "LabelsExceededLimit", "Label Propagation Error: %v", err)
				m.PublishNegControllerErrorCountMetrics(err, true)
			}
			endpointPodLabelMap[endpoint] = labelMap
		}
	}
	return endpointPodLabelMap
}

// publishAnnotationSizeMetrics goes through all the endpoints to be attached
// and publish annotation size metrics.
func publishAnnotationSizeMetrics(endpoints map[negtypes.NEGLocation]negtypes.NetworkEndpointSet, endpointPodLabelMap labels.EndpointPodLabelMap, m *metrics.NegMetrics) {
	for _, endpointSet := range endpoints {
		for endpoint := range endpointSet {
			labelMap := endpointPodLabelMap[endpoint]
			m.PublishAnnotationMetrics(labels.GetPodLabelMapSize(labelMap), len(labelMap))
		}
	}
}

// collectLabelStats calculate the number of endpoints and the number of endpoints with annotations.
func collectLabelStats(currentPodLabelMap, addPodLabelMap labels.EndpointPodLabelMap, targetEndpointMap map[negtypes.NEGLocation]negtypes.NetworkEndpointSet) metricscollector.LabelPropagationStats {
	labelPropagationStats := metricscollector.LabelPropagationStats{}
	for _, endpointSet := range targetEndpointMap {
		for endpoint := range endpointSet {
			labelPropagationStats.NumberOfEndpoints += 1
			if currentPodLabelMap[endpoint] != nil || addPodLabelMap[endpoint] != nil {
				labelPropagationStats.EndpointsWithAnnotation += 1
			}
		}
	}
	return labelPropagationStats
}

// getNEGsToKeepInStatus returns a list of NEGs that should be kept in status even though are not in target topology.
// Mainly used to keep track of NEGs which are currently cleaned up as part of NEGBinding flow.
func (s *transactionSyncer) getNEGsToKeepInStatus(checkedNEGs sets.Set[negZoneKey]) ([]*composite.NetworkEndpointGroup, []*composite.NetworkEndpointGroup, []error) {
	var ensuredOldNegs []*composite.NetworkEndpointGroup
	var statusOnlyOldNegs []*composite.NetworkEndpointGroup
	var errList []error

	if !s.NegSyncerKey.IsBindingKey() {
		return nil, nil, nil
	}

	existingZones, err := s.statusHandler.SubnetToZonesMap()
	if err != nil {
		s.logger.Error(err, "Failed to get subnet to zones map from status handler")
		return nil, nil, []error{err}
	}
	if len(existingZones) == 0 {
		return nil, nil, nil
	}

	defaultSubnetID, err := cloud.ParseResourceURL(s.networkInfo.SubnetworkURL)
	if err != nil {
		s.logger.Error(err, "Failed to parse subnetwork URL", "subnetURL", s.networkInfo.SubnetworkURL)
		return nil, nil, []error{err}
	}

	expectedDesc := utils.BoundNEGDescription{
		ClusterURL: s.clusterURL,
		Namespace:  s.Namespace,
		BackendRef: s.NegSyncerKey.Name,
	}

	for subnet, zones := range existingZones {
		subnetURL := cloud.SelfLink(meta.VersionGA, defaultSubnetID.ProjectID, defaultSubnetID.Resource, meta.RegionalKey(subnet, defaultSubnetID.Key.Region))
		for zone := range zones {
			negName, err := s.getNEGName(subnet)
			if err != nil {
				s.logger.Error(err, "Failed to get NEG name for subnet", "subnet", subnet)
				errList = append(errList, err)
				continue
			}

			// Skip NEGs that were already attempted to be ensured or checked
			key := negZoneKey{negName: negName, zone: zone}
			if checkedNEGs.Has(key) {
				continue
			}
			checkedNEGs.Insert(key)

			negObj, err := s.cloud.GetNetworkEndpointGroup(negName, zone, s.NegSyncerKey.GetAPIVersion(), s.logger)
			if err != nil {
				if utils.IsNotFoundError(err) {
					s.logger.Info("Previously managed NEG not found in GCE, treating as cleaned up", "neg", negName, "zone", zone)
					continue
				}
				s.logger.Error(err, "Failed to retrieve previously managed NEG from GCE", "neg", negName, "zone", zone)
				errList = append(errList, err)

				// Try to still preserve NEG in case of error (if not 404)
				s.logger.Info("Preserving previously managed NEG in status after retrieval error", "neg", negName, "zone", zone)
				statusOnlyOldNegs = append(statusOnlyOldNegs, &composite.NetworkEndpointGroup{
					Name:       negName,
					Zone:       zone,
					SelfLink:   cloud.SelfLink(s.NegSyncerKey.GetAPIVersion(), defaultSubnetID.ProjectID, "networkEndpointGroups", meta.ZonalKey(negName, zone)),
					Subnetwork: subnetURL,
				})
				continue
			}

			negLogger := s.logger.WithValues("negName", negName, "zone", zone)
			if err := verifyNEGDescription(negObj, zone, expectedDesc, s.customName, negLogger); err != nil {
				negLogger.Error(err, "Skipping previously managed NEG from status due to invalid description")
				continue
			}
			if err := verifyNEGNetwork(negObj, zone, s.NegSyncerKey.NegType, s.networkInfo.NetworkURL, subnetURL); err != nil {
				negLogger.Error(err, "Skipping previously managed NEG from status due to network or subnetwork mismatch")
				continue
			}

			hasOngoingTransactions := s.hasTransactions(subnet, zone)
			hasEndpoints, err := s.hasEndpoints(negName, zone)
			if err != nil {
				s.logger.Error(err, "Failed to check if NEG has endpoints", "neg", negName, "zone", zone)
				errList = append(errList, err)
				statusOnlyOldNegs = append(statusOnlyOldNegs, negObj)
				continue
			}

			// NEG not cleaned up - should be preserved in status
			if hasOngoingTransactions || hasEndpoints {
				s.logger.Info("Including old NEG in status as it still has endpoints or pending transactions", "neg", negName, "zone", zone, "hasEndpoints", hasEndpoints, "hasTransactions", hasOngoingTransactions)
				ensuredOldNegs = append(ensuredOldNegs, negObj)
			} else {
				s.logger.Info("Excluding previously managed NEG from status as it has no endpoints and no pending transactions", "neg", negName, "zone", zone)
			}
		}
	}
	return ensuredOldNegs, statusOnlyOldNegs, errList
}

// hasEndpoints returns true if the NEG has any endpoints attached in GCE.
func (s *transactionSyncer) hasEndpoints(negName, zone string) (bool, error) {
	endpoints, err := s.cloud.ListNetworkEndpoints(negName, zone, false, s.NegSyncerKey.GetAPIVersion(), s.logger)
	if err != nil {
		if utils.IsNotFoundError(err) {
			return false, nil
		}
		return false, err
	}
	return len(endpoints) > 0, nil
}

// hasTransactions returns true if there are any pending transactions (attach/detach) for the given subnet and zone.
func (s *transactionSyncer) hasTransactions(subnet, zone string) bool {
	for _, key := range s.transactions.Keys() {
		if entry, ok := s.transactions.Get(key); ok {
			if entry.Subnet == subnet && entry.Zone == zone {
				return true
			}
		}
	}
	return false
}
