package finalizer

import (
	"context"
	"encoding/json"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	providerconfig "k8s.io/ingress-gce/pkg/apis/providerconfig/v1"
	providerconfigclient "k8s.io/ingress-gce/pkg/providerconfig/client/clientset/versioned"
	"k8s.io/ingress-gce/pkg/utils/slice"
	"k8s.io/klog/v2"
)

const (
	ProviderConfigNEGCleanupFinalizer = "multiproject.networking.gke.io/neg-cleanup"
)

func EnsureProviderConfigNEGCleanupFinalizer(cs *providerconfig.ProviderConfig, csClient providerconfigclient.Interface, logger klog.Logger) error {
	_, _, err := EnsureProviderConfigFinalizer(cs, ProviderConfigNEGCleanupFinalizer, csClient, logger)
	return err
}

func DeleteProviderConfigNEGCleanupFinalizer(cs *providerconfig.ProviderConfig, csClient providerconfigclient.Interface, logger klog.Logger) error {
	return DeleteProviderConfigFinalizer(cs, ProviderConfigNEGCleanupFinalizer, csClient, logger)
}

func marshalFinalizersMergePatch(resourceVersion string, finalizers []string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"metadata": map[string]any{
			"resourceVersion": resourceVersion,
			"finalizers":      finalizers,
		},
	})
}

// EnsureProviderConfigFinalizer ensures a finalizer with the given name is present
// on the ProviderConfig using a resourceVersion-guarded JSON merge patch under
// retry.RetryOnConflict so finalizers managed by sibling controllers are preserved
// without touching spec. It returns the latest ProviderConfig and whether this call
// added the finalizer. A terminating ProviderConfig is returned unchanged because
// the API server rejects new finalizers on deleting objects; callers must check
// DeletionTimestamp.
func EnsureProviderConfigFinalizer(pc *providerconfig.ProviderConfig, key string, csClient providerconfigclient.Interface, logger klog.Logger) (*providerconfig.ProviderConfig, bool, error) {
	if HasGivenFinalizer(pc.ObjectMeta, key) {
		return pc, false, nil
	}

	var updatedPC *providerconfig.ProviderConfig
	var added bool
	pcClient := csClient.CloudV1().ProviderConfigs()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latestPC, err := pcClient.Get(context.Background(), pc.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if !latestPC.DeletionTimestamp.IsZero() || HasGivenFinalizer(latestPC.ObjectMeta, key) {
			updatedPC = latestPC
			return nil
		}

		finalizers := append(slices.Clone(latestPC.Finalizers), key)
		patchBytes, err := marshalFinalizersMergePatch(latestPC.ResourceVersion, finalizers)
		if err != nil {
			return err
		}
		logger.V(2).Info("Adding finalizer to ProviderConfig", "finalizerKey", key, "providerConfig", pc.Name)
		updated, err := pcClient.Patch(context.Background(), pc.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{})
		if err != nil {
			return err
		}
		added = true
		if updated != nil {
			updatedPC = updated
		} else {
			fallback := latestPC.DeepCopy()
			fallback.Finalizers = finalizers
			updatedPC = fallback
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return updatedPC, added, nil
}

// DeleteProviderConfigFinalizer removes a finalizer with the given name from the
// ProviderConfig using a resourceVersion-guarded JSON merge patch under
// retry.RetryOnConflict so finalizers managed by sibling controllers are preserved
// without touching spec. Missing objects are treated as already cleaned up.
func DeleteProviderConfigFinalizer(pc *providerconfig.ProviderConfig, key string, csClient providerconfigclient.Interface, logger klog.Logger) error {
	pcClient := csClient.CloudV1().ProviderConfigs()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latestPC, err := pcClient.Get(context.Background(), pc.Name, metav1.GetOptions{})
		if err != nil {
			if apierrors.IsNotFound(err) {
				logger.V(2).Info("ProviderConfig not found; skipping finalizer removal", "finalizerKey", key, "providerConfig", pc.Name)
				return nil
			}
			return err
		}
		if !HasGivenFinalizer(latestPC.ObjectMeta, key) {
			return nil
		}

		finalizers := slice.RemoveString(latestPC.Finalizers, key, nil)
		patchBytes, err := marshalFinalizersMergePatch(latestPC.ResourceVersion, finalizers)
		if err != nil {
			return err
		}
		logger.V(2).Info("Deleting finalizer from ProviderConfig", "finalizerKey", key, "providerConfig", pc.Name)
		_, err = pcClient.Patch(context.Background(), pc.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{})
		if apierrors.IsNotFound(err) {
			logger.V(2).Info("ProviderConfig not found while removing finalizer; skipping", "finalizerKey", key, "providerConfig", pc.Name)
			return nil
		}
		return err
	})
}

// HasGivenFinalizer is true if the passed in meta has the specified finalizer.
func HasGivenFinalizer(m metav1.ObjectMeta, key string) bool {
	return slices.Contains(m.Finalizers, key)
}
