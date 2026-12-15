// Copyright 2026 The Memory Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build (wasip1 || wasip2) && wasm

package memory // import "modernc.org/memory"

import (
	"os"
	"sync"
	"unsafe"
)

// wasip1 has no mmap. Regions are carved from the Go heap and kept alive by
// the live table until unmap. Go's collector does not move heap objects, so
// the addresses handed out stay valid.
const pageSizeLog = 16

// canCarve is false: a region is released whole, never as a sub-range.
const canCarve = false

// mmapGranularity is pageSize: every request is rounded to pageSize.
const mmapGranularity = pageSize

var (
	osPageMask = osPageSize - 1
	osPageSize = os.Getpagesize()

	liveMu sync.Mutex
	live   = map[uintptr][]byte{}
)

// pageSize aligned.
func mmap(size int) (uintptr, int, error) {
	size = roundup(size, pageSize)
	b := make([]byte, size+pageSize)
	p := uintptr(unsafe.Pointer(&b[0]))
	a := roundup(int(p), pageSize) // p fits in 64 bits; roundup on int is safe on wasm
	addr := uintptr(a)
	liveMu.Lock()
	live[addr] = b
	liveMu.Unlock()
	return addr, size, nil
}

func unmap(addr uintptr, size int) error {
	liveMu.Lock()
	defer liveMu.Unlock()
	if _, ok := live[addr]; !ok {
		return os.ErrInvalid
	}
	delete(live, addr)
	return nil
}
