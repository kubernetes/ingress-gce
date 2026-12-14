/*
Copyright 2017 The Kubernetes Authors.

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

package app

import (
	"bytes"
	"fmt"
	"io"
	"testing"

	computealpha "google.golang.org/api/compute/v0.alpha"
	computebeta "google.golang.org/api/compute/v0.beta"
	compute "google.golang.org/api/compute/v1"
	"k8s.io/cloud-provider-gcp/providers/gce"
	"k8s.io/ingress-gce/pkg/version"
)

// TestGenerateConfigReader tests the generated reader func returns the same
// content on retry.
func TestGenerateConfigReaderFunc(t *testing.T) {
	expectedConfig := []byte{'g', 'l', 'b', 'c'}
	configReaderFunc := generateConfigReaderFunc(expectedConfig)
	for i := 0; i < 10; i++ {
		config, err := io.ReadAll(configReaderFunc())
		if err != nil {
			t.Fatalf("Error while reading config: %v", err)
		}
		if !bytes.Equal(expectedConfig, config) {
			t.Fatalf("Unexpected config, want: %v, got %v", string(expectedConfig), string(config))
		}
	}
}

func TestGCEUserAgent(t *testing.T) {
	fallbackUA := fmt.Sprintf("ingress-gce/%s", version.Version)
	testCases := []struct {
		name           string
		ingressVersion string
		want           string
	}{
		{
			name:           "unset",
			ingressVersion: "",
			want:           fallbackUA,
		},
		{
			name:           "whitespace only",
			ingressVersion: "   ",
			want:           fallbackUA,
		},
		{
			name:           "INGRESS_VERSION set",
			ingressVersion: "1.43.3-gke.0",
			want:           "gke-ingress-gce/1.43.3-gke.0",
		},
		{
			name:           "INGRESS_VERSION trimmed",
			ingressVersion: " 1.43.3-gke.0 ",
			want:           "gke-ingress-gce/1.43.3-gke.0",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ingressVersionEnv, tc.ingressVersion)
			if got := gceUserAgent(); got != tc.want {
				t.Errorf("gceUserAgent() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSetComputeServicesUserAgent(t *testing.T) {
	// Nil service must not panic.
	setComputeServicesUserAgent(nil, "gke-ingress-gce/1.43.3-gke.0")

	svcs := &gce.Services{
		GA:    &compute.Service{},
		Beta:  &computebeta.Service{},
		Alpha: &computealpha.Service{},
	}
	const want = "gke-ingress-gce/1.43.3-gke.0"
	setComputeServicesUserAgent(svcs, want)

	if svcs.GA.UserAgent != want {
		t.Errorf("GA.UserAgent = %q, want %q", svcs.GA.UserAgent, want)
	}
	if svcs.Beta.UserAgent != want {
		t.Errorf("Beta.UserAgent = %q, want %q", svcs.Beta.UserAgent, want)
	}
	if svcs.Alpha.UserAgent != want {
		t.Errorf("Alpha.UserAgent = %q, want %q", svcs.Alpha.UserAgent, want)
	}
}
