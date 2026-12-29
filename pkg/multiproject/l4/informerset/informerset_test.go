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
	"context"
	"sync/atomic"
	"testing"
	"time"

	networkv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/network/v1"
	nodetopologyv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/nodetopology/v1"
	networkfake "github.com/GoogleCloudPlatform/gke-networking-api/client/network/clientset/versioned/fake"
	nodetopologyfake "github.com/GoogleCloudPlatform/gke-networking-api/client/nodetopology/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	l4lbconfigv1 "k8s.io/ingress-gce/pkg/apis/l4lbconfig/v1"
	providerconfig "k8s.io/ingress-gce/pkg/apis/providerconfig/v1"
	svcnegv1beta1 "k8s.io/ingress-gce/pkg/apis/svcneg/v1beta1"
	"k8s.io/ingress-gce/pkg/flags"
	l4lbconfigfake "k8s.io/ingress-gce/pkg/l4lbconfig/client/clientset/versioned/fake"
	negtypes "k8s.io/ingress-gce/pkg/neg/types"
	svcnegfake "k8s.io/ingress-gce/pkg/svcneg/client/clientset/versioned/fake"
	"k8s.io/ingress-gce/pkg/test"
	"k8s.io/klog/v2"
)

func prependBookmarks(
	kubeClient *fake.Clientset,
	svcNegClient *svcnegfake.Clientset,
	l4LBConfigClient *l4lbconfigfake.Clientset,
) {
	if kubeClient != nil {
		test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), "services", &corev1.Service{ObjectMeta: test.DefaultBookmarkObjectMeta})
		test.PrependBookmarkReactor(&kubeClient.Fake, kubeClient.Tracker(), "nodes", &corev1.Node{ObjectMeta: test.DefaultBookmarkObjectMeta})
	}
	if svcNegClient != nil {
		test.PrependBookmarkReactor(&svcNegClient.Fake, svcNegClient.Tracker(), "servicenetworkendpointgroups", &svcnegv1beta1.ServiceNetworkEndpointGroup{ObjectMeta: test.DefaultBookmarkObjectMeta})
	}
	if l4LBConfigClient != nil {
		test.PrependBookmarkReactor(&l4LBConfigClient.Fake, l4LBConfigClient.Tracker(), "l4lbconfigs", &l4lbconfigv1.L4LBConfig{ObjectMeta: test.DefaultBookmarkObjectMeta})
	}
}

func setTestLabelKey(t *testing.T) string {
	t.Helper()
	orig := flags.F.ProviderConfigNameLabelKey
	flags.F.ProviderConfigNameLabelKey = "tenancy.gke.io/provider-config"
	t.Cleanup(func() { flags.F.ProviderConfigNameLabelKey = orig })
	return flags.F.ProviderConfigNameLabelKey
}

func TestNewInformerSet(t *testing.T) {
	labelKey := setTestLabelKey(t)

	t.Run("all clients provided", func(t *testing.T) {
		infSet := NewInformerSet(
			fake.NewSimpleClientset(),
			svcnegfake.NewSimpleClientset(),
			networkfake.NewSimpleClientset(),
			nodetopologyfake.NewSimpleClientset(),
			l4lbconfigfake.NewSimpleClientset(),
			metav1.Duration{Duration: 0},
		)

		for name, inf := range map[string]cache.SharedIndexInformer{
			"Service":          infSet.Service,
			"Node":             infSet.Node,
			"SvcNeg":           infSet.SvcNeg,
			"Network":          infSet.Network,
			"GKENetworkParams": infSet.GKENetworkParams,
			"NodeTopology":     infSet.NodeTopology,
			"L4LBConfig":       infSet.L4LBConfig,
		} {
			if inf == nil {
				t.Fatalf("%s informer is nil, want non-nil", name)
			}
			if _, ok := inf.GetIndexer().GetIndexers()[labelKey]; !ok {
				t.Errorf("%s informer missing ProviderConfig label indexer %q", name, labelKey)
			}
		}

		if _, ok := infSet.SvcNeg.GetIndexer().GetIndexers()[negtypes.SvcNegServiceIndex]; !ok {
			t.Errorf("SvcNeg informer missing %q indexer", negtypes.SvcNegServiceIndex)
		}
	})

	t.Run("optional CRD clients nil", func(t *testing.T) {
		infSet := NewInformerSet(
			fake.NewSimpleClientset(),
			nil, nil, nil, nil,
			metav1.Duration{Duration: 0},
		)

		if infSet.Service == nil || infSet.Node == nil {
			t.Fatalf("core informers (Service, Node) must be non-nil")
		}
		if infSet.SvcNeg != nil || infSet.Network != nil || infSet.GKENetworkParams != nil ||
			infSet.NodeTopology != nil || infSet.L4LBConfig != nil {
			t.Errorf("expected optional CRD informers to be nil when clients are nil")
		}
	})
}

func TestInformerSetStart(t *testing.T) {
	setTestLabelKey(t)

	t.Run("starts, syncs, and is idempotent", func(t *testing.T) {
		kubeClient := fake.NewSimpleClientset()
		svcNegClient := svcnegfake.NewSimpleClientset()
		l4LBConfigClient := l4lbconfigfake.NewSimpleClientset()
		prependBookmarks(kubeClient, svcNegClient, l4LBConfigClient)

		infSet := NewInformerSet(
			kubeClient,
			svcNegClient,
			networkfake.NewSimpleClientset(),
			nodetopologyfake.NewSimpleClientset(),
			l4LBConfigClient,
			metav1.Duration{Duration: 0},
		)
		stopCh := make(chan struct{})
		defer close(stopCh)

		if err := infSet.Start(stopCh, klog.TODO()); err != nil {
			t.Fatalf("Start() returned unexpected error: %v", err)
		}
		if !infSet.CombinedHasSynced()() {
			t.Errorf("CombinedHasSynced() = false after Start()")
		}
		if err := infSet.Start(stopCh, klog.TODO()); err != nil {
			t.Fatalf("second Start() returned unexpected error: %v", err)
		}
	})

	t.Run("closed stopCh before start returns error", func(t *testing.T) {
		infSet := NewInformerSet(
			fake.NewSimpleClientset(),
			nil, nil, nil, nil,
			metav1.Duration{Duration: 0},
		)
		stopCh := make(chan struct{})
		close(stopCh)

		if err := infSet.Start(stopCh, klog.TODO()); err == nil {
			t.Fatalf("Start() with closed stopCh = nil, want error")
		}
	})
}

func TestFilterByProviderConfig_SupervisorVsTenantIsolation(t *testing.T) {
	labelKey := setTestLabelKey(t)

	const (
		supervisorPCName = "s1000"
		tenantAPCName    = "t2000-alpha"
		tenantBPCName    = "t3000-beta"
	)

	supervisorPC := &providerconfig.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:   supervisorPCName,
			Labels: map[string]string{accessLevelLabel: supervisorAccessLevel},
		},
	}
	tenantAPC := &providerconfig.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:   tenantAPCName,
			Labels: map[string]string{accessLevelLabel: "tenant"},
		},
	}

	infSet := NewInformerSet(
		fake.NewSimpleClientset(),
		svcnegfake.NewSimpleClientset(),
		networkfake.NewSimpleClientset(),
		nodetopologyfake.NewSimpleClientset(),
		l4lbconfigfake.NewSimpleClientset(),
		metav1.Duration{Duration: 0},
	)

	addToIndexer := func(inf cache.SharedIndexInformer, objs ...interface{}) {
		t.Helper()
		for _, obj := range objs {
			if err := inf.GetIndexer().Add(obj); err != nil {
				t.Fatalf("Add(%T) failed: %v", obj, err)
			}
		}
	}

	addToIndexer(infSet.Node,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-unlabeled"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-sup", Labels: map[string]string{labelKey: supervisorPCName}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{labelKey: tenantAPCName}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b", Labels: map[string]string{labelKey: tenantBPCName}}},
	)
	addToIndexer(infSet.Service,
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "svc-unlabeled"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "svc-sup", Labels: map[string]string{labelKey: supervisorPCName}}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "svc-a", Labels: map[string]string{labelKey: tenantAPCName}}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-b", Name: "svc-b", Labels: map[string]string{labelKey: tenantBPCName}}},
	)
	addToIndexer(infSet.SvcNeg,
		&svcnegv1beta1.ServiceNetworkEndpointGroup{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "neg-unlabeled"}},
		&svcnegv1beta1.ServiceNetworkEndpointGroup{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "neg-a", Labels: map[string]string{labelKey: tenantAPCName}}},
		&svcnegv1beta1.ServiceNetworkEndpointGroup{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-b", Name: "neg-b", Labels: map[string]string{labelKey: tenantBPCName}}},
	)
	addToIndexer(infSet.Network,
		&networkv1.Network{ObjectMeta: metav1.ObjectMeta{Name: "net-unlabeled"}},
		&networkv1.Network{ObjectMeta: metav1.ObjectMeta{Name: "net-a", Labels: map[string]string{labelKey: tenantAPCName}}},
	)
	addToIndexer(infSet.GKENetworkParams,
		&networkv1.GKENetworkParamSet{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
		&networkv1.GKENetworkParamSet{ObjectMeta: metav1.ObjectMeta{Name: "gnp-a", Labels: map[string]string{labelKey: tenantAPCName}}},
	)
	addToIndexer(infSet.NodeTopology,
		&nodetopologyv1.NodeTopology{ObjectMeta: metav1.ObjectMeta{Name: "default"}},
		&nodetopologyv1.NodeTopology{ObjectMeta: metav1.ObjectMeta{Name: "nt-a", Labels: map[string]string{labelKey: tenantAPCName}}},
	)
	addToIndexer(infSet.L4LBConfig,
		&l4lbconfigv1.L4LBConfig{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "cfg-unlabeled"}},
		&l4lbconfigv1.L4LBConfig{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-a", Name: "cfg-a", Labels: map[string]string{labelKey: tenantAPCName}}},
	)

	supFiltered := infSet.FilterByProviderConfig(supervisorPC)
	defer supFiltered.Cleanup()
	tenantAFiltered := infSet.FilterByProviderConfig(tenantAPC)
	defer tenantAFiltered.Cleanup()

	namesOf := func(objs []interface{}) map[string]bool {
		res := make(map[string]bool, len(objs))
		for _, obj := range objs {
			res[obj.(metav1.Object).GetName()] = true
		}
		return res
	}

	// Nodes: Supervisor sees unlabeled + supervisor-labeled; Tenant A sees only tenant A.
	supNodes := namesOf(supFiltered.Node.GetIndexer().List())
	if !supNodes["node-unlabeled"] || !supNodes["node-sup"] || supNodes["node-a"] || supNodes["node-b"] {
		t.Errorf("Supervisor Node list = %v, want {node-unlabeled, node-sup}", supNodes)
	}
	tenantANodes := namesOf(tenantAFiltered.Node.GetIndexer().List())
	if len(tenantANodes) != 1 || !tenantANodes["node-a"] {
		t.Errorf("Tenant A Node list = %v, want {node-a} only (no unlabeled or other tenant nodes)", tenantANodes)
	}

	// Services: both Supervisor and Tenant A have allowMissing=false.
	supSvcs := namesOf(supFiltered.Service.GetIndexer().List())
	if len(supSvcs) != 1 || !supSvcs["svc-sup"] {
		t.Errorf("Supervisor Service list = %v, want {svc-sup} only", supSvcs)
	}
	tenantASvcs := namesOf(tenantAFiltered.Service.GetIndexer().List())
	if len(tenantASvcs) != 1 || !tenantASvcs["svc-a"] {
		t.Errorf("Tenant A Service list = %v, want {svc-a} only", tenantASvcs)
	}

	// Remaining CRDs: allowMissing=false for both Supervisor and Tenant A.
	if got := namesOf(supFiltered.NodeTopology.GetIndexer().List()); len(got) != 0 {
		t.Errorf("Supervisor NodeTopology list = %v, want empty (allowMissing=false)", got)
	}
	if got := namesOf(tenantAFiltered.NodeTopology.GetIndexer().List()); len(got) != 1 || !got["nt-a"] {
		t.Errorf("Tenant A NodeTopology list = %v, want {nt-a}", got)
	}
	if got := namesOf(supFiltered.GKENetworkParams.GetIndexer().List()); len(got) != 0 {
		t.Errorf("Supervisor GKENetworkParams list = %v, want empty (allowMissing=false)", got)
	}
	if got := namesOf(tenantAFiltered.GKENetworkParams.GetIndexer().List()); len(got) != 1 || !got["gnp-a"] {
		t.Errorf("Tenant A GKENetworkParams list = %v, want {gnp-a}", got)
	}
	if got := namesOf(tenantAFiltered.SvcNeg.GetIndexer().List()); len(got) != 1 || !got["neg-a"] {
		t.Errorf("Tenant A SvcNeg list = %v, want {neg-a}", got)
	}
	if got := namesOf(tenantAFiltered.Network.GetIndexer().List()); len(got) != 1 || !got["net-a"] {
		t.Errorf("Tenant A Network list = %v, want {net-a}", got)
	}
	if got := namesOf(tenantAFiltered.L4LBConfig.GetIndexer().List()); len(got) != 1 || !got["cfg-a"] {
		t.Errorf("Tenant A L4LBConfig list = %v, want {cfg-a}", got)
	}
}

func TestFilterByProviderConfig_Cleanup(t *testing.T) {
	labelKey := setTestLabelKey(t)

	tenantAPC := &providerconfig.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "t2000-alpha",
			Labels: map[string]string{accessLevelLabel: "tenant"},
		},
	}
	tenantBPC := &providerconfig.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "t3000-beta",
			Labels: map[string]string{accessLevelLabel: "tenant"},
		},
	}

	kubeClient := fake.NewSimpleClientset()
	prependBookmarks(kubeClient, nil, nil)
	infSet := NewInformerSet(kubeClient, nil, nil, nil, nil, metav1.Duration{Duration: 0})
	stopCh := make(chan struct{})
	defer close(stopCh)
	if err := infSet.Start(stopCh, klog.TODO()); err != nil {
		t.Fatalf("Start() failed: %v", err)
	}

	filteredA := infSet.FilterByProviderConfig(tenantAPC)
	filteredB := infSet.FilterByProviderConfig(tenantBPC)
	defer filteredB.Cleanup()

	var eventsA atomic.Int32
	var eventsB atomic.Int32

	if _, err := filteredA.Service.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(_ interface{}) { eventsA.Add(1) },
	}); err != nil {
		t.Fatalf("AddEventHandler(A) failed: %v", err)
	}
	if _, err := filteredB.Service.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(_ interface{}) { eventsB.Add(1) },
	}); err != nil {
		t.Fatalf("AddEventHandler(B) failed: %v", err)
	}

	// Create a Service for tenant A -> handler A should receive it.
	_, err := kubeClient.CoreV1().Services("ns-a").Create(context.Background(), &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "svc-a-1",
			Labels: map[string]string{labelKey: tenantAPC.Name},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create(svc-a-1) failed: %v", err)
	}

	waitForCount := func(counter *atomic.Int32, want int32) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if counter.Load() == want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("event count = %d, want %d", counter.Load(), want)
	}

	waitForCount(&eventsA, 1)
	if got := eventsB.Load(); got != 0 {
		t.Fatalf("tenant B received %d events for tenant A's service, want 0", got)
	}

	// Clean up tenant A (calling twice verifies idempotency).
	filteredA.Cleanup()
	filteredA.Cleanup()

	// Create another Service for tenant A and one for tenant B.
	_, err = kubeClient.CoreV1().Services("ns-a").Create(context.Background(), &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "svc-a-2",
			Labels: map[string]string{labelKey: tenantAPC.Name},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create(svc-a-2) failed: %v", err)
	}
	_, err = kubeClient.CoreV1().Services("ns-b").Create(context.Background(), &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "svc-b-1",
			Labels: map[string]string{labelKey: tenantBPC.Name},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create(svc-b-1) failed: %v", err)
	}

	// Tenant B must receive its event while cleaned-up tenant A receives no further events.
	waitForCount(&eventsB, 1)
	if got := eventsA.Load(); got != 1 {
		t.Errorf("cleaned-up tenant A received %d events after Cleanup(), want 1", got)
	}
}
