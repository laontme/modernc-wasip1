// Copyright 2026 The Memory Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build (wasip1 || wasip2) && wasm

package memory // import "modernc.org/memory"

// canDecommit is false: wasip1 offers no way to return pages to the host.
const canDecommit = false

func decommit(uintptr, int) {}

func recommit(uintptr, int) error { return nil }
