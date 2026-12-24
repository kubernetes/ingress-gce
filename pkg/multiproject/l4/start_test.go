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
	"strings"
	"testing"
	"time"

	providerconfigcr "github.com/GoogleCloudPlatform/gke-enterprise-mt/pkg/providerconfigcr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ingctx "k8s.io/ingress-gce/pkg/context"
	"k8s.io/ingress-gce/pkg/flags"
	"k8s.io/ingress-gce/pkg/recorders"
	"k8s.io/ingress-gce/pkg/test"
	"k8s.io/ingress-gce/pkg/utils/namer"
	"k8s.io/klog/v2"
)

func TestMakeLeaderElectionConfig(t *testing.T) {
	origNS := flags.F.LeaderElection.LockObjectNamespace
	origLease := flags.F.LeaderElection.LeaseDuration
	origRenew := flags.F.LeaderElection.RenewDeadline
	origRetry := flags.F.LeaderElection.RetryPeriod
	t.Cleanup(func() {
		flags.F.LeaderElection.LockObjectNamespace = origNS
		flags.F.LeaderElection.LeaseDuration = origLease
		flags.F.LeaderElection.RenewDeadline = origRenew
		flags.F.LeaderElection.RetryPeriod = origRetry
	})
	flags.F.LeaderElection.LockObjectNamespace = "kube-system"
	flags.F.LeaderElection.LeaseDuration = metav1.Duration{Duration: 15 * time.Second}
	flags.F.LeaderElection.RenewDeadline = metav1.Duration{Duration: 10 * time.Second}
	flags.F.LeaderElection.RetryPeriod = metav1.Duration{Duration: 2 * time.Second}

	kubeClient := fake.NewSimpleClientset()
	cfg := StartConfig{
		LeaderElectKubeClient: kubeClient,
		Hostname:              "l4-host",
		EventRecorderClient:   kubeClient,
		Logger:                klog.TODO(),
	}

	rm := recorders.NewManager(kubeClient, klog.TODO())
	lec, err := makeLeaderElectionConfig(cfg, rm, klog.TODO())
	if err != nil {
		t.Fatalf("makeLeaderElectionConfig() returned unexpected error: %v", err)
	}
	if !lec.ReleaseOnCancel {
		t.Errorf("ReleaseOnCancel = false, want true")
	}
	if !strings.HasPrefix(lec.Lock.Identity(), "l4-host_") {
		t.Errorf("Lock.Identity() = %q, want prefix %q", lec.Lock.Identity(), "l4-host_")
	}
	if !strings.Contains(lec.Lock.Describe(), L4LeaderElectionLockName) {
		t.Errorf("Lock.Describe() = %q, want to contain %q", lec.Lock.Describe(), L4LeaderElectionLockName)
	}
	if lec.Callbacks.OnStartedLeading == nil || lec.Callbacks.OnStoppedLeading == nil {
		t.Errorf("expected OnStartedLeading and OnStoppedLeading callbacks to be set")
	}
}

func TestStart_AddsFinalizerAndExitsCleanlyOnStop(t *testing.T) {
	origKey := flags.F.ProviderConfigNameLabelKey
	flags.F.ProviderConfigNameLabelKey = "tenancy.gke.io/provider-config"
	t.Cleanup(func() { flags.F.ProviderConfigNameLabelKey = origKey })

	kubeClient := fake.NewSimpleClientset()
	test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), "services", &corev1.Service{ObjectMeta: test.DefaultBookmarkObjectMeta})
	test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), "nodes", &corev1.Node{ObjectMeta: test.DefaultBookmarkObjectMeta})

	scheme := runtime.NewScheme()
	pcGVR := providerconfigcr.ProviderConfigGVR
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{
		pcGVR: "ProviderConfigList",
	})
	bookmarkPC := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "cloud.gke.io/v1",
			"kind":       "ProviderConfig",
			"metadata": map[string]interface{}{
				"resourceVersion": "1",
				"annotations": map[string]interface{}{
					metav1.InitialEventsAnnotationKey: "true",
				},
			},
		},
	}
	test.PrependBookmarkReactor(&dynamicClient.Fake, dynamicClient.Tracker(), pcGVR.Resource, bookmarkPC)

	// Seed a ProviderConfig CR so framework.Controller reconciles it and adds the L4 finalizer.
	pcObj := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "cloud.gke.io/v1",
			"kind":       "ProviderConfig",
			"metadata": map[string]interface{}{
				"name": "t1-tenant",
				"labels": map[string]interface{}{
					namer.AccessLevelLabel: "tenant",
				},
			},
			"spec": map[string]interface{}{
				"projectID":     "tenant-proj",
				"projectNumber": int64(12345),
				"principalInfo": map[string]interface{}{
					"id": "tenant-uid-1",
				},
			},
		},
	}
	if _, err := dynamicClient.Resource(pcGVR).Create(context.Background(), pcObj, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create ProviderConfig: %v", err)
	}

	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		Start(StartConfig{
			KubeClient:          kubeClient,
			EventRecorderClient: kubeClient,
			KubeSystemUID:       types.UID("cluster-uid"),
			DynamicClient:       dynamicClient,
			GCECreator:          &fakeGCECreator{cloud: newTestCloud("projects/tenant-proj/regions/us-central1/subnetworks/default")},
			RootNamer:           namer.NewNamer("cluster-uid", "fw", klog.TODO()),
			CtxConfig:           ingctx.ControllerContextConfig{},
			Logger:              klog.TODO(),
		}, stopCh)
	}()

	// Wait until the framework adds ProviderConfigL4CleanupFinalizer to the ProviderConfig.
	deadline := time.Now().Add(5 * time.Second)
	hasFinalizer := false
	for time.Now().Before(deadline) {
		got, err := dynamicClient.Resource(pcGVR).Get(context.Background(), "t1-tenant", metav1.GetOptions{})
		if err == nil {
			for _, f := range got.GetFinalizers() {
				if f == ProviderConfigL4CleanupFinalizer {
					hasFinalizer = true
					break
				}
			}
		}
		if hasFinalizer {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !hasFinalizer {
		close(stopCh)
		<-done
		t.Fatalf("ProviderConfig %q did not receive finalizer %q", "t1-tenant", ProviderConfigL4CleanupFinalizer)
	}

	// Closing stopCh should shut down Start cleanly.
	close(stopCh)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("Start() did not exit after stopCh closed")
	}
}
