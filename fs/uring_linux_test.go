// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fs

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanwen/go-fuse/v3/fuse"
	"github.com/hanwen/go-fuse/v3/posixtest"
)

var ioUringVariants = map[string]*fuse.IoUringOptions{
	"entries":    {},
	"pool":       {PoolBuffers: 2},
	"registered": {RegisterBuffers: true},
	"zerocopy":   {ZeroCopy: true},
	"async":      {Async: true},
	"zc-async":   {ZeroCopy: true, Async: true},
}

func newIoUringTestCase(t *testing.T, opts *testOptions) *testCase {
	tc := newTestCase(t, opts)
	if tc.server.KernelSettings().Flags64()&fuse.CAP_OVER_IO_URING == 0 {
		t.Skip("kernel does not offer CAP_OVER_IO_URING")
	}
	if opts.ioUring.PoolBuffers > 0 || opts.ioUring.RegisterBuffers || opts.ioUring.ZeroCopy {
		if tc.server.KernelSettings().Flags64()&fuse.CAP_HAS_IO_URING_BUFPOOL == 0 {
			t.Skip("kernel does not offer CAP_HAS_IO_URING_BUFPOOL")
		}
		if opts.ioUring.ZeroCopy && os.Geteuid() != 0 {
			t.Skip("zero-copy needs CAP_SYS_ADMIN")
		}
	}
	return tc
}

func checkIoUringUsed(t *testing.T, tc *testCase) {
	if d := tc.server.DebugData(); !strings.Contains(d, "io_uring") {
		t.Errorf("io_uring not used: %s", d)
	}
}

func TestIoUringPosix(t *testing.T) {
	for vnm, ur := range ioUringVariants {
		t.Run(vnm, func(t *testing.T) {
			for nm, fn := range posixtest.All {
				t.Run(nm, func(t *testing.T) {
					tc := newIoUringTestCase(t, &testOptions{
						suppressDebug: true,
						attrCache:     true,
						entryCache:    true,
						enableLocks:   true,
						ioUring:       ur,
					})
					fn(t, tc.mntDir)
					checkIoUringUsed(t, tc)
				})
			}
		})
	}
}

func TestIoUringReadWrite(t *testing.T) {
	for vnm, ur := range ioUringVariants {
		t.Run(vnm, func(t *testing.T) {
			tc := newIoUringTestCase(t, &testOptions{
				ioUring: ur,
				// READ and WRITE should reach us.
				disabledCaps: fuse.CAP_PASSTHROUGH,
			})
			want := bytes.Repeat([]byte("0123456789abcdef"), 1<<16)
			fn := filepath.Join(tc.mntDir, "file")
			if err := os.WriteFile(fn, want, 0644); err != nil {
				t.Fatal(err)
			}
			orig, err := os.ReadFile(filepath.Join(tc.origDir, "file"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(orig, want) {
				t.Fatalf("backing file differs")
			}
			// Not cached in the kernel, so it is READ from us.
			tc.writeOrig("file2", string(want), 0644)
			got, err := os.ReadFile(filepath.Join(tc.mntDir, "file2"))
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("ReadFile: %d, %v, equal %v", len(got), err, bytes.Equal(got, want))
			}
			checkIoUringUsed(t, tc)
			if ur.ZeroCopy && strings.Contains(tc.server.DebugData(), "zero-copy: 0") {
				t.Errorf("zero-copy not used: %s", tc.server.DebugData())
			}
		})
	}
}

func TestIoUringRemount(t *testing.T) {
	for vnm, ur := range ioUringVariants {
		t.Run(vnm, func(t *testing.T) {
			for i := range 20 {
				t.Run(fmt.Sprint(i), func(t *testing.T) {
					tc := newIoUringTestCase(t, &testOptions{
						suppressDebug: true,
						ioUring:       ur,
						disabledCaps:  fuse.CAP_PASSTHROUGH,
					})
					tc.writeOrig("file", "hello", 0644)
					if _, err := os.ReadFile(filepath.Join(tc.mntDir, "file")); err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}
