package address_test

import (
	"strings"
	"testing"

	"google.golang.org/api/compute/v1"
	apiv1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/ingress-gce/pkg/composite"
	"k8s.io/ingress-gce/pkg/l4/address"
	"k8s.io/ingress-gce/pkg/l4/resources"
	l4utils "k8s.io/ingress-gce/pkg/l4/utils"
	"k8s.io/klog/v2"

	"k8s.io/cloud-provider-gcp/providers/gce"
)

const (
	reservedIPv4Name = "reserved-ipv4"
	reservedIPv4     = "35.193.28.0"
	notReservedIPv4  = "35.193.28.1"
	reservedIPv6Name = "reserved-ipv6"
	reservedIPv6     = "2001:db8::1"
	notReservedIPv6  = "2001:db8::2"
)

func TestIPv4ToUse(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		desc        string
		svc         *apiv1.Service
		fwd         *composite.ForwardingRule
		want        string
		name        string
		wantUserErr bool
		wantErrMsg  string
	}{
		{
			desc: "nothing exists",
			svc:  &apiv1.Service{},
			want: "",
			name: "",
		},
		{
			desc: "existing forwarding rule",
			svc:  &apiv1.Service{},
			fwd: &composite.ForwardingRule{
				IPAddress: notReservedIPv4,
			},
			want: notReservedIPv4,
			name: "",
		},
		{
			desc: "existing forwarding rule with spec",
			svc: &apiv1.Service{
				Spec: apiv1.ServiceSpec{
					LoadBalancerIP: reservedIPv4,
				},
			},
			fwd: &composite.ForwardingRule{
				IPAddress: notReservedIPv4,
			},
			want: reservedIPv4,
			name: "",
		},
		{
			desc: "existing forwarding rule with annotation",
			svc: &apiv1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"networking.gke.io/load-balancer-ip-addresses": reservedIPv4Name,
					},
				},
			},
			fwd: &composite.ForwardingRule{
				IPAddress: notReservedIPv4,
			},
			want: reservedIPv4,
			name: reservedIPv4Name,
		},
		{
			desc: "spec and annotation exist",
			svc: &apiv1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"networking.gke.io/load-balancer-ip-addresses": reservedIPv4Name,
					},
				},
				Spec: apiv1.ServiceSpec{
					LoadBalancerIP: notReservedIPv4,
				},
			},
			fwd: &composite.ForwardingRule{
				IPAddress: notReservedIPv4,
			},
			// prefer annotation
			want: reservedIPv4,
			name: reservedIPv4Name,
		},
		{
			desc: "subnet change",
			svc:  &apiv1.Service{},
			fwd: &composite.ForwardingRule{
				Subnetwork: "other-subnetwork",
				IPAddress:  notReservedIPv4,
			},
			want: "",
			name: "",
		},
		{
			desc: "not reserved address",
			svc: &apiv1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"networking.gke.io/load-balancer-ip-addresses": "not-existing",
					},
				},
			},
			want: "",
			name: "",
		},
		{
			desc: "ipv6 address in spec.loadBalancerIP returns user error",
			svc: &apiv1.Service{
				Spec: apiv1.ServiceSpec{
					LoadBalancerIP: reservedIPv6,
				},
			},
			wantUserErr: true,
			wantErrMsg:  "spec.loadBalancerIP does not support IPv6 addresses",
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			cloud, recorder := arrangeIPv4(t)

			got, name, err := address.IPv4ToUse(cloud, recorder, tc.svc, tc.fwd, "")
			if tc.wantUserErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !resources.IsUserError(err) {
					t.Errorf("resources.IsUserError(%v) = false, want true", err)
				}
				if !l4utils.IsIPConfigurationError(err) {
					t.Errorf("l4utils.IsIPConfigurationError(%v) = false, want true", err)
				}
				if !strings.Contains(err.Error(), tc.wantErrMsg) {
					t.Errorf("error %q does not contain %q", err.Error(), tc.wantErrMsg)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}

			if got != tc.want {
				t.Errorf("address.IPv4ToUse(_) = %q, want %q", got, tc.want)
			}
			if name != tc.name {
				t.Errorf("address.IPv4ToUse(_) = %q, want %q", name, tc.name)
			}
		})
	}
}

func arrangeIPv4(t *testing.T) (*gce.Cloud, record.EventRecorder) {
	t.Helper()

	vals := gce.DefaultTestClusterValues()
	fakeCloud := gce.NewFakeGCECloud(vals)
	addr := &compute.Address{
		Name:    reservedIPv4Name,
		Address: reservedIPv4,
	}
	err := fakeCloud.ReserveRegionAddress(addr, vals.Region)
	if err != nil {
		t.Fatal(err)
	}
	recorder := &record.FakeRecorder{}
	return fakeCloud, recorder
}

func TestIPv6ToUse(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		desc        string
		svc         *apiv1.Service
		fwd         *composite.ForwardingRule
		want        string
		name        string
		wantUserErr bool
		wantErrMsg  string
	}{
		{
			desc: "nothing exists",
			svc:  &apiv1.Service{},
			want: "",
			name: "",
		},
		{
			desc: "existing forwarding rule",
			svc:  &apiv1.Service{},
			fwd: &composite.ForwardingRule{
				IPAddress: notReservedIPv6,
			},
			want: notReservedIPv6,
			name: "",
		},
		{
			desc: "existing forwarding rule with annotation",
			svc: &apiv1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"networking.gke.io/load-balancer-ip-addresses": reservedIPv6Name,
					},
				},
			},
			fwd: &composite.ForwardingRule{
				IPAddress: notReservedIPv6,
			},
			want: reservedIPv6,
			name: reservedIPv6Name,
		},
		{
			desc: "subnet change",
			svc:  &apiv1.Service{},
			fwd: &composite.ForwardingRule{
				Subnetwork: "other-subnetwork",
				IPAddress:  notReservedIPv6,
			},
			want: "",
			name: "",
		},
		{
			desc: "subnet change on forwarding rule with ip collection keeps the ip",
			svc:  &apiv1.Service{},
			fwd: &composite.ForwardingRule{
				Subnetwork:   "other-subnetwork",
				IpCollection: "projects/test/regions/us-central1/publicDelegatedPrefixes/my-collection",
				IPAddress:    notReservedIPv6 + "/96",
			},
			want: notReservedIPv6,
			name: "",
		},
		{
			desc: "not reserved address",
			svc: &apiv1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"networking.gke.io/load-balancer-ip-addresses": "not-existing",
					},
				},
			},
			want: "",
			name: "",
		},
		{
			desc: "ipv6 spec.loadBalancerIP on single-stack IPv6 service returns user error",
			svc: &apiv1.Service{
				Spec: apiv1.ServiceSpec{
					IPFamilies:     []apiv1.IPFamily{apiv1.IPv6Protocol},
					LoadBalancerIP: reservedIPv6,
				},
			},
			wantUserErr: true,
			wantErrMsg:  "spec.loadBalancerIP does not support IPv6 addresses",
		},
		{
			desc: "ipv4 spec.loadBalancerIP on single-stack IPv6 service returns user error",
			svc: &apiv1.Service{
				Spec: apiv1.ServiceSpec{
					IPFamilies:     []apiv1.IPFamily{apiv1.IPv6Protocol},
					LoadBalancerIP: reservedIPv4,
				},
			},
			wantUserErr: true,
			wantErrMsg:  "spec.loadBalancerIP is not supported on IPv6-only Services",
		},
		{
			desc: "ipv6 spec.loadBalancerIP on dual-stack service returns user error",
			svc: &apiv1.Service{
				Spec: apiv1.ServiceSpec{
					IPFamilies:     []apiv1.IPFamily{apiv1.IPv4Protocol, apiv1.IPv6Protocol},
					LoadBalancerIP: reservedIPv6,
				},
			},
			wantUserErr: true,
			wantErrMsg:  "spec.loadBalancerIP does not support IPv6 addresses",
		},
		{
			desc: "ipv4 spec.loadBalancerIP on dual-stack service is ignored for IPv6 forwarding rule",
			svc: &apiv1.Service{
				Spec: apiv1.ServiceSpec{
					IPFamilies:     []apiv1.IPFamily{apiv1.IPv4Protocol, apiv1.IPv6Protocol},
					LoadBalancerIP: reservedIPv4,
				},
			},
			want: "",
			name: "",
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			cloud := arrangeIPv6(t)

			got, name, err := address.IPv6ToUse(cloud, tc.svc, tc.fwd, "", klog.TODO())
			if tc.wantUserErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !resources.IsUserError(err) {
					t.Errorf("resources.IsUserError(%v) = false, want true", err)
				}
				if !l4utils.IsIPConfigurationError(err) {
					t.Errorf("l4utils.IsIPConfigurationError(%v) = false, want true", err)
				}
				if !strings.Contains(err.Error(), tc.wantErrMsg) {
					t.Errorf("error %q does not contain %q", err.Error(), tc.wantErrMsg)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}

			if got != tc.want {
				t.Errorf("address.IPv6ToUse(_) = %q, want %q", got, tc.want)
			}
			if name != tc.name {
				t.Errorf("address.IPv6ToUse(_) = %q, want %q", name, tc.name)
			}
		})
	}
}

func arrangeIPv6(t *testing.T) *gce.Cloud {
	vals := gce.DefaultTestClusterValues()
	fakeCloud := gce.NewFakeGCECloud(vals)
	addr := &compute.Address{
		Name:      reservedIPv6Name,
		Address:   reservedIPv6,
		IpVersion: "IPV6",
	}
	err := fakeCloud.ReserveRegionAddress(addr, vals.Region)
	if err != nil {
		t.Fatal(err)
	}
	return fakeCloud
}

func TestIPToUseEquivalentSubnetworkURLs(t *testing.T) {
	t.Parallel()

	const (
		selfLinkSubnet = "https://www.googleapis.com/compute/v1/projects/test-proj/regions/us-central1/subnetworks/subnet-a"
		otherSubnet    = "https://www.googleapis.com/compute/v1/projects/test-proj/regions/us-central1/subnetworks/subnet-b"
	)

	testCases := []struct {
		desc            string
		requestedSubnet string
		existingSubnet  string
		wantIPv4        string
		wantIPv6        string
	}{
		{
			desc:            "relative path matches full selfLink",
			requestedSubnet: "projects/test-proj/regions/us-central1/subnetworks/subnet-a",
			existingSubnet:  selfLinkSubnet,
			wantIPv4:        notReservedIPv4,
			wantIPv6:        notReservedIPv6,
		},
		{
			desc:            "compute.googleapis.com host matches www.googleapis.com selfLink",
			requestedSubnet: "https://compute.googleapis.com/compute/v1/projects/test-proj/regions/us-central1/subnetworks/subnet-a",
			existingSubnet:  selfLinkSubnet,
			wantIPv4:        notReservedIPv4,
			wantIPv6:        notReservedIPv6,
		},
		{
			desc:            "different subnetwork resets IP",
			requestedSubnet: otherSubnet,
			existingSubnet:  selfLinkSubnet,
			wantIPv4:        "",
			wantIPv6:        "",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			cloudV4, recorder := arrangeIPv4(t)
			gotV4, nameV4, err := address.IPv4ToUse(cloudV4, recorder, &apiv1.Service{}, &composite.ForwardingRule{
				Subnetwork: tc.existingSubnet,
				IPAddress:  notReservedIPv4,
			}, tc.requestedSubnet)
			if err != nil {
				t.Fatalf("IPv4ToUse() err = %v, want nil", err)
			}
			if gotV4 != tc.wantIPv4 || nameV4 != "" {
				t.Errorf("IPv4ToUse() = (%q, %q), want (%q, %q)", gotV4, nameV4, tc.wantIPv4, "")
			}

			cloudV6 := arrangeIPv6(t)
			gotV6, nameV6, err := address.IPv6ToUse(cloudV6, &apiv1.Service{}, &composite.ForwardingRule{
				Subnetwork: tc.existingSubnet,
				IPAddress:  notReservedIPv6 + "/96",
			}, tc.requestedSubnet, klog.TODO())
			if err != nil {
				t.Fatalf("IPv6ToUse() err = %v, want nil", err)
			}
			if gotV6 != tc.wantIPv6 || nameV6 != "" {
				t.Errorf("IPv6ToUse() = (%q, %q), want (%q, %q)", gotV6, nameV6, tc.wantIPv6, "")
			}
		})
	}
}
