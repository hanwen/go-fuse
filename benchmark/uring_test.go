// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build linux

package benchmark

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v3/fs"
	"github.com/hanwen/go-fuse/v3/fuse"
	"golang.org/x/sys/unix"
)

// The io_uring benchmarks compare the FUSE transports on a loopback
// file system. Passthrough is off, so all requests reach the server.
// Run them as root, in a VM with fuse.enable_uring=1:
//
//	kernel/run.bash <kernel> benchmark -- -test.run='^$' -test.bench=Transport
//
// Besides time, they report the CPU time of the process (client and
// server) and context switches per operation, and the io_uring
// completions per io_uring_enter call.

type transport struct {
	name  string
	uring *fuse.IoUringOptions
}

var transports = []transport{
	{"dev", nil},
	{"uring", &fuse.IoUringOptions{}},
	{"uring-async", &fuse.IoUringOptions{Async: true}},
	{"uring-noaff", &fuse.IoUringOptions{NoCPUAffinity: true}},
	{"uring-pool", &fuse.IoUringOptions{PoolBuffers: 2}},
	{"uring-reg", &fuse.IoUringOptions{RegisterBuffers: true}},
	{"uring-zc", &fuse.IoUringOptions{ZeroCopy: true}},
}

// directNode opens files with FOPEN_DIRECT_IO, so every read and
// write is a request, of the size the client asked for.
type directNode struct {
	fs.LoopbackNode
}

var _ = (fs.NodeOpener)((*directNode)(nil))

func (n *directNode) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	fh, fl, errno := n.LoopbackNode.Open(ctx, flags)
	return fh, fl | fuse.FOPEN_DIRECT_IO, errno
}

type transportMount struct {
	srv  *fuse.Server
	orig string
	mnt  string
}

func mountTransport(b *testing.B, tr transport) *transportMount {
	if os.Geteuid() != 0 {
		b.Skip("needs root")
	}
	m := &transportMount{
		orig: b.TempDir(),
		mnt:  b.TempDir(),
	}
	root := &fs.LoopbackRoot{
		Path: m.orig,
		NewNode: func(r *fs.LoopbackRoot, parent *fs.Inode, name string, st *syscall.Stat_t) fs.InodeEmbedder {
			return &directNode{fs.LoopbackNode{RootData: r}}
		},
	}
	root.RootNode = &directNode{fs.LoopbackNode{RootData: root}}
	var st syscall.Stat_t
	if err := syscall.Stat(m.orig, &st); err != nil {
		b.Fatal(err)
	}
	root.Dev = uint64(st.Dev)

	zero := time.Duration(0)
	opts := &fs.Options{
		AttrTimeout:  &zero,
		EntryTimeout: &zero,
	}
	opts.IoUring = tr.uring
	opts.DisabledCapabilities = fuse.CAP_PASSTHROUGH
	opts.DisableSplice = false
	srv, err := fs.Mount(m.mnt, root.RootNode, opts)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { srv.Unmount() })
	m.srv = srv
	if tr.uring != nil {
		k := srv.KernelSettings().Flags64()
		if k&fuse.CAP_OVER_IO_URING == 0 {
			b.Skip("no CAP_OVER_IO_URING; boot with fuse.enable_uring=1")
		}
		if (tr.uring.PoolBuffers > 0 || tr.uring.RegisterBuffers || tr.uring.ZeroCopy) &&
			k&fuse.CAP_HAS_IO_URING_BUFPOOL == 0 {
			b.Skip("no CAP_HAS_IO_URING_BUFPOOL")
		}
		if !strings.Contains(srv.DebugData(), "io_uring") {
			b.Fatalf("io_uring not set up: %s", srv.DebugData())
		}
	}
	return m
}

var debugDataRE = regexp.MustCompile(`(enters|completions|zero-copy): (\d+)`)

func uringCounters(srv *fuse.Server) map[string]float64 {
	r := map[string]float64{}
	for _, m := range debugDataRE.FindAllStringSubmatch(srv.DebugData(), -1) {
		v, _ := strconv.ParseFloat(m[2], 64)
		r[m[1]] = v
	}
	return r
}

type usage struct {
	cpu  time.Duration
	csw  int64
	uctr map[string]float64
}

func measure(srv *fuse.Server) usage {
	var ru unix.Rusage
	unix.Getrusage(unix.RUSAGE_SELF, &ru)
	return usage{
		cpu:  time.Duration(ru.Utime.Nano() + ru.Stime.Nano()),
		csw:  ru.Nvcsw + ru.Nivcsw,
		uctr: uringCounters(srv),
	}
}

func report(b *testing.B, srv *fuse.Server, start usage, ops int) {
	end := measure(srv)
	b.ReportMetric(float64((end.cpu-start.cpu).Nanoseconds())/float64(ops), "cpu-ns/op")
	b.ReportMetric(float64(end.csw-start.csw)/float64(ops), "csw/op")
	if enters := end.uctr["enters"] - start.uctr["enters"]; enters > 0 {
		b.ReportMetric((end.uctr["completions"]-start.uctr["completions"])/enters, "cqe/enter")
	}
}

// BenchmarkTransportStat measures LOOKUP round trips: depth
// goroutines stat files in a loop.
func BenchmarkTransportStat(b *testing.B) {
	for _, tr := range transports {
		if tr.uring != nil && (tr.uring.ZeroCopy || tr.uring.RegisterBuffers) {
			// Same as the pool for metadata.
			continue
		}
		for _, depth := range []int{1, 4, 16, 64} {
			b.Run(fmt.Sprintf("%s/depth=%d", tr.name, depth), func(b *testing.B) {
				m := mountTransport(b, tr)
				const files = 64
				for i := range files {
					if err := os.WriteFile(filepath.Join(m.orig, fmt.Sprint(i)), nil, 0644); err != nil {
						b.Fatal(err)
					}
				}
				var names []string
				for i := range files {
					names = append(names, filepath.Join(m.mnt, fmt.Sprint(i)))
				}

				start := measure(m.srv)
				b.ResetTimer()
				var wg sync.WaitGroup
				per := (b.N + depth - 1) / depth
				for w := range depth {
					wg.Add(1)
					go func() {
						defer wg.Done()
						var st syscall.Stat_t
						for j := range per {
							if err := syscall.Stat(names[(w+j)%files], &st); err != nil {
								b.Error(err)
								return
							}
						}
					}()
				}
				wg.Wait()
				b.StopTimer()
				report(b, m.srv, start, per*depth)
			})
		}
	}
}

func benchmarkTransportIO(b *testing.B, write bool) {
	const fileSize = 64 << 20
	for _, tr := range transports {
		for _, bs := range []int{4 << 10, 128 << 10} {
			for _, depth := range []int{1, 4} {
				b.Run(fmt.Sprintf("%s/bs=%dk/depth=%d", tr.name, bs>>10, depth), func(b *testing.B) {
					m := mountTransport(b, tr)
					content := make([]byte, fileSize)
					for i := range content {
						content[i] = byte(i)
					}
					if err := os.WriteFile(filepath.Join(m.orig, "file"), content, 0644); err != nil {
						b.Fatal(err)
					}
					flags := os.O_RDONLY
					if write {
						flags = os.O_WRONLY
					}
					f, err := os.OpenFile(filepath.Join(m.mnt, "file"), flags, 0)
					if err != nil {
						b.Fatal(err)
					}
					defer f.Close()

					b.SetBytes(int64(bs))
					start := measure(m.srv)
					b.ResetTimer()
					var wg sync.WaitGroup
					per := (b.N + depth - 1) / depth
					blocks := fileSize / bs
					for w := range depth {
						wg.Add(1)
						go func() {
							defer wg.Done()
							buf := make([]byte, bs)
							for j := range per {
								off := int64(((w*per + j) % blocks) * bs)
								var n int
								var err error
								if write {
									n, err = f.WriteAt(buf, off)
								} else {
									n, err = f.ReadAt(buf, off)
								}
								if err != nil || n != bs {
									b.Errorf("I/O: %d, %v", n, err)
									return
								}
							}
						}()
					}
					wg.Wait()
					b.StopTimer()
					report(b, m.srv, start, per*depth)
					if tr.uring != nil && tr.uring.ZeroCopy && uringCounters(m.srv)["zero-copy"] == 0 {
						b.Errorf("zero-copy not used")
					}
				})
			}
		}
	}
}

// BenchmarkTransportRead measures direct I/O READ throughput. The
// backing file is in the page cache.
func BenchmarkTransportRead(b *testing.B) {
	benchmarkTransportIO(b, false)
}

// BenchmarkTransportWrite measures direct I/O WRITE throughput.
func BenchmarkTransportWrite(b *testing.B) {
	benchmarkTransportIO(b, true)
}

func procStatusKiB(field string) float64 {
	data, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(l, field+":"); ok {
			v, _ := strconv.ParseFloat(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 64)
			return v
		}
	}
	return 0
}

// BenchmarkTransportMemory measures the memory that a mount takes,
// before and after reading a file through it. The time is that of a
// mount, read and unmount.
func BenchmarkTransportMemory(b *testing.B) {
	for _, tr := range transports {
		b.Run(tr.name, func(b *testing.B) {
			var rss, rssUsed, pinned float64
			for range b.N {
				before := procStatusKiB("VmRSS")
				m := mountTransport(b, tr)
				rss += procStatusKiB("VmRSS") - before
				pinned += procStatusKiB("VmPin")
				os.WriteFile(filepath.Join(m.orig, "file"), make([]byte, 4<<20), 0644)
				os.ReadFile(filepath.Join(m.mnt, "file"))
				rssUsed += procStatusKiB("VmRSS") - before
				m.srv.Unmount()
				m.srv.Wait()
			}
			b.ReportMetric(rss/float64(b.N), "rss-KiB")
			b.ReportMetric(rssUsed/float64(b.N), "rss-used-KiB")
			b.ReportMetric(pinned/float64(b.N), "pinned-KiB")
		})
	}
}
