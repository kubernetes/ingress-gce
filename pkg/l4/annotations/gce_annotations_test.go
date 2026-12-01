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

package annotations

import (
	"errors"
	"reflect"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/ingress-gce/pkg/negannotation"
)

func TestStandaloneNEGPreprovisioningZonesAnnotation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		desc        string
		svc         *v1.Service
		wantZones   []string
		expectError bool
	}{
		{
			desc: "nil service",
			svc:  nil,
		},
		{
			desc: "annotation absent",
			svc:  &v1.Service{},
		},
		{
			desc: "empty annotation value",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "",
					},
				},
			},
		},
		{
			desc: "whitespace-only annotation value",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "   \t\n  ",
					},
				},
			},
		},
		{
			desc: "single zone",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a",
					},
				},
			},
			wantZones: []string{"us-central1-a"},
		},
		{
			desc: "multiple zones",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a,us-central1-b,us-central1-c",
					},
				},
			},
			wantZones: []string{"us-central1-a", "us-central1-b", "us-central1-c"},
		},
		{
			desc: "whitespace trimming and deduplication",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "  us-central1-a , us-central1-b , us-central1-a , us-central1-c  ",
					},
				},
			},
			wantZones: []string{"us-central1-a", "us-central1-b", "us-central1-c"},
		},
		{
			desc: "wildcard",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "*",
					},
				},
			},
			wantZones: []string{"*"},
		},
		{
			desc: "zone combined with wildcard",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a, *",
					},
				},
			},
			wantZones: []string{"us-central1-a", "*"},
		},
		{
			desc: "malformed trailing comma",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a,",
					},
				},
			},
			expectError: true,
		},
		{
			desc: "malformed leading comma",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: ",us-central1-a",
					},
				},
			},
			expectError: true,
		},
		{
			desc: "malformed empty middle entry",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a,,us-central1-b",
					},
				},
			},
			expectError: true,
		},
		{
			desc: "malformed whitespace middle entry",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a, ,us-central1-b",
					},
				},
			},
			expectError: true,
		},
		{
			desc: "malformed single comma",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: " , ",
					},
				},
			},
			expectError: true,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			got, err := StandaloneNEGPreprovisioningZonesAnnotation(tc.svc)
			if (err != nil) != tc.expectError {
				t.Fatalf("StandaloneNEGPreprovisioningZonesAnnotation() error = %v, expectError = %v", err, tc.expectError)
			}
			if !reflect.DeepEqual(got, tc.wantZones) {
				t.Errorf("StandaloneNEGPreprovisioningZonesAnnotation() = %v, want %v", got, tc.wantZones)
			}
		})
	}
}

type fakeCloudZoneGetter struct {
	zones []string
	err   error
	calls int
}

func (f *fakeCloudZoneGetter) Zones() ([]string, error) {
	f.calls++
	return f.zones, f.err
}

func TestGetStandaloneNEGPreprovisioningZones(t *testing.T) {
	t.Parallel()

	regionZones := []string{"us-central1-a", "us-central1-b", "us-central1-c", "us-central1-ai1a"}
	zoneGetterErr := errors.New("gce list zones failed")

	for _, tc := range []struct {
		desc            string
		svc             *v1.Service
		zoneGetter      negannotation.CloudZoneGetter
		wantZones       []string
		expectError     bool
		wantErrIs       error
		wantGetterCalls int
	}{
		{
			desc:            "nil service does not call zone getter",
			svc:             nil,
			zoneGetter:      &fakeCloudZoneGetter{zones: regionZones},
			wantGetterCalls: 0,
		},
		{
			desc:            "absent annotation does not call zone getter",
			svc:             &v1.Service{},
			zoneGetter:      &fakeCloudZoneGetter{zones: regionZones},
			wantGetterCalls: 0,
		},
		{
			desc: "empty annotation does not call zone getter",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "   ",
					},
				},
			},
			zoneGetter:      &fakeCloudZoneGetter{zones: regionZones},
			wantGetterCalls: 0,
		},
		{
			desc: "single valid zone",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a",
					},
				},
			},
			zoneGetter:      &fakeCloudZoneGetter{zones: regionZones},
			wantZones:       []string{"us-central1-a"},
			wantGetterCalls: 1,
		},
		{
			desc: "multiple valid zones including AI zone returned by GCE",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: " us-central1-a , us-central1-ai1a , us-central1-a ",
					},
				},
			},
			zoneGetter:      &fakeCloudZoneGetter{zones: regionZones},
			wantZones:       []string{"us-central1-a", "us-central1-ai1a"},
			wantGetterCalls: 1,
		},
		{
			desc: "wildcard expands to all regional zones returned by GCE",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "*",
					},
				},
			},
			zoneGetter:      &fakeCloudZoneGetter{zones: regionZones},
			wantZones:       regionZones,
			wantGetterCalls: 1,
		},
		{
			desc: "explicit zone combined with wildcard expands to all regional zones",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a,*",
					},
				},
			},
			zoneGetter:      &fakeCloudZoneGetter{zones: regionZones},
			wantZones:       regionZones,
			wantGetterCalls: 1,
		},
		{
			desc: "invalid zone returns error",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a,invalid-zone",
					},
				},
			},
			zoneGetter:      &fakeCloudZoneGetter{zones: regionZones},
			expectError:     true,
			wantGetterCalls: 1,
		},
		{
			desc: "cross-region zone returns error",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a,us-east1-b",
					},
				},
			},
			zoneGetter:      &fakeCloudZoneGetter{zones: regionZones},
			expectError:     true,
			wantGetterCalls: 1,
		},
		{
			desc: "malformed annotation returns error without calling zone getter",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a,,us-central1-b",
					},
				},
			},
			zoneGetter:      &fakeCloudZoneGetter{zones: regionZones},
			expectError:     true,
			wantGetterCalls: 0,
		},
		{
			desc: "nil zone getter returns error when zones specified",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a",
					},
				},
			},
			zoneGetter:  nil,
			expectError: true,
		},
		{
			desc: "zone getter error is wrapped and propagated",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "*",
					},
				},
			},
			zoneGetter:      &fakeCloudZoneGetter{err: zoneGetterErr},
			expectError:     true,
			wantErrIs:       zoneGetterErr,
			wantGetterCalls: 1,
		},
		{
			desc: "empty region zones list returns error",
			svc: &v1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						StandalonePassthroughLBNegZonesKey: "us-central1-a",
					},
				},
			},
			zoneGetter:      &fakeCloudZoneGetter{zones: []string{}},
			expectError:     true,
			wantGetterCalls: 1,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			got, err := GetStandaloneNEGPreprovisioningZones(tc.svc, tc.zoneGetter)
			if (err != nil) != tc.expectError {
				t.Fatalf("GetStandaloneNEGPreprovisioningZones() error = %v, expectError = %v", err, tc.expectError)
			}
			if tc.wantErrIs != nil && !errors.Is(err, tc.wantErrIs) {
				t.Errorf("GetStandaloneNEGPreprovisioningZones() error = %v, want errors.Is(_, %v)", err, tc.wantErrIs)
			}
			if !reflect.DeepEqual(got, tc.wantZones) {
				t.Errorf("GetStandaloneNEGPreprovisioningZones() = %v, want %v", got, tc.wantZones)
			}
			if fakeGetter, ok := tc.zoneGetter.(*fakeCloudZoneGetter); ok && fakeGetter.calls != tc.wantGetterCalls {
				t.Errorf("zoneGetter.Zones() called %d times, want %d", fakeGetter.calls, tc.wantGetterCalls)
			}
		})
	}
}
