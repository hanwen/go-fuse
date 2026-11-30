// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
)

const uringDefaultEntries = 8

type uringConfig struct {
	fuseFd          int
	entries         int
	bufSize         int
	pool            bool
	poolBuffers     int
	registerBuffers bool
	zeroCopy        bool
	noAffinity      bool
	async           bool
}

// uringServer is the io_uring transport of a Server.
type uringServer struct {
	queues []*uringQueue

	// running is cleared by Server.Stop; requests that arrive then
	// are parked.
	running  atomic.Bool
	inflight atomic.Int64
	idle     chan struct{}
}

// requestBegin accounts for a request that is about to be served. It
// returns false if the server is stopped.
func (u *uringServer) requestBegin() bool {
	u.inflight.Add(1)
	if !u.running.Load() {
		u.requestsDone(1)
		return false
	}
	return true
}

// requestsDone is called when the replies of n requests are submitted.
func (u *uringServer) requestsDone(n int) {
	if n == 0 {
		return
	}
	if u.inflight.Add(-int64(n)) == 0 && !u.running.Load() {
		select {
		case u.idle <- struct{}{}:
		default:
		}
	}
}

// waitIdle waits until all requests are answered. The caller has
// cleared running.
func (u *uringServer) waitIdle(ctx context.Context) error {
	for u.inflight.Load() != 0 {
		select {
		case <-u.idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// numPossibleCPUs returns the kernel's num_possible_cpus(), the
// number of FUSE queues.
func numPossibleCPUs() (int, error) {
	b, err := os.ReadFile("/sys/devices/system/cpu/possible")
	if err != nil {
		return 0, err
	}
	total := 0
	for _, part := range strings.Split(strings.TrimSpace(string(b)), ",") {
		lo, hi, ok := strings.Cut(part, "-")
		if !ok {
			hi = lo
		}
		l, err := strconv.Atoi(lo)
		if err != nil {
			return 0, err
		}
		h, err := strconv.Atoi(hi)
		if err != nil {
			return 0, err
		}
		total += h - l + 1
	}
	return total, nil
}

func (s *Server) uringNegotiated() bool {
	return s.opts.IoUring != nil && s.conn.out.Flags64()&CAP_OVER_IO_URING != 0
}

// uringStart starts the io_uring transport, or resumes it after Stop.
// If setting up io_uring fails, requests keep coming from /dev/fuse.
func (s *Server) uringStart() {
	if !s.uringNegotiated() {
		return
	}
	u := &s.uring
	u.running.Store(true)
	if u.queues != nil {
		for _, q := range u.queues {
			q.wake()
		}
		return
	}
	u.idle = make(chan struct{}, 1)
	if err := s.uringSetup(); err != nil {
		s.opts.Logger.Printf("io_uring: %v; using /dev/fuse", err)
		s.uringClose()
	}
}

func (s *Server) uringSetup() error {
	o := s.opts.IoUring
	nq, err := numPossibleCPUs()
	if err != nil {
		return err
	}
	cfg := &uringConfig{
		entries:         o.Entries,
		poolBuffers:     o.PoolBuffers,
		registerBuffers: o.RegisterBuffers,
		zeroCopy:        o.ZeroCopy,
		noAffinity:      o.NoCPUAffinity,
		async:           o.Async,
	}
	if cfg.entries <= 0 {
		cfg.entries = uringDefaultEntries
	}
	cfg.pool = cfg.poolBuffers > 0 || cfg.registerBuffers || cfg.zeroCopy
	if cfg.pool {
		if s.conn.in.Flags64()&CAP_HAS_IO_URING_BUFPOOL == 0 {
			return fmt.Errorf("kernel has no buffer pools")
		}
		if cfg.poolBuffers <= 0 {
			cfg.poolBuffers = cfg.entries
		}
	}
	// The kernel's max_payload_sz.
	out := &s.conn.out
	cfg.bufSize = max(_FUSE_MIN_READ_BUFFER, int(out.MaxWrite), int(out.MaxPages)*syscall.Getpagesize())

	if err := s.fuseFD.withFD(func(fd int) { cfg.fuseFd = fd }); err != nil {
		return err
	}

	ready := make(chan error, nq)
	for qid := 0; qid < nq; qid++ {
		q := &uringQueue{
			srv:      s,
			qid:      qid,
			cfg:      cfg,
			wakeFd:   -1,
			bounceFd: -1,
			exited:   make(chan struct{}),
		}
		s.uring.queues = append(s.uring.queues, q)
		go q.run(ready)
	}
	var errs []error
	for range nq {
		if err := <-ready; err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// uringStop makes the queues park new requests, and waits for
// requests being served.
func (s *Server) uringStop(ctx context.Context) error {
	u := &s.uring
	if u.queues == nil {
		return nil
	}
	u.running.Store(false)
	return u.waitIdle(ctx)
}

// uringClose waits for requests being served, and closes the
// queues. Requests that are parked are not answered.
func (s *Server) uringClose() {
	if s.uring.queues == nil {
		return
	}
	s.uring.running.Store(false)
	s.uring.waitIdle(context.Background())
	for _, q := range s.uring.queues {
		q.close()
	}
	s.uring.queues = nil
}

func (s *Server) uringDebugData() string {
	var enters, cqes, zc uint64
	for _, q := range s.uring.queues {
		enters += q.enters.Load()
		cqes += q.cqes.Load()
		zc += q.zeroCopies.Load()
	}
	if len(s.uring.queues) == 0 {
		return ""
	}
	return fmt.Sprintf(" io_uring queues: %d enters: %d completions: %d zero-copy: %d", len(s.uring.queues), enters, cqes, zc)
}
