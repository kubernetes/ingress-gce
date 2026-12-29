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

package recorders

import (
	"fmt"
	"runtime"
	"testing"
	"time"

	apiv1 "k8s.io/api/core/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	sav1 "k8s.io/ingress-gce/pkg/apis/serviceattachment/v1"
	sav1beta1 "k8s.io/ingress-gce/pkg/apis/serviceattachment/v1beta1"
	"k8s.io/ingress-gce/pkg/flags"
	"k8s.io/klog/v2"
)

// TestNewScheme verifies which types events can be recorded for.
func TestNewScheme(t *testing.T) {
	testCases := []struct {
		desc                   string
		enablePSC              bool
		wantServiceAttachments bool
	}{
		{
			desc:                   "PSC disabled",
			enablePSC:              false,
			wantServiceAttachments: false,
		},
		{
			desc:                   "PSC enabled",
			enablePSC:              true,
			wantServiceAttachments: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			s := newScheme(tc.enablePSC, klog.TODO())

			if _, _, err := s.ObjectKinds(&apiv1.Service{}); err != nil {
				t.Errorf("newScheme(%t).ObjectKinds(%T) returned error %v, want nil", tc.enablePSC, &apiv1.Service{}, err)
			}
			for _, obj := range []k8sruntime.Object{&sav1beta1.ServiceAttachment{}, &sav1.ServiceAttachment{}} {
				_, _, err := s.ObjectKinds(obj)
				if registered := err == nil; registered != tc.wantServiceAttachments {
					t.Errorf("newScheme(%t).ObjectKinds(%T) returned error %v, want type registered = %t", tc.enablePSC, obj, err, tc.wantServiceAttachments)
				}
			}
		})
	}
}

// TestRecorderLeavesClientGoSchemeUnmodified verifies that creating recorders
// does not register types in scheme.Scheme, which the rest of the process
// reads without synchronization.
func TestRecorderLeavesClientGoSchemeUnmodified(t *testing.T) {
	// No t.Parallel().
	oldFlag := flags.F.EnablePSC
	flags.F.EnablePSC = true
	defer func() { flags.F.EnablePSC = oldFlag }()

	m := NewManager(fake.NewSimpleClientset(), klog.TODO())
	defer m.Shutdown()
	m.Recorder("namespace-1")
	m.Recorder("namespace-2")

	for _, obj := range []k8sruntime.Object{&sav1beta1.ServiceAttachment{}, &sav1.ServiceAttachment{}} {
		if _, _, err := scheme.Scheme.ObjectKinds(obj); !k8sruntime.IsNotRegisteredError(err) {
			t.Errorf("scheme.Scheme.ObjectKinds(%T) returned error %v, want a not registered error", obj, err)
		}
	}
}

func TestManagerShutdownStopsBroadcasters(t *testing.T) {
	// Warm up runtime and settle baseline goroutines.
	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	m := NewManager(fake.NewSimpleClientset(), klog.TODO())
	const numNamespaces = 10
	for i := 0; i < numNamespaces; i++ {
		rec := m.Recorder(fmt.Sprintf("ns-%d", i))
		if rec == nil {
			t.Fatalf("Recorder(ns-%d) returned nil", i)
		}
	}

	afterCreate := runtime.NumGoroutine()
	if afterCreate <= baseline {
		t.Fatalf("expected goroutines to increase after creating %d recorders: baseline=%d afterCreate=%d", numNamespaces, baseline, afterCreate)
	}

	// Shutdown must stop all broadcaster goroutines and be idempotent.
	m.Shutdown()
	m.Shutdown()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+2 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Errorf("goroutine leak after Manager.Shutdown(): baseline=%d afterCreate=%d afterShutdown=%d", baseline, afterCreate, runtime.NumGoroutine())
}
