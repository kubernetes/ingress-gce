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

package types

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	apiv1 "k8s.io/api/core/v1"
	v1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/ingress-gce/pkg/annotations"
)

func TestIngressServiceIndexFunc(t *testing.T) {
	testCases := []struct {
		desc    string
		obj     interface{}
		want    []string
		wantErr bool
	}{
		{
			desc: "GLBC ingress with default backend, multiple services, and duplicate references",
			obj: &v1.Ingress{
				ObjectMeta: metav1.ObjectMeta{Name: "ing", Namespace: "ns"},
				Spec: v1.IngressSpec{
					DefaultBackend: &v1.IngressBackend{
						Service: &v1.IngressServiceBackend{
							Name: "default-svc",
							Port: v1.ServiceBackendPort{Number: 80},
						},
					},
					Rules: []v1.IngressRule{
						{
							IngressRuleValue: v1.IngressRuleValue{
								HTTP: &v1.HTTPIngressRuleValue{
									Paths: []v1.HTTPIngressPath{
										{
											Path: "/a",
											Backend: v1.IngressBackend{
												Service: &v1.IngressServiceBackend{
													Name: "svc-b",
													Port: v1.ServiceBackendPort{Number: 80},
												},
											},
										},
										{
											Path: "/b",
											Backend: v1.IngressBackend{
												Service: &v1.IngressServiceBackend{
													Name: "svc-a",
													Port: v1.ServiceBackendPort{Number: 8080},
												},
											},
										},
										{
											Path: "/dup",
											Backend: v1.IngressBackend{
												Service: &v1.IngressServiceBackend{
													Name: "svc-b",
													Port: v1.ServiceBackendPort{Number: 443},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			want: []string{"ns/default-svc", "ns/svc-a", "ns/svc-b"},
		},
		{
			desc: "GLBC ingress with no service backends",
			obj: &v1.Ingress{
				ObjectMeta: metav1.ObjectMeta{Name: "empty-ing", Namespace: "ns"},
			},
		},
		{
			desc: "non-GLBC ingress is ignored",
			obj: &v1.Ingress{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "nginx-ing",
					Namespace:   "ns",
					Annotations: map[string]string{annotations.IngressClassKey: "nginx"},
				},
				Spec: v1.IngressSpec{
					DefaultBackend: &v1.IngressBackend{
						Service: &v1.IngressServiceBackend{
							Name: "svc-a",
							Port: v1.ServiceBackendPort{Number: 80},
						},
					},
				},
			},
		},
		{
			desc: "nil ingress",
			obj:  (*v1.Ingress)(nil),
		},
		{
			desc:    "unexpected object",
			obj:     &apiv1.Service{ObjectMeta: metav1.ObjectMeta{Name: "svc", Namespace: "ns"}},
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			got, err := IngressServiceIndexFunc(tc.obj)
			if gotErr := err != nil; gotErr != tc.wantErr {
				t.Fatalf("IngressServiceIndexFunc() error = %v, wantErr %v", err, tc.wantErr)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("IngressServiceIndexFunc() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestIngressIndexers(t *testing.T) {
	indexers := IngressIndexers()
	for _, name := range []string{cache.NamespaceIndex, IngressServiceIndex} {
		if _, ok := indexers[name]; !ok {
			t.Errorf("IngressIndexers() is missing the %q index", name)
		}
	}
}
