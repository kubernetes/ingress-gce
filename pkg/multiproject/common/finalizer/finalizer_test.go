package finalizer

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
	providerconfigv1 "k8s.io/ingress-gce/pkg/apis/providerconfig/v1"
	providerconfigfake "k8s.io/ingress-gce/pkg/providerconfig/client/clientset/versioned/fake"
	"k8s.io/klog/v2/ktesting"
)

func TestEnsureProviderConfigNEGCleanupFinalizer(t *testing.T) {
	testCases := []struct {
		desc                     string
		pc                       *providerconfigv1.ProviderConfig
		expectedFinalizerPresent bool
	}{
		{
			desc: "Finalizer not present, should add it",
			pc: &providerconfigv1.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-cs-add-finalizer",
					Finalizers: []string{},
				},
			},
			expectedFinalizerPresent: true,
		},
		{
			desc: "Finalizer already present, should remain",
			pc: &providerconfigv1.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cs-finalizer-present",
					Finalizers: []string{
						ProviderConfigNEGCleanupFinalizer,
					},
				},
			},
			expectedFinalizerPresent: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			pcClient := providerconfigfake.NewSimpleClientset()
			pcInterface := pcClient.CloudV1().ProviderConfigs()

			// Create the initial ProviderConfig object
			_, err := pcInterface.Create(context.TODO(), tc.pc, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Failed to create ProviderConfig: %v", err)
			}

			logger, _ := ktesting.NewTestContext(t)

			err = EnsureProviderConfigNEGCleanupFinalizer(tc.pc, pcClient, logger)
			if err != nil {
				t.Fatalf("EnsureProviderConfigNEGCleanupFinalizer returned error: %v", err)
			}

			// Retrieve the updated ProviderConfig
			updatePC, err := pcInterface.Get(context.TODO(), tc.pc.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Failed to get updated ProviderConfig: %v", err)
			}

			// Check if the finalizer is present as expected
			hasFinalizer := slices.Contains(updatePC.Finalizers, ProviderConfigNEGCleanupFinalizer)
			if hasFinalizer != tc.expectedFinalizerPresent {
				t.Errorf("Finalizer presence mismatch: expected %v, got %v", tc.expectedFinalizerPresent, hasFinalizer)
			}
		})
	}
}

func TestDeleteProviderConfigNEGCleanupFinalizer(t *testing.T) {
	testCases := []struct {
		desc                     string
		pc                       *providerconfigv1.ProviderConfig
		expectedFinalizerPresent bool
	}{
		{
			desc: "Finalizer present, should be removed",
			pc: &providerconfigv1.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-cs-remove-finalizer",
					Finalizers: []string{
						ProviderConfigNEGCleanupFinalizer,
					},
				},
			},
			expectedFinalizerPresent: false,
		},
		{
			desc: "Finalizer not present, remains absent",
			pc: &providerconfigv1.ProviderConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-cs-finalizer-not-present",
					Finalizers: []string{},
				},
			},
			expectedFinalizerPresent: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			pcClient := providerconfigfake.NewSimpleClientset()
			pcInterface := pcClient.CloudV1().ProviderConfigs()

			// Create the initial ProviderConfig object
			_, err := pcInterface.Create(context.TODO(), tc.pc, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("Failed to create ProviderConfig: %v", err)
			}

			logger, _ := ktesting.NewTestContext(t)

			err = DeleteProviderConfigNEGCleanupFinalizer(tc.pc, pcClient, logger)
			if err != nil {
				t.Fatalf("DeleteProviderConfigNEGCleanupFinalizer returned error: %v", err)
			}

			// Retrieve the updated ProviderConfig
			updatedPC, err := pcInterface.Get(context.TODO(), tc.pc.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Failed to get updated ProviderConfig: %v", err)
			}

			// Check if the finalizer is present as expected
			hasFinalizer := slices.Contains(updatedPC.Finalizers, ProviderConfigNEGCleanupFinalizer)
			if hasFinalizer != tc.expectedFinalizerPresent {
				t.Errorf("Finalizer presence mismatch: expected %v, got %v", tc.expectedFinalizerPresent, hasFinalizer)
			}
		})
	}
}

var providerConfigGVR = schema.GroupVersionResource{
	Group:    "cloud.gke.io",
	Version:  "v1",
	Resource: "providerconfigs",
}

func assertFinalizersMergePatch(t *testing.T, action k8stesting.Action, wantRV string) {
	t.Helper()
	patchAction, ok := action.(k8stesting.PatchAction)
	if !ok {
		t.Fatalf("expected PatchAction, got %T", action)
	}
	if patchAction.GetPatchType() != types.MergePatchType {
		t.Errorf("patch type = %q, want %q", patchAction.GetPatchType(), types.MergePatchType)
	}
	var payload map[string]any
	if err := json.Unmarshal(patchAction.GetPatch(), &payload); err != nil {
		t.Fatalf("unmarshal patch payload: %v", err)
	}
	if _, hasSpec := payload["spec"]; hasSpec {
		t.Errorf("patch payload must not contain spec, got %s", string(patchAction.GetPatch()))
	}
	if len(payload) != 1 {
		t.Errorf("patch payload top-level keys = %v, want only metadata", payload)
	}
	metaMap, ok := payload["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("patch payload missing metadata object: %s", string(patchAction.GetPatch()))
	}
	if gotRV, _ := metaMap["resourceVersion"].(string); gotRV != wantRV {
		t.Errorf("patch metadata.resourceVersion = %q, want %q", gotRV, wantRV)
	}
	if _, hasFinalizers := metaMap["finalizers"]; !hasFinalizers {
		t.Errorf("patch metadata missing finalizers key: %s", string(patchAction.GetPatch()))
	}
	if len(metaMap) != 2 {
		t.Errorf("patch metadata keys = %v, want only resourceVersion and finalizers", metaMap)
	}
}

func TestEnsureProviderConfigFinalizerPreservesConcurrentFinalizers(t *testing.T) {
	const (
		pcName       = "test-pc-concurrent-add"
		ccmFinalizer = "multiproject.networking.gke.io/ccm-cleanup"
		dnsFinalizer = "multiproject.networking.gke.io/clouddns-cleanup"
	)

	// Server already has ccmFinalizer while the caller still holds a stale copy with none.
	stalePC := &providerconfigv1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pcName,
			ResourceVersion: "0",
		},
	}
	serverPC := stalePC.DeepCopy()
	serverPC.ResourceVersion = "1"
	serverPC.Finalizers = []string{ccmFinalizer}

	pcClient := providerconfigfake.NewSimpleClientset(serverPC)
	var patchCalls int
	pcClient.PrependReactor("patch", "providerconfigs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patchCalls++
		if patchCalls == 1 {
			assertFinalizersMergePatch(t, action, "1")
			// Simulate clouddns writing concurrently before the first patch lands.
			obj, err := pcClient.Tracker().Get(providerConfigGVR, "", pcName)
			if err != nil {
				return true, nil, err
			}
			latest := obj.(*providerconfigv1.ProviderConfig).DeepCopy()
			latest.ResourceVersion = "2"
			latest.Finalizers = append(latest.Finalizers, dnsFinalizer)
			if err := pcClient.Tracker().Update(providerConfigGVR, latest, ""); err != nil {
				return true, nil, err
			}
			return true, nil, apierrors.NewConflict(providerconfigv1.Resource("providerconfigs"), pcName, nil)
		}
		assertFinalizersMergePatch(t, action, "2")
		return false, nil, nil
	})

	logger, _ := ktesting.NewTestContext(t)
	if err := EnsureProviderConfigNEGCleanupFinalizer(stalePC, pcClient, logger); err != nil {
		t.Fatalf("EnsureProviderConfigNEGCleanupFinalizer() = %v, want nil", err)
	}
	if patchCalls != 2 {
		t.Errorf("patchCalls = %d, want 2", patchCalls)
	}
	for _, action := range pcClient.Actions() {
		if action.GetVerb() == "update" {
			t.Errorf("unexpected update action: %#v", action)
		}
	}
	if len(stalePC.Finalizers) != 0 {
		t.Errorf("caller ProviderConfig was mutated: got finalizers %v, want empty", stalePC.Finalizers)
	}

	gotPC, err := pcClient.CloudV1().ProviderConfigs().Get(context.Background(), pcName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(%q) failed: %v", pcName, err)
	}
	want := []string{ccmFinalizer, dnsFinalizer, ProviderConfigNEGCleanupFinalizer}
	if diff := cmp.Diff(want, gotPC.Finalizers); diff != "" {
		t.Errorf("finalizers mismatch (-want +got):\n%s", diff)
	}
}

func TestEnsureProviderConfigFinalizerSkipsUpdateWhenAlreadyOnServer(t *testing.T) {
	const pcName = "test-pc-stale-present"
	stalePC := &providerconfigv1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: pcName},
	}
	serverPC := stalePC.DeepCopy()
	serverPC.Finalizers = []string{ProviderConfigNEGCleanupFinalizer}

	pcClient := providerconfigfake.NewSimpleClientset(serverPC)
	logger, _ := ktesting.NewTestContext(t)
	if err := EnsureProviderConfigNEGCleanupFinalizer(stalePC, pcClient, logger); err != nil {
		t.Fatalf("EnsureProviderConfigNEGCleanupFinalizer() = %v, want nil", err)
	}
	for _, action := range pcClient.Actions() {
		if action.GetVerb() == "update" || action.GetVerb() == "patch" {
			t.Errorf("unexpected %s action when finalizer already exists on server", action.GetVerb())
		}
	}
}

func TestDeleteProviderConfigFinalizerPreservesConcurrentFinalizers(t *testing.T) {
	const (
		pcName       = "test-pc-concurrent-delete"
		ccmFinalizer = "multiproject.networking.gke.io/ccm-cleanup"
		dnsFinalizer = "multiproject.networking.gke.io/clouddns-cleanup"
	)

	stalePC := &providerconfigv1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pcName,
			ResourceVersion: "0",
			Finalizers:      []string{ProviderConfigNEGCleanupFinalizer},
		},
	}
	serverPC := stalePC.DeepCopy()
	serverPC.ResourceVersion = "1"
	serverPC.Finalizers = []string{ccmFinalizer, ProviderConfigNEGCleanupFinalizer}

	pcClient := providerconfigfake.NewSimpleClientset(serverPC)
	var patchCalls int
	pcClient.PrependReactor("patch", "providerconfigs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patchCalls++
		if patchCalls == 1 {
			assertFinalizersMergePatch(t, action, "1")
			obj, err := pcClient.Tracker().Get(providerConfigGVR, "", pcName)
			if err != nil {
				return true, nil, err
			}
			latest := obj.(*providerconfigv1.ProviderConfig).DeepCopy()
			latest.ResourceVersion = "2"
			latest.Finalizers = append(latest.Finalizers, dnsFinalizer)
			if err := pcClient.Tracker().Update(providerConfigGVR, latest, ""); err != nil {
				return true, nil, err
			}
			return true, nil, apierrors.NewConflict(providerconfigv1.Resource("providerconfigs"), pcName, nil)
		}
		assertFinalizersMergePatch(t, action, "2")
		return false, nil, nil
	})

	logger, _ := ktesting.NewTestContext(t)
	if err := DeleteProviderConfigNEGCleanupFinalizer(stalePC, pcClient, logger); err != nil {
		t.Fatalf("DeleteProviderConfigNEGCleanupFinalizer() = %v, want nil", err)
	}
	if patchCalls != 2 {
		t.Errorf("patchCalls = %d, want 2", patchCalls)
	}
	for _, action := range pcClient.Actions() {
		if action.GetVerb() == "update" {
			t.Errorf("unexpected update action: %#v", action)
		}
	}

	gotPC, err := pcClient.CloudV1().ProviderConfigs().Get(context.Background(), pcName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(%q) failed: %v", pcName, err)
	}
	want := []string{ccmFinalizer, dnsFinalizer}
	if diff := cmp.Diff(want, gotPC.Finalizers); diff != "" {
		t.Errorf("finalizers mismatch (-want +got):\n%s", diff)
	}
}

func TestDeleteProviderConfigFinalizerClearsLastFinalizer(t *testing.T) {
	const pcName = "test-pc-last-finalizer"
	serverPC := &providerconfigv1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:            pcName,
			ResourceVersion: "7",
			Finalizers:      []string{ProviderConfigNEGCleanupFinalizer},
		},
	}

	pcClient := providerconfigfake.NewSimpleClientset(serverPC)
	var patchCalls int
	pcClient.PrependReactor("patch", "providerconfigs", func(action k8stesting.Action) (bool, runtime.Object, error) {
		patchCalls++
		assertFinalizersMergePatch(t, action, "7")
		return false, nil, nil
	})

	logger, _ := ktesting.NewTestContext(t)
	if err := DeleteProviderConfigNEGCleanupFinalizer(serverPC, pcClient, logger); err != nil {
		t.Fatalf("DeleteProviderConfigNEGCleanupFinalizer() = %v, want nil", err)
	}
	if patchCalls != 1 {
		t.Errorf("patchCalls = %d, want 1", patchCalls)
	}

	gotPC, err := pcClient.CloudV1().ProviderConfigs().Get(context.Background(), pcName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(%q) failed: %v", pcName, err)
	}
	if len(gotPC.Finalizers) != 0 {
		t.Errorf("got finalizers %v, want empty", gotPC.Finalizers)
	}
}

func TestDeleteProviderConfigFinalizerIgnoresNotFound(t *testing.T) {
	pc := &providerconfigv1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "missing-pc",
			Finalizers: []string{ProviderConfigNEGCleanupFinalizer},
		},
	}
	pcClient := providerconfigfake.NewSimpleClientset()
	logger, _ := ktesting.NewTestContext(t)
	if err := DeleteProviderConfigNEGCleanupFinalizer(pc, pcClient, logger); err != nil {
		t.Fatalf("DeleteProviderConfigNEGCleanupFinalizer() = %v, want nil", err)
	}
}

func TestEnsureProviderConfigFinalizerSkipsTerminatingOnServer(t *testing.T) {
	const (
		pcName       = "test-pc-terminating"
		ccmFinalizer = "multiproject.networking.gke.io/ccm-cleanup"
	)
	stalePC := &providerconfigv1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{Name: pcName},
	}
	now := metav1.Now()
	serverPC := stalePC.DeepCopy()
	serverPC.Finalizers = []string{ccmFinalizer}
	serverPC.DeletionTimestamp = &now

	pcClient := providerconfigfake.NewSimpleClientset(serverPC)
	logger, _ := ktesting.NewTestContext(t)
	gotPC, added, err := EnsureProviderConfigFinalizer(stalePC, ProviderConfigNEGCleanupFinalizer, pcClient, logger)
	if err != nil {
		t.Fatalf("EnsureProviderConfigFinalizer() = %v, want nil", err)
	}
	if added {
		t.Errorf("added = true, want false for terminating ProviderConfig")
	}
	if gotPC.DeletionTimestamp.IsZero() {
		t.Errorf("returned ProviderConfig DeletionTimestamp is zero, want non-zero")
	}
	for _, action := range pcClient.Actions() {
		if action.GetVerb() == "update" || action.GetVerb() == "patch" {
			t.Errorf("unexpected %s action on terminating ProviderConfig", action.GetVerb())
		}
	}
	storedPC, err := pcClient.CloudV1().ProviderConfigs().Get(context.Background(), pcName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get(%q) failed: %v", pcName, err)
	}
	if diff := cmp.Diff([]string{ccmFinalizer}, storedPC.Finalizers); diff != "" {
		t.Errorf("finalizers mismatch (-want +got):\n%s", diff)
	}
}
