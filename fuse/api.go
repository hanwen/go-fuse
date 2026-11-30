// Copyright 2016 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package fuse provides APIs to implement filesystems in
// userspace in terms of raw FUSE protocol.
//
// A filesystem is implemented by implementing its server that provides a
// RawFileSystem interface. Typically the server embeds
// NewDefaultRawFileSystem() and implements only subset of filesystem methods:
//
//	type MyFS struct {
//		fuse.RawFileSystem
//		...
//	}
//
//	func NewMyFS() *MyFS {
//		return &MyFS{
//			RawFileSystem: fuse.NewDefaultRawFileSystem(),
//			...
//		}
//	}
//
//	// Mkdir implements "mkdir" request handler.
//	//
//	// For other requests - not explicitly implemented by MyFS - ENOSYS
//	// will be typically returned to client.
//	func (fs *MyFS) Mkdir(...) {
//		...
//	}
//
// Then the filesystem can be mounted and served to a client (typically OS
// kernel) by creating Server:
//
//	fs := NewMyFS() // implements RawFileSystem
//	fssrv, err := fuse.NewServer(fs, mountpoint, &fuse.MountOptions{...})
//	if err != nil {
//		...
//	}
//
// and letting the server do its work:
//
//	// either synchronously - .Serve() blocks until the filesystem is unmounted.
//	fssrv.Serve()
//
//	// or in the background - .Serve() is spawned in another goroutine, but
//	// before interacting with fssrv from current context we have to wait
//	// until the filesystem mounting is complete.
//	go fssrv.Serve()
//	err = fssrv.WaitMount()
//	if err != nil {
//		...
//	}
//
// The server will serve clients by dispatching their requests to the
// filesystem implementation and conveying responses back. For example "mkdir"
// FUSE request dispatches to call
//
//	fs.Mkdir(*MkdirIn, ..., *EntryOut)
//
// "stat" to call
//
//	fs.GetAttr(*GetAttrIn, *AttrOut)
//
// etc. Please refer to RawFileSystem documentation for details.
//
// Typically, each call of the API happens in its own
// goroutine, so take care to make the file system thread-safe.
//
// Be careful when you access the FUSE mount from the same process. An access can
// tie up two OS threads (one on the request side and one on the FUSE server side).
// This can deadlock if there is no free thread to handle the FUSE server side.
// Run your program with GOMAXPROCS=1 to make the problem easier to reproduce,
// see https://github.com/hanwen/go-fuse/issues/261 for an example of that
// problem.
//
// # Higher level interfaces
//
// As said above this packages provides way to implement filesystems in terms of
// raw FUSE protocol.
//
// Package github.com/hanwen/go-fuse/v3/fs provides way to implement
// filesystems in terms of paths and/or inodes.
//
// # Mount styles
//
// The NewServer() handles mounting the filesystem, which
// involves opening `/dev/fuse` and calling the
// `mount(2)` syscall. The latter needs root permissions.
// This is handled in one of three ways:
//
// 1) go-fuse opens `/dev/fuse` and executes the `fusermount`
// setuid-root helper to call `mount(2)` for us. This is the default.
// Does not need root permissions but needs `fusermount` installed.
//
// 2) If `MountOptions.DirectMount` is set, or if `fusermount` is not
// installed, go-fuse calls `mount(2)` itself.
// Needs root permissions, but works without `fusermount`.
//
// 3) If `mountPoint` has the magic `/dev/fd/N` syntax, it means that that a
// privileged parent process:
//
// * Opened /dev/fuse
//
// * Called mount(2) on a real mountpoint directory that we don't know about
//
// * Inherited the fd to /dev/fuse to us
//
// * Informs us about the fd number via /dev/fd/N
//
// This magic syntax originates from libfuse [1] and allows the FUSE server to
// run without any privileges and without needing `fusermount`, as the parent
// process performs all privileged operations.
//
// The "privileged parent" is usually a container manager like Singularity [2],
// but for testing, it can also be  the `mount.fuse3` helper with the
// `drop_privileges,setuid=$USER` flags. Example below for gocryptfs:
//
//	$ sudo mount.fuse3 "/usr/local/bin/gocryptfs#/tmp/cipher" /tmp/mnt -o drop_privileges,setuid=$USER
//
// [1] https://github.com/libfuse/libfuse/commit/64e11073b9347fcf9c6d1eea143763ba9e946f70
//
// [2] https://sylabs.io/guides/3.7/user-guide/bind_paths_and_mounts.html#fuse-mounts
//
// # Aborting a file system
//
// A caller that has an open file in a buggy or crashed FUSE
// filesystem will be hung. The easiest way to clean up this situation
// is through the fusectl filesystem. By writing into
// /sys/fs/fuse/connection/$ID/abort, reads from the FUSE device fail,
// and all callers receive ENOTCONN (transport endpoint not connected)
// on their pending syscalls.  The FUSE connection ID can be found as
// the Dev field in the Stat_t result for a file in the mount.
package fuse

import (
	"context"
	"log"
	"syscall"
)

// Types for users to implement.

// The result of Read is an array of bytes, but for performance
// reasons, we can also return data as a file-descriptor/offset/size
// tuple.  If the backing store for a file is another filesystem, this
// reduces the amount of copying between the kernel and the FUSE
// server.  The ReadResult interface captures both cases.
type ReadResult interface {
	// Returns the raw bytes for the read, possibly using the
	// passed buffer. The buffer should be larger than the return
	// value from Size.
	Bytes(buf []byte) ([]byte, syscall.Errno)

	// Size returns how many bytes this return value takes at most.
	Size() int

	// Done() is called after sending the data to the kernel.
	Done()
}

// IoUringOptions configures FUSE-over-io_uring. The kernel has a
// queue for each possible CPU. Each queue has its own io_uring,
// served by a thread that is pinned to the CPU. See
// docs/io_uring.md.
//
// EXPERIMENTAL: not subject to API stability.
type IoUringOptions struct {
	// Entries is the number of requests that each queue can
	// hold. The default is 8.
	Entries int

	// PoolBuffers, if positive, makes each queue share this many
	// payload buffers between its entries, rather than having a
	// buffer for each entry. It needs CAP_HAS_IO_URING_BUFPOOL.
	// Each buffer holds MaxWrite bytes.
	PoolBuffers int

	// RegisterBuffers registers the buffer pool with io_uring, so
	// the kernel pins it once, rather than for every request. The
	// pool counts against RLIMIT_MEMLOCK. It implies a buffer
	// pool, of Entries buffers if PoolBuffers is not set.
	RegisterBuffers bool

	// ZeroCopy lets the kernel give the server direct access to
	// the data of READ and WRITE requests on files opened with
	// FOPEN_IO_URING_ZERO_COPY. A READ whose ReadResult is from a
	// file descriptor (ReadResultFd) is then copied straight
	// from that file into the reader's pages. Other READ and
	// WRITE data takes an extra copy. ZeroCopy needs
	// CAP_SYS_ADMIN, and implies a buffer pool.
	ZeroCopy bool

	// NoCPUAffinity disables pinning the thread serving a queue
	// to its CPU.
	NoCPUAffinity bool

	// Async runs each request handler in its own goroutine.
	// By default, the thread that serves a queue runs the
	// handlers itself, which saves two thread switches for each
	// request, but then a handler that blocks also blocks the
	// other requests from its CPU, and a handler that waits for
	// another request from the same CPU deadlocks.
	Async bool
}

type MountOptions struct {
	AllowOther bool

	// Options are the options passed as -o string to fusermount.
	Options []string

	// MaxBackground controls the maximum number of allowed backgruond
	// asynchronous I/O requests.
	//
	// If unset, the default is _DEFAULT_BACKGROUND_TASKS, 12.
	// Concurrency for synchronous I/O is not limited.
	MaxBackground int

	// MaxInflightRequestBytes controls the number of bytes used for
	// request structs and input buffers checked out by go-fuse. This
	// includes buffers used by readers waiting on the kernel and requests
	// being processed concurrently.
	//
	// It also applies to requests that do not expect a reply, such as
	// FORGET and BATCH_FORGET. If unset, it defaults to math.MaxInt. If
	// set smaller than the bytes needed for a single request, one request
	// is still allowed through.
	MaxInflightRequestBytes int

	// CongestionThreshold is the in-flight async-request count at which
	// the kernel marks the FUSE backing-dev as congested, throttling new
	// submissions. It corresponds to
	// /sys/fs/fuse/connections/<id>/congestion_threshold.
	//
	// If 0, go-fuse falls back to the kernel-FUSE convention of
	// 3/4 * MaxBackground. The value is silently clamped by the kernel
	// to MaxBackground if it is set higher.
	CongestionThreshold int

	// MaxWrite is the max size for read and write requests. If 0, use
	// go-fuse default (currently 128 kiB).
	// This number is internally capped at MAX_KERNEL_WRITE (higher values don't make
	// sense).
	//
	// Non-direct-io reads are mostly served via kernel readahead, which is
	// additionally subject to the MaxReadAhead limit.
	//
	// Implementation notes:
	//
	// There's four values the Linux kernel looks at when deciding the request size:
	// * MaxWrite, passed via InitOut.MaxWrite. Limits the WRITE size.
	// * max_read, passed via a string mount option. Limits the READ size.
	//   go-fuse sets max_read equal to MaxWrite.
	//   You can see the current max_read value in /proc/self/mounts .
	// * MaxPages, passed via InitOut.MaxPages. In Linux 4.20 and later, the value
	//   can go up to 1 MiB and go-fuse calculates the MaxPages value acc.
	//   to MaxWrite, rounding up.
	//   On older kernels, the value is fixed at 128 kiB and the
	//   passed value is ignored. No request can be larger than MaxPages, so
	//   READ and WRITE are effectively capped at MaxPages.
	// * MaxReadAhead, passed via InitOut.MaxReadAhead.
	MaxWrite int

	// MaxReadAhead is the max read ahead size to use. It controls how much data the
	// kernel reads in advance to satisfy future read requests from applications.
	// How much exactly is subject to clever heuristics in the kernel
	// (see https://git.kernel.org/pub/scm/linux/kernel/git/torvalds/linux.git/tree/mm/readahead.c?h=v6.2-rc5#n375
	// if you are brave) and hence also depends on the kernel version.
	//
	// If 0, use kernel default. This number is capped at the kernel maximum
	// (128 kiB on Linux) and cannot be larger than MaxWrite.
	//
	// MaxReadAhead only affects buffered reads (=non-direct-io), but even then, the
	// kernel can and does send larger reads to satisfy read reqests from applications
	// (up to MaxWrite or VM_READAHEAD_PAGES=128 kiB, whichever is less).
	MaxReadAhead int

	// IgnoreSecurityLabels, if set, makes security related xattr
	// requests return NO_DATA without passing through the
	// user defined filesystem. You should only set this if you
	// file system implements extended attributes, and you are not
	// interested in security labels.
	IgnoreSecurityLabels bool // ignoring labels should be provided as a fusermount mount option.

	// RememberInodes, if set, makes go-fuse never forget inodes.
	// This may be useful for NFS.
	RememberInodes bool

	// FsName is the name of the filesystem, shown in "df -T"
	// and friends (as the first column, "Filesystem").
	FsName string

	// Name is the "fuse.<name>" suffix, shown in "df -T" and friends
	// (as the second column, "Type")
	Name string

	// SingleThreaded, if set, wraps the file system in a single-threaded
	// locking wrapper.
	SingleThreaded bool

	// DisableXAttrs, if set, returns ENOSYS for Getxattr, Setxattr and
	// Removexattr calls, so the kernel does not issue any Xattr operations
	// at all.
	DisableXAttrs bool

	// Debug, if set, enables verbose debugging information.
	Debug bool

	// Logger, if set, is an alternate log sink for debug statements.
	//
	// To increase signal/noise ratio Go-FUSE uses abbreviations in its debug log
	// output. Here is how to read it:
	//
	// - `iX` means `inode X`;
	// - `gX` means `generation X`;
	// - `tA` and `tE` means timeout for attributes and directory entry correspondingly;
	// - `[<off> +<size>)` means data range from `<off>` inclusive till `<off>+<size>` exclusive;
	// - `Xb` means `X bytes`.
	// - `pX` means the request originated from PID `x`. 0 means the request originated from the kernel.
	//
	// Every line is prefixed with either `rx <unique>` (receive from kernel) or `tx <unique>` (send to kernel)
	//
	// Example debug log output:
	//
	//     rx 2: LOOKUP i1 [".wcfs"] 6b p5874
	//     tx 2:     OK, {i3 g2 tE=1s tA=1s {M040755 SZ=0 L=0 1000:1000 B0*0 i0:3 A 0.000000 M 0.000000 C 0.000000}}
	//     rx 3: LOOKUP i3 ["zurl"] 5b p5874
	//     tx 3:     OK, {i4 g3 tE=1s tA=1s {M0100644 SZ=33 L=1 1000:1000 B0*0 i0:4 A 0.000000 M 0.000000 C 0.000000}}
	//     rx 4: OPEN i4 {O_RDONLY,0x8000} p5874
	//     tx 4:     38=function not implemented, {Fh 0 }
	//     rx 5: READ i4 {Fh 0 [0 +4096)  L 0 RDONLY,0x8000} p5874
	//     tx 5:     OK,  33b data "file:///"...
	//     rx 6: GETATTR i4 {Fh 0} p5874
	//     tx 6:     OK, {tA=1s {M0100644 SZ=33 L=1 1000:1000 B0*0 i0:4 A 0.000000 M 0.000000 C 0.000000}}
	//     rx 7: FLUSH i4 {Fh 0} p5874
	//     tx 7:     OK
	//     rx 8: LOOKUP i1 ["head"] 5b p5874
	//     tx 8:     OK, {i5 g4 tE=1s tA=1s {M040755 SZ=0 L=0 1000:1000 B0*0 i0:5 A 0.000000 M 0.000000 C 0.000000}}
	//     rx 9: LOOKUP i5 ["bigfile"] 8b p5874
	//     tx 9:     OK, {i6 g5 tE=1s tA=1s {M040755 SZ=0 L=0 1000:1000 B0*0 i0:6 A 0.000000 M 0.000000 C 0.000000}}
	//     rx 10: FLUSH i4 {Fh 0} p5874
	//     tx 10:     OK
	//     rx 11: GETATTR i1 {Fh 0} p5874
	//     tx 11:     OK, {tA=1s {M040755 SZ=0 L=1 1000:1000 B0*0 i0:1 A 0.000000 M 0.000000 C 0.000000}}
	Logger *log.Logger

	// EnableLocks, if set, asks the kernel to forward file locks to FUSE
	// When used, you must implement the GetLk/SetLk/SetLkw methods.
	EnableLocks bool

	// EnableSymlinkCaching, if set, makes the kernel cache all Readlink return values.
	// The filesystem must use content notification to force the
	// kernel to issue a new Readlink call.
	EnableSymlinkCaching bool

	// ExplicitDataCacheControl, if set, asks the kernel not to do automatic
	// data cache invalidation. The filesystem is fully responsible for
	// invalidating data cache.
	ExplicitDataCacheControl bool

	// SyncRead disables the CAP_ASYNC_READ capability.  The
	// kernel then only sends one read request per file handle at
	// a time, and orders the requests by offset.  This is useful
	// if reading out of order or concurrently is expensive for
	// (example: Amazon Cloud Drive).
	//
	// If unset, multiple concurrent reads may be issued to
	// service userspace requests and kernel readahead.
	//
	// See the comment to FUSE_CAP_ASYNC_READ in
	// https://github.com/libfuse/libfuse/blob/master/include/fuse_common.h
	// for more details.
	SyncRead bool

	// DirectMount, if set, makes go-fuse first attempt to use syscall.Mount instead of
	// fusermount to mount the filesystem. This will not update /etc/mtab
	// but might be needed if fusermount is not available.
	// Unmounting does not depend on it; see Mount.Unmount.
	DirectMount bool

	// DirectMountStrict, if set, is like DirectMount but no fallback to fusermount is
	// performed. If both DirectMount and DirectMountStrict are set,
	// DirectMountStrict wins.
	DirectMountStrict bool

	// DirectMountFlags are the mountflags passed to syscall.Mount. If zero, the
	// default value used by fusermount are used: syscall.MS_NOSUID|syscall.MS_NODEV.
	//
	// If you actually *want* zero flags, pass syscall.MS_MGC_VAL, which is ignored
	// by the kernel. See `man 2 mount` for details about MS_MGC_VAL.
	DirectMountFlags uintptr

	// EnableAcl, if set, enables kernel ACL support.
	//
	// See the comments to FUSE_CAP_POSIX_ACL
	// in https://github.com/libfuse/libfuse/blob/master/include/fuse_common.h
	// for details.
	EnableAcl bool

	// DisableReadDirPlus, if set, disables the ReadDirPlus capability so
	// ReadDir is used instead. Simple directory queries (i.e. 'ls' without
	// '-l') can be faster with ReadDir, as no per-file stat calls are needed.
	DisableReadDirPlus bool

	// DisableSplice, if set, disables splicing from files to the FUSE device.
	DisableSplice bool

	// IoUring, if set, makes the server use FUSE-over-io_uring
	// (Linux 6.14+) for requests, if the kernel offers it
	// (CAP_OVER_IO_URING). Otherwise, requests are read from
	// /dev/fuse.
	//
	// EXPERIMENTAL: not subject to API stability.
	IoUring *IoUringOptions

	// PanicHandler is called if an FS routine panics. The handler
	// should return a nonzero status. If not set, the default is
	// to print a stack trace and return EIO.
	PanicHandler func(any) syscall.Errno

	// InitHandler, if set, is called with the reply to the
	// kernel's INIT request after RawFileSystem.Init, and may
	// modify it. See RawFileSystem.Init for the limits.
	InitHandler func(in *InitIn, out *InitOut)

	// MaxStackDepth is the maximum stacking depth for passthrough files.
	// If unset, the default is 1.
	MaxStackDepth int

	// IDMappedMount, if set, enables an ID-mapped mount if the Kernel supports
	// it.
	//
	// An ID-mapped mount allows the device to be mounted on the system with the
	// IDs remapped (via mount_setattr, move_mount syscalls) to those of the
	// user on the local system.
	//
	// Enabling this flag automatically sets the "default_permissions" mount
	// option. This is required by FUSE to delegate the UID/GID-based permission
	// checks to the kernel. For requests that create new inodes, FUSE will send
	// the mapped UID/GIDs. For all other requests, FUSE will send "-1".
	IDMappedMount bool

	// DisabledCapabilities is a bitmask, containing capablities
	// (the CAP_* bitmasks) that must be disabled for the entire
	// mount.
	DisabledCapabilities uint64

	// ExtraCapabilities is a bitmask of capabilities which
	// must be enabled in addition to the defaults.
	ExtraCapabilities uint64
}

// Conn is the connection with the kernel, as negotiated by the INIT
// request (struct fuse_conn in the kernel). It is passed to
// RawFileSystem.OnConnect, and the file system may keep it for later
// use.
type Conn struct {
	in      InitIn
	out     InitOut
	notify  *Notify
	backing *Backing
}

// In returns the INIT request from the kernel.
func (c *Conn) In() InitIn {
	return c.in
}

// Out returns the reply to INIT, as sent to the kernel.
func (c *Conn) Out() InitOut {
	return c.out
}

// Notify returns the notifications to the kernel. OnConnect may replace
// its functions, eg. to wrap them for metrics or testing; the Server
// methods (EntryNotify, etc.) dispatch through the same struct. It
// can be used once OnConnect has returned, but not from within OnConnect.
func (c *Conn) Notify() *Notify {
	return c.notify
}

// Backing returns the calls for managing backing files. OnConnect may
// replace its functions, like for Notify.
func (c *Conn) Backing() *Backing {
	return c.backing
}

// RawFileSystem is an interface close to the FUSE wire protocol.
//
// Unless you really know what you are doing, you should not implement
// this, but rather the interfaces associated with
// fs.InodeEmbedder. The details of getting interactions with open
// files, renames, and threading right etc. are somewhat tricky and
// not very interesting.
//
// Each FUSE request results in a corresponding method called by Server.
// Several calls may be made simultaneously, because the server typically calls
// each method in separate goroutine.
//
// A null implementation is provided by NewDefaultRawFileSystem.
//
// After a successful FUSE API call returns, you may not read input or
// write output data: for performance reasons, memory is reused for
// following requests, and reading/writing the request data will lead
// to race conditions.  If you spawn a background routine from a FUSE
// API call, any incoming request data it wants to reference should be
// copied over. The `ctx` argument may be retained.
//
// If a FS operation is interrupted, `ctx` is canceled. The fileystem
// can honor this request by returning EINTR. Interrupts occur if the
// process accessing the file system receives any signal that is not
// ignored. In particular, the Go runtime uses signals to manage
// goroutine preemption, so Go programs under load naturally
// generate interupt opcodes when they access a FUSE filesystem.
type RawFileSystem interface {
	String() string

	// Lookup is called by the kernel when the VFS wants to know
	// about a file inside a directory. Many lookup calls can
	// occur in parallel, but only one call happens for each (dir,
	// name) pair.
	Lookup(ctx context.Context, header *InHeader, name string, out *EntryOut) (status syscall.Errno)

	// Forget is called when the kernel discards entries from its
	// dentry cache. This happens on unmount, deletion, and when
	// the kernel is short on memory. Since it is not guaranteed
	// to occur at any moment, and since there is no return value,
	// Forget should not do I/O, as there is no channel to report
	// back I/O errors.
	Forget(nodeid, nlookup uint64)

	// Attributes.
	GetAttr(ctx context.Context, input *GetAttrIn, out *AttrOut) (code syscall.Errno)
	SetAttr(ctx context.Context, input *SetAttrIn, out *AttrOut) (code syscall.Errno)

	// Modifying structure.
	Mknod(ctx context.Context, input *MknodIn, name string, out *EntryOut) (code syscall.Errno)
	Mkdir(ctx context.Context, input *MkdirIn, name string, out *EntryOut) (code syscall.Errno)
	Unlink(ctx context.Context, header *InHeader, name string) (code syscall.Errno)
	Rmdir(ctx context.Context, header *InHeader, name string) (code syscall.Errno)
	Rename(ctx context.Context, input *RenameIn, oldName string, newName string) (code syscall.Errno)
	Link(ctx context.Context, input *LinkIn, filename string, out *EntryOut) (code syscall.Errno)

	Symlink(ctx context.Context, header *InHeader, pointedTo string, linkName string, out *EntryOut) (code syscall.Errno)
	Readlink(ctx context.Context, header *InHeader) (out []byte, code syscall.Errno)
	Access(ctx context.Context, input *AccessIn) (code syscall.Errno)

	// Extended attributes.

	// GetXAttr reads an extended attribute, and should return the
	// number of bytes. If the buffer is too small, return ERANGE,
	// with the required buffer size.
	GetXAttr(ctx context.Context, header *InHeader, attr string, dest []byte) (sz uint32, code syscall.Errno)

	// ListXAttr lists extended attributes as '\0' delimited byte
	// slice, and return the number of bytes. If the buffer is too
	// small, return ERANGE, with the required buffer size.
	ListXAttr(ctx context.Context, header *InHeader, dest []byte) (uint32, syscall.Errno)

	// SetAttr writes an extended attribute.
	SetXAttr(ctx context.Context, input *SetXAttrIn, attr string, data []byte) syscall.Errno

	// RemoveXAttr removes an extended attribute.
	RemoveXAttr(ctx context.Context, header *InHeader, attr string) (code syscall.Errno)

	// File handling.
	Create(ctx context.Context, input *CreateIn, name string, out *CreateOut) (code syscall.Errno)
	Tmpfile(ctx context.Context, input *CreateIn, out *CreateOut) (code syscall.Errno)
	Open(ctx context.Context, input *OpenIn, out *OpenOut) (status syscall.Errno)
	Read(ctx context.Context, input *ReadIn, buf []byte) (ReadResult, syscall.Errno)
	Lseek(ctx context.Context, in *LseekIn, out *LseekOut) syscall.Errno

	// File locking
	GetLk(ctx context.Context, input *LkIn, out *LkOut) (code syscall.Errno)
	SetLk(ctx context.Context, input *LkIn) (code syscall.Errno)
	SetLkw(ctx context.Context, input *LkIn) (code syscall.Errno)

	// Release and ReleaseDir drop a file handle returned by a successful
	// Open/Create or OpenDir. The kernel ignores the result and sends no
	// credentials, so the Caller in ctx is zero, and ctx is normally only
	// canceled when the connection goes away.
	Release(ctx context.Context, input *ReleaseIn)
	Write(ctx context.Context, input *WriteIn, data []byte) (written uint32, code syscall.Errno)

	// Writev is called for WRITE. On ENOSYS fallback to Write
	Writev(ctx context.Context, input *WriteIn, data [][]byte) (written uint32, code syscall.Errno)
	CopyFileRange(ctx context.Context, input *CopyFileRangeIn) (written uint32, code syscall.Errno)
	Ioctl(ctx context.Context, input *IoctlIn, inbuf []byte, output *IoctlOut, outbuf []byte) (code syscall.Errno)

	Flush(ctx context.Context, input *FlushIn) syscall.Errno
	Fsync(ctx context.Context, input *FsyncIn) (code syscall.Errno)
	Fallocate(ctx context.Context, input *FallocateIn) (code syscall.Errno)

	// Directory handling
	OpenDir(ctx context.Context, input *OpenIn, out *OpenOut) (status syscall.Errno)
	ReadDir(ctx context.Context, input *ReadIn, out *DirEntryList) syscall.Errno
	ReadDirPlus(ctx context.Context, input *ReadIn, out *DirEntryList) syscall.Errno
	ReleaseDir(ctx context.Context, input *ReleaseIn)
	FsyncDir(ctx context.Context, input *FsyncIn) (code syscall.Errno)

	StatFs(ctx context.Context, input *InHeader, out *StatfsOut) (code syscall.Errno)

	Statx(ctx context.Context, input *StatxIn, out *StatxOut) (code syscall.Errno)
	// Init is called with the kernel's INIT request and the
	// proposed reply, and may modify the reply before it is sent.
	// Major and Minor cannot be changed, flags are limited to
	// those the kernel offered, and MaxWrite and MaxPages can
	// only be lowered. It is only called when a new connection
	// is negotiated.
	Init(in *InitIn, out *InitOut)

	// OnConnect is called when the connection with the kernel has
	// been negotiated, after Init and MountOptions.InitHandler,
	// and before any request other than INIT is served. See Conn.
	OnConnect(*Conn)

	// Called once, after processing the last request: when the
	// kernel sends DESTROY, or when the Server shuts down.
	OnUnmount()
}
