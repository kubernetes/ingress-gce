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

package address_test

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/ingress-gce/pkg/l4/address"
)

func TestHolderHold(t *testing.T) {
	t.Parallel()
	errHold := errors.New("hold failed")

	testCases := []struct {
		desc string
		res  address.HoldResult
		err  error
	}{
		{
			desc: "hold succeeds",
			res:  address.HoldResult{IP: "1.2.3.4", Managed: address.IPAddrManaged, Release: func() error { return nil }},
		},
		{
			desc: "hold fails",
			err:  errHold,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			calls := 0
			h := address.NewHolder(func() (address.HoldResult, error) {
				calls++
				return tc.res, tc.err
			})

			want := tc.res
			want.Release = nil
			for i := range 2 {
				res, err := h.Hold()
				if !errors.Is(err, tc.err) {
					t.Errorf("Hold() call %d error = %v, want %v", i+1, err, tc.err)
				}
				// cmp only considers funcs equal when both are nil: res must have no Release.
				if diff := cmp.Diff(want, res); diff != "" {
					t.Errorf("Hold() call %d returned an unexpected result (-want +got):\n%s", i+1, diff)
				}
			}
			if calls != 1 {
				t.Errorf("Hold() called hold %d times, want 1", calls)
			}
		})
	}
}

func TestHolderHeld(t *testing.T) {
	t.Parallel()
	held := address.HoldResult{IP: "1.2.3.4", Managed: address.IPAddrManaged}

	testCases := []struct {
		desc     string
		hold     bool
		holdErr  error
		release  bool
		wantRes  address.HoldResult
		wantHeld bool
	}{
		{desc: "never held", hold: false},
		{desc: "hold failed", hold: true, holdErr: errors.New("hold failed")},
		{desc: "held", hold: true, wantRes: held, wantHeld: true},
		{desc: "held and released", hold: true, release: true, wantRes: held, wantHeld: true},
	}
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			h := address.NewHolder(func() (address.HoldResult, error) {
				return address.HoldResult{IP: held.IP, Managed: held.Managed, Release: func() error { return nil }}, tc.holdErr
			})
			if tc.hold {
				_, _ = h.Hold()
			}
			if tc.release {
				if err := h.Release(); err != nil {
					t.Fatalf("Release() returned error %v, want nil", err)
				}
			}

			res, gotHeld := h.Held()
			if gotHeld != tc.wantHeld {
				t.Errorf("Held() = _, %v, want %v", gotHeld, tc.wantHeld)
			}
			// cmp only considers funcs equal when both are nil: res must have no Release.
			if diff := cmp.Diff(tc.wantRes, res); diff != "" {
				t.Errorf("Held() returned an unexpected result (-want +got):\n%s", diff)
			}
		})
	}
}

func TestHolderConcurrent(t *testing.T) {
	t.Parallel()
	var holdCalls, releaseCalls atomic.Int32
	h := address.NewHolder(func() (address.HoldResult, error) {
		holdCalls.Add(1)
		return address.HoldResult{
			IP: "1.2.3.4",
			Release: func() error {
				releaseCalls.Add(1)
				return nil
			},
		}, nil
	})

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if res, err := h.Hold(); err != nil || res.IP != "1.2.3.4" {
				t.Errorf("Hold() = %+v, %v, want IP 1.2.3.4, nil", res, err)
			}
		})
	}
	wg.Wait()
	if got := holdCalls.Load(); got != 1 {
		t.Errorf("concurrent Hold() called hold %d times, want 1", got)
	}

	for range 10 {
		wg.Go(func() {
			if err := h.Release(); err != nil {
				t.Errorf("Release() = %v, want nil", err)
			}
		})
	}
	wg.Wait()
	if got := releaseCalls.Load(); got != 1 {
		t.Errorf("concurrent Release() called release %d times, want 1", got)
	}
}

func TestHolderRelease(t *testing.T) {
	t.Parallel()
	errRelease := errors.New("release failed")

	testCases := []struct {
		desc         string
		hold         bool
		holdErr      error
		releaseErr   error
		nilRelease   bool
		wantReleases int
		wantErr      error
	}{
		{desc: "never held", hold: false, wantReleases: 0},
		{desc: "hold failed", hold: true, holdErr: errors.New("hold failed"), wantReleases: 0},
		{desc: "held", hold: true, wantReleases: 1},
		{desc: "held, release fails", hold: true, releaseErr: errRelease, wantReleases: 1, wantErr: errRelease},
		{desc: "held, nothing to release", hold: true, nilRelease: true, wantReleases: 0},
	}
	// Each case releases twice: only the first Release releases.
	for _, tc := range testCases {
		t.Run(tc.desc, func(t *testing.T) {
			t.Parallel()
			releases := 0
			h := address.NewHolder(func() (address.HoldResult, error) {
				res := address.HoldResult{IP: "1.2.3.4"}
				if !tc.nilRelease {
					res.Release = func() error {
						releases++
						return tc.releaseErr
					}
				}
				return res, tc.holdErr
			})
			if tc.hold {
				_, _ = h.Hold()
			}

			if err := h.Release(); !errors.Is(err, tc.wantErr) {
				t.Errorf("Release() = %v, want %v", err, tc.wantErr)
			}
			if err := h.Release(); err != nil {
				t.Errorf("second Release() = %v, want nil", err)
			}
			if releases != tc.wantReleases {
				t.Errorf("Release() twice released %d times, want %d", releases, tc.wantReleases)
			}
		})
	}
}
