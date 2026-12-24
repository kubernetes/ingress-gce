package neg

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	providerconfig "k8s.io/ingress-gce/pkg/apis/providerconfig/v1"
)

func TestProviderConfigFromUnstructured(t *testing.T) {
	want := &providerconfig.ProviderConfig{
		TypeMeta: metav1.TypeMeta{APIVersion: "cloud.gke.io/v1", Kind: "ProviderConfig"},
		ObjectMeta: metav1.ObjectMeta{
			Name:       "tenant-a",
			Labels:     map[string]string{"tenancy.gke.io/project": "t123"},
			Finalizers: []string{"multiproject.networking.gke.io/neg-cleanup"},
		},
		Spec: providerconfig.ProviderConfigSpec{
			ProjectID:     "tenant-project",
			ProjectNumber: 123,
			NetworkConfig: providerconfig.ProviderNetworkConfig{
				Network: "projects/tenant-project/global/networks/net",
				SubnetInfo: providerconfig.ProviderConfigSubnetInfo{
					Subnetwork: "projects/tenant-project/regions/us-central1/subnetworks/subnet",
				},
			},
			PrincipalInfo: &providerconfig.PrincipalInfo{ID: "tenant-uid"},
		},
	}
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(want)
	if err != nil {
		t.Fatalf("ToUnstructured() failed: %v", err)
	}

	got, err := providerConfigFromUnstructured(&unstructured.Unstructured{Object: obj})
	if err != nil {
		t.Fatalf("providerConfigFromUnstructured() failed: %v", err)
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("providerConfigFromUnstructured() returned diff (-want +got):\n%s", diff)
	}
}

func TestProviderConfigFromUnstructuredInvalid(t *testing.T) {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cloud.gke.io/v1",
		"kind":       "ProviderConfig",
		"metadata":   map[string]any{"name": "bad"},
		"spec":       map[string]any{"projectNumber": "not-a-number"},
	}}
	if _, err := providerConfigFromUnstructured(u); err == nil {
		t.Errorf("providerConfigFromUnstructured() succeeded for an invalid spec, want error")
	}
}
