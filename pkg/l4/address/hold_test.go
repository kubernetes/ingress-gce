package address_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud"
	"github.com/GoogleCloudPlatform/k8s-cloud-provider/pkg/cloud/meta"
	compute "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	api_v1 "k8s.io/api/core/v1"
	meta_v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/ingress-gce/pkg/composite"
	"k8s.io/ingress-gce/pkg/l4/address"
	"k8s.io/ingress-gce/pkg/l4/annotations"
	"k8s.io/ingress-gce/pkg/l4/forwardingrules"
	"k8s.io/ingress-gce/pkg/utils"
	"k8s.io/klog/v2"

	"k8s.io/cloud-provider-gcp/providers/gce"
)

const (
	kubeSystemUID = "ksuid123"
	namespace     = "test-ns"
	name          = "test-svc"
	tcpName       = "k8s2-tcp-axyqjz2d-test-ns-test-svc-pyn67fp6"
	udpName       = "k8s2-udp-axyqjz2d-test-ns-test-svc-pyn67fp6"
	legacyName    = "aksuid123"
	region        = "us-central1"
)

func TestHoldExternalIPv4(t *testing.T) {
	testCases := []struct {
		desc          string
		existingRules []*composite.ForwardingRule
		service       *api_v1.Service
		// ip and addressName are the inputs, as ExternalIPv4ToUse returns them.
		ip           string
		addressName  string
		want         address.HoldResult
		wantTearDown bool
	}{
		{
			desc: "no address passed",
			ip:   "",
			service: &api_v1.Service{
				ObjectMeta: meta_v1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
					UID:       kubeSystemUID,
				},
			},
			want: address.HoldResult{
				IP:      notReservedIPv4,
				Managed: address.IPAddrManaged,
			},
		},
		{
			desc:        "existing address",
			ip:          reservedIPv4,
			addressName: reservedIPv4Name,
			service: &api_v1.Service{
				ObjectMeta: meta_v1.ObjectMeta{
					Annotations: map[string]string{
						"networking.gke.io/load-balancer-ip-addresses": reservedIPv4Name,
					},
					Name:      name,
					Namespace: namespace,
					UID:       kubeSystemUID,
				},
			},
			want: address.HoldResult{
				IP:      reservedIPv4,
				Managed: address.IPAddrUnmanaged,
			},
		},
		{
			desc: "legacy forwarding rule exists",
			ip:   notReservedIPv4,
			service: &api_v1.Service{
				ObjectMeta: meta_v1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
					UID:       kubeSystemUID,
				},
			},
			existingRules: []*composite.ForwardingRule{
				{
					Name:      legacyName,
					IPAddress: notReservedIPv4,
					Region:    region,
				},
			},
			want: address.HoldResult{
				IP:      notReservedIPv4,
				Managed: address.IPAddrManaged,
			},
		},
		{
			desc: "mixed protocol forwarding rule exist",
			ip:   notReservedIPv4,
			service: &api_v1.Service{
				ObjectMeta: meta_v1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
					UID:       kubeSystemUID,
				},
			},
			existingRules: []*composite.ForwardingRule{
				{
					Name:      tcpName,
					IPAddress: notReservedIPv4,
					Region:    region,
				},
				{
					Name:      udpName,
					IPAddress: notReservedIPv4,
					Region:    region,
				},
			},
			want: address.HoldResult{
				IP:      notReservedIPv4,
				Managed: address.IPAddrManaged,
			},
		},
		{
			// A user address already reserves the IP, without being named in cfg.AddressName:
			// no controller address is created.
			desc: "user reserved IP without addressName",
			ip:   reservedIPv4,
			service: &api_v1.Service{
				ObjectMeta: meta_v1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
					UID:       kubeSystemUID,
				},
			},
			want: address.HoldResult{
				IP:      reservedIPv4,
				Managed: address.IPAddrUnmanaged,
			},
		},
		{
			desc: "tier from annotation: Premium to Premium",
			ip:   notReservedIPv4,
			service: &api_v1.Service{
				ObjectMeta: meta_v1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
					UID:       kubeSystemUID,
					Annotations: map[string]string{
						annotations.NetworkTierAnnotationKey: "Premium",
					},
				},
			},
			existingRules: []*composite.ForwardingRule{
				{
					Name:        legacyName,
					IPAddress:   notReservedIPv4,
					Region:      region,
					NetworkTier: cloud.NetworkTierPremium.ToGCEValue(),
				},
			},
			want: address.HoldResult{
				IP:      notReservedIPv4,
				Managed: address.IPAddrManaged,
			},
			wantTearDown: false,
		},
		{
			desc: "tier from annotation: Standard to Premium",
			ip:   notReservedIPv4,
			service: &api_v1.Service{
				ObjectMeta: meta_v1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
					UID:       kubeSystemUID,
					Annotations: map[string]string{
						annotations.NetworkTierAnnotationKey: "Premium",
					},
				},
			},
			existingRules: []*composite.ForwardingRule{
				{
					Name:        legacyName,
					IPAddress:   notReservedIPv4,
					Region:      region,
					NetworkTier: cloud.NetworkTierStandard.ToGCEValue(),
				},
			},
			want: address.HoldResult{
				IP:      notReservedIPv4,
				Managed: address.IPAddrManaged,
			},
			wantTearDown: true,
		},
		{
			desc: "tier from annotation: Premium to Standard",
			ip:   notReservedIPv4,
			service: &api_v1.Service{
				ObjectMeta: meta_v1.ObjectMeta{
					Name:      name,
					Namespace: namespace,
					UID:       kubeSystemUID,
					Annotations: map[string]string{
						annotations.NetworkTierAnnotationKey: "Standard",
					},
				},
			},
			existingRules: []*composite.ForwardingRule{
				{
					Name:        legacyName,
					IPAddress:   notReservedIPv4,
					Region:      region,
					NetworkTier: cloud.NetworkTierPremium.ToGCEValue(),
				},
			},
			want: address.HoldResult{
				IP:      notReservedIPv4,
				Managed: address.IPAddrManaged,
			},
			wantTearDown: true,
		},
	}
	for _, tC := range testCases {
		tC := tC
		t.Run(tC.desc, func(t *testing.T) {
			t.Parallel()
			// Arrange
			cfg := arrange(t, tC.existingRules, tC.service)
			cfg.IP, cfg.AddressName = tC.ip, tC.addressName

			// Act
			got, err := address.HoldExternalIPv4(cfg)
			if err != nil {
				t.Fatalf("address.HoldExternalIPv4() returned error %v, want nil", err)
			}

			// Assert
			if got.IP != tC.want.IP {
				t.Errorf("address.HoldExternalIPv4().IP = %q, want %q", got.IP, tC.want.IP)
			}
			if got.Managed != tC.want.Managed {
				t.Errorf("address.HoldExternalIPv4().Managed = %v, want %v", got.Managed, tC.want.Managed)
			}

			// Verify that address exists
			region := cfg.Cloud.Region()
			addr, err := cfg.Cloud.GetRegionAddressByIP(region, got.IP)
			if err != nil || addr == nil {
				t.Fatalf("GetRegionAddressByIP(%q) = %v, %v, want the reserved address", got.IP, addr, err)
			}

			// Check if release cleans up address
			if got.Release == nil {
				t.Fatal("address.HoldExternalIPv4().Release is nil")
			}
			if err := got.Release(); err != nil {
				t.Fatalf("address.HoldExternalIPv4().Release() returned error %v, want nil", err)
			}
			addr, err = cfg.Cloud.GetRegionAddress(legacyName, region)
			if utils.IgnoreHTTPNotFound(err) != nil {
				t.Errorf("GetRegionAddress returned err: %v", err)
			}
			if addr != nil {
				t.Errorf("address %v not deleted", legacyName)
			}
			userAddr, err := cfg.Cloud.GetRegionAddress(reservedIPv4Name, region)
			if err != nil || userAddr == nil {
				t.Errorf("GetRegionAddress(%q) = %v, %v, want user address untouched by Release", reservedIPv4Name, userAddr, err)
			}

			// Check teardown
			for _, rule := range tC.existingRules {
				if rule != nil {
					got, err := cfg.Cloud.GetRegionForwardingRule(rule.Name, rule.Region)
					if utils.IgnoreHTTPNotFound(err) != nil {
						t.Errorf("GetRegionForwardingRule returned unexpected err: %v", err)
						continue
					}
					wasDeleted := got == nil
					if wasDeleted != tC.wantTearDown {
						t.Errorf("%v deleted = %v, want %v", rule.Name, wasDeleted, tC.wantTearDown)
					}
				}
			}
		})
	}
}

func TestIPv4ManagementTypeFromSpec(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		desc        string
		svc         *api_v1.Service
		addressName string
		want        address.IPAddressType
	}{
		{
			desc: "no address requested",
			svc:  &api_v1.Service{},
			want: address.IPAddrManaged,
		},
		{
			desc:        "static address from annotation",
			svc:         &api_v1.Service{},
			addressName: reservedIPv4Name,
			want:        address.IPAddrUnmanaged,
		},
		{
			desc: "static address from spec",
			svc:  &api_v1.Service{Spec: api_v1.ServiceSpec{LoadBalancerIP: reservedIPv4}},
			want: address.IPAddrUnmanaged,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			if got := address.IPv4ManagementTypeFromSpec(tc.svc, tc.addressName); got != tc.want {
				t.Errorf("address.IPv4ManagementTypeFromSpec(_, %q) = %v, want %v", tc.addressName, got, tc.want)
			}
		})
	}
}

func arrange(t *testing.T, existingRules []*composite.ForwardingRule, service *api_v1.Service) address.HoldConfig {
	t.Helper()

	vals := gce.DefaultTestClusterValues()
	fakeGCE := gce.NewFakeGCECloud(vals)

	addr := &compute.Address{
		Name:        reservedIPv4Name,
		Region:      vals.Region,
		Address:     reservedIPv4,
		AddressType: "EXTERNAL",
		NetworkTier: "PREMIUM",
	}
	if err := fakeGCE.ReserveRegionAddress(addr, vals.Region); err != nil {
		t.Fatal(err)
	}

	mockGCE := fakeGCE.Compute().(*cloud.MockGCE)
	// Like GCE, refuse to reserve an IP that another address already reserves.
	mockGCE.MockAddresses.InsertHook = func(ctx context.Context, key *meta.Key, obj *compute.Address, m *cloud.MockAddresses, options ...cloud.Option) (bool, error) {
		if obj.Address == "" {
			return false, nil
		}
		for _, existing := range m.Objects {
			if existing.ToGA().Address == obj.Address {
				return true, &googleapi.Error{Code: http.StatusBadRequest, Message: "IP address is already reserved"}
			}
		}
		return false, nil
	}
	mockGCE.MockAddresses.GetHook = func(ctx context.Context, key *meta.Key, m *cloud.MockAddresses, options ...cloud.Option) (bool, *compute.Address, error) {
		// fakeGCE by default returns just inserted values
		// however if we insert empty address we should get address automatically filed by GCE
		if obj, ok := m.Objects[*key]; ok {
			ga := obj.ToGA()
			if ga.Address == "" {
				ga.Address = notReservedIPv4
			}
			m.Objects[*key] = m.Obj(ga)
			return true, obj.ToGA(), nil
		}
		return false, nil, nil
	}
	provider := forwardingrules.New(fakeGCE, meta.VersionGA, meta.Regional, klog.TODO())
	for _, rule := range existingRules {
		if err := provider.Create(rule); err != nil {
			t.Fatal(err)
		}
	}

	return address.HoldConfig{
		Cloud:                 fakeGCE,
		Logger:                klog.TODO(),
		ExistingRules:         existingRules,
		Service:               service,
		ForwardingRuleDeleter: provider,
	}
}
