// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fs

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
)

// TestNotifyExpireEntryKeepsDentry checks that FUSE_EXPIRE_ONLY leaves
// the dentry hashed, unlike a plain FUSE_NOTIFY_INVAL_ENTRY.
func TestNotifyExpireEntryKeepsDentry(t *testing.T) {
	tc := newTestCase(t, &testOptions{attrCache: true, entryCache: true})

	if err := os.Mkdir(tc.origDir+"/dir", 0755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	f, err := os.Open(tc.mntDir + "/dir")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()

	deleted := func() bool {
		link, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
		if err != nil {
			t.Fatalf("Readlink: %v", err)
		}
		return strings.HasSuffix(link, " (deleted)")
	}

	root := tc.loopback.EmbeddedInode()
	errno := root.NotifyExpireEntry("dir")
	if errno == syscall.ENOSYS {
		t.Skip("kernel does not support CAP_HAS_EXPIRE_ONLY")
	}
	if errno != 0 {
		t.Fatalf("NotifyExpireEntry: %v", errno)
	}
	if deleted() {
		t.Fatal("NotifyExpireEntry unhashed dentry")
	}

	if errno := root.NotifyEntry("dir"); errno != 0 {
		t.Fatalf("NotifyEntry: %v", errno)
	}
	if !deleted() {
		t.Fatal("NotifyEntry did not unhash dentry")
	}
}

func TestIncEpochNotify(t *testing.T) {
	tc := newTestCase(t, &testOptions{attrCache: true, entryCache: true})

	tc.writeOrig("file", "hello", 0644)
	fn := tc.mntDir + "/file"
	if _, err := os.Lstat(fn); err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if err := os.Remove(tc.origDir + "/file"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Lstat(fn); err != nil {
		t.Fatalf("Lstat after backing remove should hit the cache: %v", err)
	}

	errno := tc.server.IncEpochNotify()
	if errno == syscall.ENOSYS {
		t.Skip("kernel does not support FUSE_NOTIFY_INC_EPOCH")
	}
	if errno != 0 {
		t.Fatalf("IncEpochNotify: %v", errno)
	}
	if _, err := os.Lstat(fn); !os.IsNotExist(err) {
		t.Fatalf("Lstat after IncEpochNotify: got %v, want ENOENT", err)
	}
}
