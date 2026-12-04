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

package address

import "sync"

// Holder reserves an IP address on the first call to Hold, and releases that
// reservation on Release. Creating a Holder calls no API: an address is only reserved
// if Hold is called. Create Holders with NewHolder; their methods are safe for
// concurrent use.
type Holder struct {
	mu   sync.Mutex
	hold func() (HoldResult, error)
	done bool
	res  HoldResult
	err  error
}

// NewHolder returns a Holder that reserves the address with hold, on the first call to
// Hold. hold returns the reserved IP and how to release it; a nil HoldResult.Release
// means that there is nothing to release.
func NewHolder(hold func() (HoldResult, error)) *Holder {
	return &Holder{hold: hold}
}

// Hold reserves the address on its first call and returns the same result, or error, on
// every later call. The returned result has no Release: only Holder.Release releases the
// reservation.
func (h *Holder) Hold() (HoldResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.done {
		h.res, h.err = h.hold()
		h.done = true
	}
	return h.result(), h.err
}

// result returns the result of hold without its Release. h.mu must be held.
func (h *Holder) result() HoldResult {
	res := h.res
	res.Release = nil
	return res
}

// Held reports whether Hold was called and succeeded and, if so, returns its result
// without Release, as Hold does. It keeps reporting the result after Release.
func (h *Holder) Held() (HoldResult, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.done || h.err != nil {
		return HoldResult{}, false
	}
	return h.result(), true
}

// Release releases the address reserved by Hold, at most once. It does nothing if Hold
// wasn't called, failed, or was already released. Call it after the last Hold.
func (h *Holder) Release() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.done || h.err != nil || h.res.Release == nil {
		return nil
	}
	release := h.res.Release
	h.res.Release = nil
	return release()
}
