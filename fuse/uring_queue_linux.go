// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A uringQueue serves one FUSE queue (the kernel has one per possible
// CPU) through an io_uring owned by a locked OS thread. The thread
// submits all SQEs, and runs the handlers. Handlers that run in their
// own goroutine pass the entry back through q.done.

const (
	uringKindFuse = 1 + iota
	uringKindWake
	uringKindZeroCopy
	uringKindSetup
)

func uringUserData(kind int, idx int) uint64 {
	return uint64(kind)<<32 | uint64(uint32(idx))
}

// Index of the buffer pool in the registered buffer table. Zero-copy
// slots of entries follow it.
const uringPoolBufIndex = 0

type uringEnt struct {
	q   *uringQueue
	idx int

	hdr *fuseUringReqHeader
	iov [2]syscall.Iovec

	// payload is where the kernel put the request payload, and
	// reads the reply arguments.
	payload []byte

	req requestAlloc

	outSize int

	// zeroCopy is set if the request data is in the zero-copy
	// slot of the entry rather than in payload.
	zeroCopy bool

	// For a zero-copy READ, what to put into the zero-copy slot.
	zcFd   int
	zcOff  int64
	zcSize int

	freeBuf []byte
}

type uringQueue struct {
	srv  *Server
	qid  int
	ring *ioUring
	cfg  *uringConfig

	ents    []uringEnt
	hdrMem  []byte
	dataMem []byte

	// bounce holds zero-copy data that is not in a file: one
	// slot of bufSize per entry, in a memfd, so io_uring can
	// copy between it and the zero-copy slots.
	bounceFd  int
	bounceMem []byte

	mu   sync.Mutex
	done []*uringEnt

	sleeping atomic.Bool
	closing  atomic.Bool
	wakeFd   int
	wakeBuf  [8]byte

	// parked are requests that arrived while the server was
	// stopped. Only used by the ring thread.
	parked []*uringEnt
	// live counts entries with a command in the kernel.
	live int

	enters     atomic.Uint64
	cqes       atomic.Uint64
	zeroCopies atomic.Uint64

	exited chan struct{}
}

func (q *uringQueue) zeroCopyIndex(e *uringEnt) uint16 {
	return uint16(1 + e.idx)
}

// run sets up the queue, and serves it until close. It reports setup
// errors on ready.
func (q *uringQueue) run(ready chan<- error) {
	// The thread is never unlocked, so it exits with the
	// goroutine, rather than going back to the scheduler pinned
	// to a CPU.
	runtime.LockOSThread()
	defer close(q.exited)

	if !q.cfg.noAffinity {
		var set unix.CPUSet
		set.Set(q.qid)
		// The CPU may be offline; then don't pin.
		unix.SchedSetaffinity(0, &set)
	}
	if err := q.setup(); err != nil {
		q.release()
		ready <- err
		return
	}
	ready <- nil
	q.loop()
	// Closing the ring cancels the commands in the kernel.
	q.release()
}

func mmapAnon(size int) ([]byte, error) {
	if size == 0 {
		return nil, nil
	}
	return unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
}

func (q *uringQueue) setup() error {
	cfg := q.cfg
	n := cfg.entries
	sqEntries := uint32(2*n + 4)
	ring, err := newIoUring(sqEntries, 2*sqEntries,
		_IORING_SETUP_SQE128|_IORING_SETUP_SINGLE_ISSUER|_IORING_SETUP_DEFER_TASKRUN|
			_IORING_SETUP_COOP_TASKRUN|_IORING_SETUP_NO_SQARRAY)
	if err != nil {
		return err
	}
	q.ring = ring

	hdrSize := int(unsafe.Sizeof(fuseUringReqHeader{}))
	if q.hdrMem, err = mmapAnon(n * hdrSize); err != nil {
		return err
	}
	dataBufs := n
	if cfg.pool {
		dataBufs = cfg.poolBuffers
	}
	if q.dataMem, err = mmapAnon(dataBufs * cfg.bufSize); err != nil {
		return err
	}
	if q.wakeFd, err = unix.Eventfd(0, unix.EFD_CLOEXEC); err != nil {
		return err
	}

	q.ents = make([]uringEnt, n)
	for i := range q.ents {
		e := &q.ents[i]
		e.q = q
		e.idx = i
		e.hdr = (*fuseUringReqHeader)(unsafe.Pointer(&q.hdrMem[i*hdrSize]))
		e.iov[0] = syscall.Iovec{Base: &q.hdrMem[i*hdrSize]}
		e.iov[0].SetLen(hdrSize)
		if !cfg.pool {
			e.payload = q.dataMem[i*cfg.bufSize : (i+1)*cfg.bufSize]
			e.iov[1] = syscall.Iovec{Base: &e.payload[0]}
			e.iov[1].SetLen(len(e.payload))
		}
	}

	if cfg.registerBuffers || cfg.zeroCopy {
		if err := ring.registerSparseBuffers(uint32(1 + n)); err != nil {
			return fmt.Errorf("register buffers: %w", err)
		}
		if cfg.registerBuffers {
			if err := ring.updateBuffer(uringPoolBufIndex, q.dataMem); err != nil {
				return fmt.Errorf("register pool: %w", err)
			}
		}
	}
	if cfg.zeroCopy {
		fd, err := unix.MemfdCreate("go-fuse-bounce", unix.MFD_CLOEXEC)
		if err != nil {
			return err
		}
		q.bounceFd = fd
		sz := n * cfg.bufSize
		if err := unix.Ftruncate(fd, int64(sz)); err != nil {
			return err
		}
		if q.bounceMem, err = unix.Mmap(fd, 0, sz, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED); err != nil {
			return err
		}
	}

	if cfg.pool {
		var flags uint64
		if cfg.zeroCopy {
			flags = _FUSE_URING_ZERO_COPY
		}
		if err := q.setupCmd(_FUSE_IO_URING_CMD_ADD_QUEUE, func(c *fuseUringCmdReq) {
			c.Flags = flags
		}); err != nil {
			return fmt.Errorf("ADD_QUEUE: %w", err)
		}
		if err := q.setupCmd(_FUSE_IO_URING_CMD_ADD_BUFPOOL, func(c *fuseUringCmdReq) {
			c.BufpoolUaddr = uint64(uintptr(unsafe.Pointer(&q.dataMem[0])))
			c.BufpoolLen = uint32(len(q.dataMem))
		}); err != nil {
			return fmt.Errorf("ADD_BUFPOOL: %w", err)
		}
	}

	for i := range q.ents {
		if err := q.submitRegister(&q.ents[i]); err != nil {
			return err
		}
	}
	if err := q.armWake(); err != nil {
		return err
	}
	if _, err := ring.enter(0, 0); err != nil {
		return err
	}
	// Errors from REGISTER show up as completions.
	if err := q.reap(); err != nil {
		return err
	}
	if q.live == 0 {
		return fmt.Errorf("REGISTER failed")
	}
	return nil
}

func (q *uringQueue) fillCmd(sqe *ioUringSqe, op uint32) *fuseUringCmdReq {
	sqe.Opcode = _IORING_OP_URING_CMD
	sqe.Fd = int32(q.cfg.fuseFd)
	sqe.Off = uint64(op)
	if q.cfg.registerBuffers && op != _FUSE_IO_URING_CMD_ADD_QUEUE {
		sqe.OpFlags = _IORING_URING_CMD_FIXED
		sqe.BufIndex = uringPoolBufIndex
	}
	c := sqe.fuseCmd()
	c.Qid = uint16(q.qid)
	return c
}

// setupCmd runs a queue setup command synchronously.
func (q *uringQueue) setupCmd(op uint32, fill func(*fuseUringCmdReq)) error {
	sqe, err := q.ring.getSqe()
	if err != nil {
		return err
	}
	fill(q.fillCmd(sqe, op))
	sqe.UserData = uringUserData(uringKindSetup, 0)
	if _, err := q.ring.enter(1, 0); err != nil {
		return err
	}
	cqe := q.ring.peekCqe()
	if cqe == nil {
		return fmt.Errorf("no completion")
	}
	res := cqe.Res
	q.ring.advanceCq()
	if res < 0 {
		return syscall.Errno(-res)
	}
	return nil
}

func (q *uringQueue) submitRegister(e *uringEnt) error {
	sqe, err := q.ring.getSqe()
	if err != nil {
		return err
	}
	c := q.fillCmd(sqe, _FUSE_IO_URING_CMD_REGISTER)
	if q.cfg.zeroCopy {
		c.setZeroCopyBufIndex(q.zeroCopyIndex(e))
	}
	sqe.Addr = uint64(uintptr(unsafe.Pointer(&e.iov[0])))
	sqe.Len = 2
	sqe.UserData = uringUserData(uringKindFuse, e.idx)
	q.live++
	return nil
}

func (q *uringQueue) submitCommit(e *uringEnt) error {
	sqe, err := q.ring.getSqe()
	if err != nil {
		return err
	}
	c := q.fillCmd(sqe, _FUSE_IO_URING_CMD_COMMIT_AND_FETCH)
	c.CommitId = e.hdr.RingEntInOut.CommitId
	sqe.UserData = uringUserData(uringKindFuse, e.idx)
	return nil
}

func (q *uringQueue) armWake() error {
	sqe, err := q.ring.getSqe()
	if err != nil {
		return err
	}
	sqe.Opcode = _IORING_OP_READ
	sqe.Fd = int32(q.wakeFd)
	sqe.Addr = uint64(uintptr(unsafe.Pointer(&q.wakeBuf[0])))
	sqe.Len = uint32(len(q.wakeBuf))
	sqe.UserData = uringUserData(uringKindWake, 0)
	return nil
}

// wake makes the ring thread return from io_uring_enter.
func (q *uringQueue) wake() {
	if q.wakeFd < 0 {
		return
	}
	var one [8]byte
	binary.NativeEndian.PutUint64(one[:], 1)
	syscall.Write(q.wakeFd, one[:])
}

// complete is called by handlers to hand an entry back.
func (q *uringQueue) complete(e *uringEnt) {
	q.mu.Lock()
	q.done = append(q.done, e)
	q.mu.Unlock()
	if q.sleeping.Load() && q.sleeping.CompareAndSwap(true, false) {
		q.wake()
	}
}

func (q *uringQueue) loop() {
	var done []*uringEnt
	for {
		q.mu.Lock()
		done, q.done = q.done, done[:0]
		q.mu.Unlock()
		finished := 0
		for _, e := range done {
			if q.reply(e) {
				finished++
			}
		}
		q.srv.uring.requestsDone(finished)

		if q.closing.Load() {
			return
		}
		if q.srv.uring.running.Load() && len(q.parked) > 0 {
			parked := q.parked
			q.parked = nil
			for _, e := range parked {
				q.dispatch(e)
			}
		}

		q.sleeping.Store(true)
		q.mu.Lock()
		wait := len(q.done) == 0
		q.mu.Unlock()
		var err error
		if wait {
			_, err = q.ring.enter(1, 0)
			q.enters.Add(1)
		} else if q.ring.pending() > 0 {
			_, err = q.ring.enter(0, _IORING_ENTER_GETEVENTS)
			q.enters.Add(1)
		}
		q.sleeping.Store(false)
		if err != nil {
			q.srv.opts.Logger.Printf("io_uring queue %d: %v", q.qid, err)
			return
		}
		if err := q.reap(); err != nil {
			q.srv.opts.Logger.Printf("io_uring queue %d: %v", q.qid, err)
			return
		}
	}
}

func (q *uringQueue) reap() error {
	for {
		cqe := q.ring.peekCqe()
		if cqe == nil {
			return nil
		}
		kind := int(cqe.UserData >> 32)
		idx := int(uint32(cqe.UserData))
		res := cqe.Res
		q.ring.advanceCq()
		q.cqes.Add(1)

		switch kind {
		case uringKindWake:
			if !q.closing.Load() {
				if err := q.armWake(); err != nil {
					return err
				}
			}
		case uringKindFuse:
			e := &q.ents[idx]
			if res < 0 {
				q.live--
				if res != -int32(syscall.ENOTCONN) && res != -int32(syscall.ECANCELED) {
					q.srv.opts.Logger.Printf("io_uring queue %d: entry %d: %v", q.qid, idx, syscall.Errno(-res))
				}
				continue
			}
			if q.closing.Load() {
				// Nobody will answer.
				q.live--
				continue
			}
			q.received(e)
		case uringKindZeroCopy:
			q.zeroCopyDone(&q.ents[idx], res)
		}
	}
}

// received starts serving the request in e.
func (q *uringQueue) received(e *uringEnt) {
	io := &e.hdr.RingEntInOut
	e.zeroCopy = io.Flags&_FUSE_URING_ENT_ZERO_COPY != 0
	if q.cfg.pool {
		e.payload = q.dataMem[io.Offset : int(io.Offset)+q.cfg.bufSize]
	}

	inHdr := (*InHeader)(unsafe.Pointer(&e.hdr.InOut[0]))
	if e.zeroCopy && inHdr.Opcode == _OP_WRITE {
		// Copy the data out of the zero-copy slot, so the
		// handler can see it.
		sqe, err := q.ring.getSqe()
		if err != nil {
			q.srv.opts.Logger.Printf("io_uring: %v", err)
			return
		}
		sqe.Opcode = _IORING_OP_WRITE_FIXED
		sqe.Fd = int32(q.bounceFd)
		sqe.Off = uint64(e.idx * q.cfg.bufSize)
		sqe.Len = io.PayloadSz
		sqe.BufIndex = q.zeroCopyIndex(e)
		sqe.UserData = uringUserData(uringKindZeroCopy, e.idx)
		return
	}
	q.dispatch(e)
}

func (q *uringQueue) dispatch(e *uringEnt) {
	if !q.srv.uring.requestBegin() {
		q.parked = append(q.parked, e)
		return
	}
	op := (*InHeader)(unsafe.Pointer(&e.hdr.InOut[0])).Opcode
	if q.cfg.async || op == _OP_SETLKW {
		// SETLKW waits for other requests, which may
		// come to this queue.
		go q.serve(e)
		return
	}
	if q.srv.opts.SingleThreaded {
		q.srv.requestProcessingMu.Lock()
	}
	q.handle(e)
	if q.srv.opts.SingleThreaded {
		q.srv.requestProcessingMu.Unlock()
	}
	if q.reply(e) {
		q.srv.uring.requestsDone(1)
	}
}

func (q *uringQueue) zeroCopyDone(e *uringEnt, res int32) {
	q.zeroCopies.Add(1)
	inHdr := (*InHeader)(unsafe.Pointer(&e.hdr.InOut[0]))
	if inHdr.Opcode == _OP_WRITE {
		if res < 0 || uint32(res) != e.hdr.RingEntInOut.PayloadSz {
			q.srv.opts.Logger.Printf("io_uring: zero-copy WRITE: got %d", res)
			e.req.status = EIO
			q.commitError(e, EIO)
			return
		}
		q.dispatch(e)
		return
	}

	// READ
	req := &e.req
	n := int(res)
	if res < 0 {
		req.status = syscall.Errno(-res)
		n = 0
	}
	req.serializeHeader(n)
	copy(e.hdr.InOut[:sizeOfOutHeader], req.outHeaderBuf)
	e.hdr.RingEntInOut.PayloadSz = uint32(n)
	if err := q.submitCommit(e); err != nil {
		q.srv.opts.Logger.Printf("io_uring: %v", err)
	}
	q.srv.uring.requestsDone(1)
}

func (q *uringQueue) commitError(e *uringEnt, code syscall.Errno) {
	o := (*OutHeader)(unsafe.Pointer(&e.hdr.InOut[0]))
	o.Unique = (*InHeader)(unsafe.Pointer(&e.hdr.InOut[0])).Unique
	o.Status = -int32(code)
	o.Length = uint32(sizeOfOutHeader)
	e.hdr.RingEntInOut.PayloadSz = 0
	if err := q.submitCommit(e); err != nil {
		q.srv.opts.Logger.Printf("io_uring: %v", err)
	}
}

// reply sends the reply that a handler left in e. It returns false
// if the reply needs a zero-copy transfer first.
func (q *uringQueue) reply(e *uringEnt) bool {
	if e.zcSize > 0 {
		sqe, err := q.ring.getSqe()
		if err != nil {
			q.srv.opts.Logger.Printf("io_uring: %v", err)
			return true
		}
		sqe.Opcode = _IORING_OP_READ_FIXED
		sqe.Fd = int32(e.zcFd)
		sqe.Off = uint64(e.zcOff)
		sqe.Len = uint32(e.zcSize)
		sqe.BufIndex = q.zeroCopyIndex(e)
		sqe.UserData = uringUserData(uringKindZeroCopy, e.idx)
		e.zcSize = 0
		return false
	}
	if err := q.submitCommit(e); err != nil {
		q.srv.opts.Logger.Printf("io_uring: %v", err)
	}
	return true
}

// serve runs the handler for the request in e. It runs in its own
// goroutine.
func (q *uringQueue) serve(e *uringEnt) {
	s := q.srv
	if s.opts.SingleThreaded {
		s.requestProcessingMu.Lock()
		defer s.requestProcessingMu.Unlock()
	}
	q.handle(e)
	q.complete(e)
}

func (q *uringQueue) handle(e *uringEnt) {
	s := q.srv
	req := &e.req
	req.clear()
	ringIO := &e.hdr.RingEntInOut

	inHdrSize := int(unsafe.Sizeof(InHeader{}))
	n := copy(req.smallInputBuf[:], e.hdr.InOut[:inHdrSize])
	n += copy(req.smallInputBuf[n:], e.hdr.OpIn[:])
	h, inSize, outSize, outPayloadSize, code := parseRequest(req.smallInputBuf[:n], s.conn.out.Flags64())
	req.status = code
	if code != OK && code != ENOSYS {
		s.opts.Logger.Printf("parseRequest: %v", code)
	}
	if code == OK {
		req.inputBuf = req.smallInputBuf[:inSize]
		payloadSize := int(ringIO.PayloadSz)
		if e.zeroCopy {
			req.inPayload = q.bounceMem[e.idx*q.cfg.bufSize:][:payloadSize]
		} else {
			req.inPayload = e.payload[:payloadSize]
		}
		req.extendInput(int(h.InputSize))
		req.status = req.splitExt(&req.extInline)
	} else {
		req.inputBuf = req.smallInputBuf[:inHdrSize]
	}

	req.outHeaderBuf = req.outHeaderInline[:]
	req.outDataBuf = req.outDataInline[:outSize]
	clear(req.outHeaderBuf)
	clear(req.outDataBuf)
	e.outSize = outSize

	// The reply goes after the opcode specific output data.
	var direct []byte
	if outPayloadSize > 0 && req.status == OK {
		if len(req.inPayload) == 0 && !e.zeroCopy && outSize+outPayloadSize <= len(e.payload) {
			direct = e.payload[outSize : outSize+outPayloadSize]
			req.outPayload = direct
		} else {
			req.outPayload = s.buffers.AllocBuffer(uint32(outPayloadSize))
			e.freeBuf = req.outPayload
		}
	}

	s.protocolServer.handleRequest(h, &req.request)
	q.fillReply(e, direct)
	if e.freeBuf != nil {
		s.buffers.FreeBuffer(e.freeBuf)
		e.freeBuf = nil
	}
}

// fillReply puts the reply into the ring buffers.
func (q *uringQueue) fillReply(e *uringEnt, direct []byte) {
	req := &e.req
	n := 0
	if req.status == OK && req.readResult != nil {
		rr := req.readResult
		req.readResult = nil
		if e.zeroCopy {
			if fdr, ok := rr.(seekableResult); ok {
				fd, off, sz := fdr.Seekable()
				e.zcFd, e.zcOff, e.zcSize = int(fd), off, sz
				req.outPayload = nil
				// zeroCopyDone serializes the header.
				return
			}
			var code syscall.Errno
			req.outPayload, code = rr.Bytes(req.outPayload)
			rr.Done()
			if code != OK {
				req.status = code
			} else if len(req.outPayload) > 0 {
				off := e.idx * q.cfg.bufSize
				m := copy(q.bounceMem[off:off+q.cfg.bufSize], req.outPayload)
				e.zcFd, e.zcOff, e.zcSize = q.bounceFd, int64(off), m
				req.outPayload = nil
				return
			}
		} else {
			sz := rr.Size()
			if q.cfg.bufSize-e.outSize < sz {
				sz = q.cfg.bufSize - e.outSize
			}
			var code syscall.Errno
			n, code = readIntoIov(rr, [][]byte{e.payload[e.outSize : e.outSize+sz]})
			if code == EIO {
				// Not a vectored result.
				var b []byte
				b, code = rr.Bytes(req.outPayload)
				n = copy(e.payload[e.outSize:], b)
			}
			rr.Done()
			if code != OK {
				req.status = code
				n = 0
			}
		}
	} else if req.status == OK && len(req.outPayload) > 0 {
		if e.zeroCopy {
			off := e.idx * q.cfg.bufSize
			m := copy(q.bounceMem[off:off+q.cfg.bufSize], req.outPayload)
			e.zcFd, e.zcOff, e.zcSize = q.bounceFd, int64(off), m
			req.outPayload = nil
			return
		}
		if len(direct) > 0 && &direct[0] == &req.outPayload[0] {
			n = len(req.outPayload)
		} else if e.outSize+len(req.outPayload) <= len(e.payload) {
			n = copy(e.payload[e.outSize:], req.outPayload)
		} else {
			req.status = ERANGE
		}
	}
	req.serializeHeader(n)
	payloadSize := 0
	if req.status == OK {
		payloadSize = copy(e.payload, req.outDataBuf) + n
	}
	copy(e.hdr.InOut[:sizeOfOutHeader], req.outHeaderBuf)
	e.hdr.RingEntInOut.PayloadSz = uint32(payloadSize)
}

func (q *uringQueue) release() {
	if q.ring != nil {
		q.ring.close()
		q.ring = nil
	}
	for _, m := range [][]byte{q.hdrMem, q.dataMem, q.bounceMem} {
		if m != nil {
			unix.Munmap(m)
		}
	}
	q.hdrMem, q.dataMem, q.bounceMem = nil, nil, nil
	if q.bounceFd >= 0 {
		syscall.Close(q.bounceFd)
		q.bounceFd = -1
	}
}

func (q *uringQueue) close() {
	q.closing.Store(true)
	q.wake()
	<-q.exited
	if q.wakeFd >= 0 {
		syscall.Close(q.wakeFd)
		q.wakeFd = -1
	}
}
