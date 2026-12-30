package framework

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"k8s.io/klog/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
	mtmetrics "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/mtmetrics"
)

type deletingTenantState struct {
	tenantUID string
	cancel    context.CancelFunc
}

// manager coordinates lifecycle of controllers scoped to individual ProviderConfigs.
// It ensures per-ProviderConfig controller startup is idempotent, adds/removes
// finalizers, and wires stop channels for clean shutdown.
//
// This manager assumes it is invoked by a workqueue that guarantees
// the same ProviderConfig key is never processed concurrently.
type manager struct {
	controllers *ControllerMap

	client            dynamic.Interface
	finalizerName     string
	controllerName    string
	controllerStarter ControllerStarter

	deletingMu sync.Mutex
	deleting   map[string]*deletingTenantState
	tenantUIDs map[string]string
}

// newManager constructs a new generic ProviderConfig controller manager.
// It does not start any controllers until StartControllersForProviderConfig is invoked.
func newManager(client dynamic.Interface, finalizerName string, controllerStarter ControllerStarter,
) *manager {
	return newManagerWithControllerName(client, finalizerName, "", controllerStarter)
}

// newManagerWithControllerName constructs a new generic ProviderConfig controller manager
// with an explicit controllerName for lifecycle metrics.
func newManagerWithControllerName(client dynamic.Interface, finalizerName string, controllerName string, controllerStarter ControllerStarter) *manager {
	if controllerName == "" {
		var err error
		controllerName, err = controllerNameFromFinalizer(finalizerName)
		if err != nil {
			klog.Errorf("cannot derive controller name from finalizer %q; %s metric will not be emitted: %v", finalizerName, providerConfigControllerRunningMetricName, err)
		}
	}
	return &manager{
		controllers:       NewControllerMap(),
		client:            client,
		finalizerName:     finalizerName,
		controllerName:    controllerName,
		controllerStarter: controllerStarter,
		deleting:          make(map[string]*deletingTenantState),
		tenantUIDs:        make(map[string]string),
	}
}

// extractTenantUID returns spec.principalInfo.id, or the ProviderConfig name when
// it is not set. The second result reports whether the name was used.
func extractTenantUID(pc *unstructured.Unstructured) (string, bool) {
	tenantUID, found, err := unstructured.NestedString(pc.Object, "spec", "principalInfo", "id")
	if err != nil || !found || tenantUID == "" {
		return pc.GetName(), true
	}
	return tenantUID, false
}

var providerConfigGVR = schema.GroupVersionResource{
	Group:    "cloud.gke.io",
	Version:  "v1",
	Resource: "providerconfigs",
}

var providerConfigGVK = schema.GroupVersionKind{
	Group:   "cloud.gke.io",
	Version: "v1",
	Kind:    "ProviderConfig",
}

// providerConfigKey returns the key for a ProviderConfig in the controller map.
func providerConfigKey(pc *unstructured.Unstructured) string {
	return pc.GetName()
}

func (m *manager) getProviderConfig(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	return m.client.Resource(providerConfigGVR).Get(ctx, name, metav1.GetOptions{})
}

// ensureFinalizer adds m.finalizerName to the named ProviderConfig if absent,
// retrying on optimistic concurrency conflicts (HTTP 409) with a fresh Get so
// concurrent controllers' finalizers are preserved. It returns the latest server
// object and whether this call added the finalizer. A terminating ProviderConfig
// is returned unchanged, because the API server rejects new finalizers on it;
// the caller must check its DeletionTimestamp.
func (m *manager) ensureFinalizer(ctx context.Context, logger klog.Logger, name string) (*unstructured.Unstructured, bool, error) {
	var updatedPC *unstructured.Unstructured
	var added bool
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		latestPC, err := m.getProviderConfig(ctx, name)
		if err != nil {
			return err
		}
		finalizers := latestPC.GetFinalizers()
		if !latestPC.GetDeletionTimestamp().IsZero() || slices.Contains(finalizers, m.finalizerName) {
			updatedPC = latestPC
			return nil
		}
		latestPC.SetFinalizers(append(finalizers, m.finalizerName))
		logger.V(2).Info("Adding finalizer to ProviderConfig", "finalizerKey", m.finalizerName, "providerConfig", name)
		updated, err := m.client.Resource(providerConfigGVR).Update(ctx, latestPC, metav1.UpdateOptions{})
		if err != nil {
			return err
		}
		added = true
		if updated != nil {
			updatedPC = updated
		} else {
			updatedPC = latestPC
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return updatedPC, added, nil
}

// removeFinalizer removes m.finalizerName from the named ProviderConfig if present,
// retrying on optimistic concurrency conflicts (HTTP 409) with a fresh Get so
// concurrent controllers' finalizers are preserved. Missing objects are treated
// as already cleaned up; the first result reports whether the ProviderConfig was
// not found.
func (m *manager) removeFinalizer(ctx context.Context, logger klog.Logger, name string) (bool, error) {
	var notFound bool
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		notFound = false
		if err := ctx.Err(); err != nil {
			return err
		}
		latestPC, err := m.getProviderConfig(ctx, name)
		if err != nil {
			if apierrors.IsNotFound(err) {
				notFound = true
				return nil
			}
			return err
		}

		finalizers := latestPC.GetFinalizers()
		if !slices.Contains(finalizers, m.finalizerName) {
			return nil
		}
		latestPC.SetFinalizers(slices.DeleteFunc(finalizers, func(f string) bool { return f == m.finalizerName }))
		logger.V(2).Info("Deleting finalizer from ProviderConfig", "finalizerKey", m.finalizerName, "providerConfig", name)
		_, err = m.client.Resource(providerConfigGVR).Update(ctx, latestPC, metav1.UpdateOptions{})
		if apierrors.IsNotFound(err) {
			notFound = true
			return nil
		}
		return err
	})
	return notFound, err
}

// rollbackFinalizerOnStartFailure removes the finalizer after a start failure
// so that ProviderConfig deletion is not blocked.
func (m *manager) rollbackFinalizerOnStartFailure(ctx context.Context, logger klog.Logger, pc *unstructured.Unstructured, cause error) {
	notFound, err := m.removeFinalizer(ctx, logger, pc.GetName())
	if err != nil {
		logger.Error(err, "failed to clean up finalizer after start failure", "originalError", cause)
		return
	}
	if notFound {
		logger.Info("ProviderConfig not found; skipping finalizer removal", "finalizer", m.finalizerName)
	}
}

// providerConfigLogger returns the logger for per-ProviderConfig log lines,
// tagged with the ProviderConfig name.
func providerConfigLogger(pc *unstructured.Unstructured) klog.Logger {
	return klog.Background().WithValues("providerConfigName", pc.GetName())
}

// StartControllersForProviderConfig ensures finalizers are present and starts
// the controllers associated with the given ProviderConfig. The call is
// idempotent: repeated calls for the same ProviderConfig will only start
// controllers once.
func (m *manager) StartControllersForProviderConfig(ctx context.Context, pc *unstructured.Unstructured) error {
	if pc.GroupVersionKind() != providerConfigGVK {
		return fmt.Errorf("expected object of kind %s, but got %s", providerConfigGVK, pc.GroupVersionKind())
	}
	logger := providerConfigLogger(pc)
	if !pc.GetDeletionTimestamp().IsZero() {
		logger.V(3).Info("ProviderConfig is terminating; skipping start")
		return nil
	}

	pcKey := providerConfigKey(pc)
	tenantUID, _ := extractTenantUID(pc)

	m.deletingMu.Lock()
	m.tenantUIDs[pcKey] = tenantUID
	if state, exists := m.deleting[pcKey]; exists {
		state.cancel()
		delete(m.deleting, pcKey)
	}
	m.deletingMu.Unlock()

	cs, existed := m.controllers.GetOrCreate(pcKey)
	if cs.stopCh != nil {
		if !slices.Contains(pc.GetFinalizers(), m.finalizerName) {
			updatedPC, added, err := m.ensureFinalizer(ctx, logger, pc.GetName())
			if err != nil {
				m.setControllerRunningMetric(tenantUID, 0)
				return fmt.Errorf("failed to ensure finalizer %s for provider config %s: %w", m.finalizerName, pcKey, err)
			}
			if !updatedPC.GetDeletionTimestamp().IsZero() {
				logger.Info("ProviderConfig started terminating; skipping finalizer restore")
				return nil
			}
			if added {
				logger.Info("Re-added missing finalizer for running provider config", "finalizer", m.finalizerName)
			}
		}
		m.setControllerRunningMetric(tenantUID, 1)
		logger.Info("Controllers for provider config already exist, skipping start")
		return nil
	}

	logger.Info("Starting controllers for provider config")

	startPC := pc
	addedFinalizer := false
	if !slices.Contains(pc.GetFinalizers(), m.finalizerName) {
		updatedPC, added, err := m.ensureFinalizer(ctx, logger, pc.GetName())
		if err != nil {
			if !existed {
				m.controllers.Delete(pcKey)
			}
			m.setControllerRunningMetric(tenantUID, 0)
			return fmt.Errorf("failed to ensure finalizer %s for provider config %s: %w", m.finalizerName, pcKey, err)
		}
		if !updatedPC.GetDeletionTimestamp().IsZero() {
			// Deletion started after the cached pc was read. The stop path
			// handles the terminating object.
			if !existed {
				m.controllers.Delete(pcKey)
			}
			logger.Info("ProviderConfig started terminating; skipping start")
			return nil
		}
		startPC = updatedPC
		addedFinalizer = added
	}

	controllerStopCh, err := m.controllerStarter.StartController(startPC)
	if err == nil && controllerStopCh == nil {
		err = fmt.Errorf("controller starter returned nil channel")
	}
	if err != nil {
		if !existed {
			m.controllers.Delete(pcKey)
		}
		if addedFinalizer {
			m.rollbackFinalizerOnStartFailure(ctx, logger, startPC, err)
		}
		m.setControllerRunningMetric(tenantUID, 0)
		return fmt.Errorf("failed to start controller for provider config %s: %w", pcKey, err)
	}

	cs.stopCh = controllerStopCh
	m.setControllerRunningMetric(tenantUID, 1)

	logger.Info("Started controllers for provider config")
	return nil
}

// StopControllersForProviderConfig stops the controllers for the given ProviderConfig
// and removes the associated finalizer. Finalizer removal is attempted even if no
// controller mapping exists, ensuring deletion can proceed after process restarts
// or when controllers were previously stopped.
func (m *manager) StopControllersForProviderConfig(ctx context.Context, pc *unstructured.Unstructured) error {
	if pc.GroupVersionKind() != providerConfigGVK {
		return fmt.Errorf("expected object of kind %s, but got %s", providerConfigGVK, pc.GroupVersionKind())
	}
	pcKey := providerConfigKey(pc)
	logger := providerConfigLogger(pc)
	tenantUID, fellBack := extractTenantUID(pc)
	if fellBack {
		logger.Info("tenant UID from Spec.PrincipalInfo.ID is empty, fallback to pc.Name")
	}

	m.deletingMu.Lock()
	m.tenantUIDs[pcKey] = tenantUID
	if _, exists := m.deleting[pcKey]; !exists {
		timerCtx, cancel := context.WithCancel(context.Background())
		m.deleting[pcKey] = &deletingTenantState{
			tenantUID: tenantUID,
			cancel:    cancel,
		}
		go func(key string, tctx context.Context) {
			select {
			case <-tctx.Done():
				return
			case <-time.After(24 * time.Hour):
				logger.Info("forcing cleanup for tenant after 24 hours of inactivity", "key", key)
				m.ForceCleanupTenant(key)
			}
		}(pcKey, timerCtx)
	}
	m.deletingMu.Unlock()

	if cs, exists := m.controllers.Get(pcKey); exists {
		m.controllers.Delete(pcKey)
		if cs.stopCh != nil {
			close(cs.stopCh)
			logger.Info("Signaled controller stop")
		} else {
			logger.Info("Controllers for provider config already stopped")
		}
	} else {
		logger.Info("Controllers for provider config do not exist")
	}

	notFound, err := m.removeFinalizer(ctx, logger, pc.GetName())
	if err != nil {
		return fmt.Errorf("failed to delete finalizer %s for provider config %s: %w", m.finalizerName, pcKey, err)
	}
	if notFound {
		logger.Info("ProviderConfig not found while stopping controllers; skipping finalizer removal")
		return nil
	}
	logger.Info("Stopped controllers for provider config")
	return nil
}

// ForceCleanupTenant forces cleanup of tenant metrics and cancels the deleting timer.
func (m *manager) ForceCleanupTenant(pcKey string) {
	m.deletingMu.Lock()
	var tenantUID string
	if state, exists := m.deleting[pcKey]; exists {
		state.cancel()
		tenantUID = state.tenantUID
		delete(m.deleting, pcKey)
	} else if uid, exists := m.tenantUIDs[pcKey]; exists {
		tenantUID = uid
	} else {
		// Fallback to pcKey as tenantUID if not in the deleting map.
		tenantUID = pcKey
	}
	delete(m.tenantUIDs, pcKey)
	m.deletingMu.Unlock()

	if tenantUID != "" {
		mtmetrics.CleanupTenant(tenantUID)
	}
}
