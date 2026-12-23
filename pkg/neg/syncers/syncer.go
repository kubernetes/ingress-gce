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
	"fmt"
	"sync"
	"time"

	apiv1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/ingress-gce/pkg/backoff"
	"k8s.io/ingress-gce/pkg/neg/metrics"
	negtypes "k8s.io/ingress-gce/pkg/neg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
)

type syncerCore interface {
	sync() error
	resetNeedInit()
}

// syncer is a NEG syncer skeleton.
// It handles state transitions and backoff retry operations.
type syncer struct {
	// metadata
	negtypes.NegSyncerKey

	// NEG sync function
	core syncerCore

	// event recording
	serviceLister cache.Indexer
	recorder      record.EventRecorder

	// syncer states
	stateLock    sync.Mutex
	stopped      bool
	shuttingDown bool

	// sync signal and retry handling
	syncCh  chan any
	clock   clock.Clock
	backoff backoff.BackoffHandler

	logger     klog.Logger
	negMetrics *metrics.NegMetrics
}

func newSyncer(negSyncerKey negtypes.NegSyncerKey, serviceLister cache.Indexer, recorder record.EventRecorder, core syncerCore, logger klog.Logger, negMetrics *metrics.NegMetrics) *syncer {
	return &syncer{
		NegSyncerKey:  negSyncerKey,
		core:          core,
		serviceLister: serviceLister,
		recorder:      recorder,
		stopped:       true,
		shuttingDown:  false,
		clock:         clock.RealClock{},
		backoff:       backoff.NewExponentialBackoffHandler(maxRetries, minRetryDelay, maxRetryDelay),
		logger:        logger,
		negMetrics:    negMetrics,
	}
}

func (s *syncer) Start() error {
	// Release stateLock before calling resetNeedInit to preserve syncLock -> stateLock ordering.
	syncCh, err := func() (chan any, error) {
		s.stateLock.Lock()
		defer s.stateLock.Unlock()
		if !s.stopped {
			return nil, fmt.Errorf("NEG syncer for %s is already running", s.NegSyncerKey.String())
		}
		if s.shuttingDown {
			return nil, fmt.Errorf("NEG syncer for %s is shutting down", s.NegSyncerKey.String())
		}

		s.logger.V(2).Info("Starting NEG syncer for service port", "negSyncerKey", s.NegSyncerKey.String())
		s.initLocked()
		return s.syncCh, nil
	}()
	if err != nil {
		return err
	}

	s.core.resetNeedInit()

	go func() {
		for {
			// equivalent to never retry
			retryCh := make(<-chan time.Time)
			err := s.core.sync()
			if err != nil {
				go s.negMetrics.PublishNegControllerErrorCountMetrics(err, false)
				delay, retryErr := time.Duration(0), error(nil)
				if !negtypes.IsStrategyQuotaError(err) {
					delay, retryErr = s.backoff.NextDelay()
				}
				retryMsg := ""
				if retryErr == backoff.ErrRetriesExceeded {
					retryMsg = "(will not retry)"
				} else {
					retryCh = s.clock.After(delay)
					retryMsg = "(will retry)"
				}

				s.logger.Error(err, "Sync failed", "syncerKey", s.NegSyncerKey.String(), "retry", retryMsg)

				if svc := getService(s.serviceLister, s.Namespace, s.Name, s.logger, s.negMetrics); svc != nil {
					s.recorder.Eventf(svc, apiv1.EventTypeWarning, "SyncNetworkEndpointGroupFailed", "Failed to sync NEG %q %s: %v", s.NegSyncerKey.NegName, retryMsg, err)
				}
			} else {
				s.backoff.ResetDelay()
			}

			select {
			case _, open := <-syncCh:
				if !open {
					s.stateLock.Lock()
					s.shuttingDown = false
					s.stateLock.Unlock()
					s.logger.V(2).Info("Stopping NEG syncer", "negSyncerKey", s.NegSyncerKey.String())
					return
				}
			case <-retryCh:
				// continue to sync
			}
		}
	}()
	return nil
}

// init resets the syncer to the running state. It acquires s.stateLock.
func (s *syncer) init() {
	s.stateLock.Lock()
	defer s.stateLock.Unlock()
	s.initLocked()
}

// initLocked resets the syncer to the running state.
// The caller must hold s.stateLock.
func (s *syncer) initLocked() {
	s.stopped = false
	s.syncCh = make(chan interface{}, 1)
}

func (s *syncer) Stop() {
	s.stateLock.Lock()
	defer s.stateLock.Unlock()
	if !s.stopped {
		s.logger.V(2).Info("Stopping NEG syncer for service port", "negSyncerKey", s.NegSyncerKey.String())
		s.stopped = true
		s.shuttingDown = true
		close(s.syncCh)
	}
}

func (s *syncer) Sync() bool {
	s.stateLock.Lock()
	defer s.stateLock.Unlock()
	if s.stopped {
		s.logger.Info("NEG syncer is already stopped.", "negSyncerKey", s.NegSyncerKey.String())
		return false
	}
	select {
	case s.syncCh <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *syncer) IsStopped() bool {
	s.stateLock.Lock()
	defer s.stateLock.Unlock()
	return s.stopped
}

func (s *syncer) IsShuttingDown() bool {
	s.stateLock.Lock()
	defer s.stateLock.Unlock()
	return s.shuttingDown
}
