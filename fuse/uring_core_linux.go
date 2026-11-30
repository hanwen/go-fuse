// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import (
	"fmt"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Minimal io_uring support, from include/uapi/linux/io_uring.h.

const (
	_IORING_SETUP_CQSIZE        = 1 << 3
	_IORING_SETUP_COOP_TASKRUN  = 1 << 8
	_IORING_SETUP_SQE128        = 1 << 10
	_IORING_SETUP_SINGLE_ISSUER = 1 << 12
	_IORING_SETUP_DEFER_TASKRUN = 1 << 13
	_IORING_SETUP_NO_SQARRAY    = 1 << 16

	_IORING_OP_READ_FIXED  = 4
	_IORING_OP_WRITE_FIXED = 5
	_IORING_OP_READ        = 22
	_IORING_OP_URING_CMD   = 46

	_IORING_URING_CMD_FIXED = 1 << 0

	_IORING_ENTER_GETEVENTS = 1 << 0

	_IORING_REGISTER_BUFFERS2       = 15
	_IORING_REGISTER_BUFFERS_UPDATE = 16
	_IORING_RSRC_REGISTER_SPARSE    = 1 << 0

	_IORING_OFF_SQ_RING = 0
	_IORING_OFF_CQ_RING = 0x8000000
	_IORING_OFF_SQES    = 0x10000000

	_IORING_FEAT_SINGLE_MMAP = 1 << 0

	ioUringSqeSize   = 128 // with IORING_SETUP_SQE128
	ioUringCmdOffset = 48
	ioUringCmdSize   = ioUringSqeSize - ioUringCmdOffset
)

// struct io_uring_sqe, as 128 byte SQE.
type ioUringSqe struct {
	Opcode      uint8
	Flags       uint8
	IoPrio      uint16
	Fd          int32
	Off         uint64 // cmd_op in the low 32 bits for URING_CMD
	Addr        uint64
	Len         uint32
	OpFlags     uint32 // uring_cmd_flags for URING_CMD
	UserData    uint64
	BufIndex    uint16
	Personality uint16
	SpliceFdIn  int32
	Cmd         [ioUringCmdSize]byte
}

func (s *ioUringSqe) fuseCmd() *fuseUringCmdReq {
	return (*fuseUringCmdReq)(unsafe.Pointer(&s.Cmd[0]))
}

// struct io_uring_cqe
type ioUringCqe struct {
	UserData uint64
	Res      int32
	Flags    uint32
}

type ioSqringOffsets struct {
	Head, Tail, RingMask, RingEntries, Flags, Dropped, Array, Resv1 uint32
	UserAddr                                                        uint64
}

type ioCqringOffsets struct {
	Head, Tail, RingMask, RingEntries, Overflow, Cqes, Flags, Resv1 uint32
	UserAddr                                                        uint64
}

type ioUringParams struct {
	SqEntries    uint32
	CqEntries    uint32
	Flags        uint32
	SqThreadCpu  uint32
	SqThreadIdle uint32
	Features     uint32
	WqFd         uint32
	Resv         [3]uint32
	SqOff        ioSqringOffsets
	CqOff        ioCqringOffsets
}

type ioUringRsrcRegister struct {
	Nr    uint32
	Flags uint32
	Resv2 uint64
	Data  uint64
	Tags  uint64
}

type ioUringRsrcUpdate2 struct {
	Offset uint32
	Resv   uint32
	Data   uint64
	Tags   uint64
	Nr     uint32
	Resv2  uint32
}

var _ = [1]struct{}{}[unsafe.Sizeof(ioUringSqe{})-ioUringSqeSize]
var _ = [1]struct{}{}[unsafe.Offsetof(ioUringSqe{}.Cmd)-ioUringCmdOffset]
var _ = [1]struct{}{}[unsafe.Sizeof(ioUringCqe{})-16]
var _ = [1]struct{}{}[unsafe.Sizeof(ioUringParams{})-120]
var _ = [1]struct{}{}[unsafe.Sizeof(ioUringRsrcRegister{})-32]
var _ = [1]struct{}{}[unsafe.Sizeof(ioUringRsrcUpdate2{})-32]

// ioUring is one io_uring instance. With IORING_SETUP_SINGLE_ISSUER,
// all calls must come from the OS thread that created it.
type ioUring struct {
	fd    int
	flags uint32

	ringMem []byte
	cqMem   []byte
	sqeMem  []byte

	sqes    []ioUringSqe
	sqHead  *uint32
	sqTail  *uint32
	sqMask  uint32
	sqSize  uint32
	sqLocal uint32 // tail, not yet published

	cqHead *uint32
	cqTail *uint32
	cqMask uint32
	cqes   []ioUringCqe
}

func mmapRing(fd int, off int64, size int) ([]byte, error) {
	return unix.Mmap(fd, off, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED|unix.MAP_POPULATE)
}

// newIoUring creates a ring. It tries the given flags, and then
// without the optimizations that older kernels lack.
func newIoUring(entries, cqEntries uint32, flags uint32) (*ioUring, error) {
	optional := []uint32{
		_IORING_SETUP_NO_SQARRAY,
		_IORING_SETUP_DEFER_TASKRUN | _IORING_SETUP_SINGLE_ISSUER,
		_IORING_SETUP_COOP_TASKRUN,
	}
	var p ioUringParams
	var fd int
	for {
		p = ioUringParams{Flags: flags | _IORING_SETUP_CQSIZE, CqEntries: cqEntries}
		r, _, errno := syscall.Syscall(unix.SYS_IO_URING_SETUP, uintptr(entries), uintptr(unsafe.Pointer(&p)), 0)
		if errno == 0 {
			fd = int(r)
			break
		}
		if errno != syscall.EINVAL || len(optional) == 0 {
			return nil, fmt.Errorf("io_uring_setup: %w", errno)
		}
		flags &^= optional[0]
		optional = optional[1:]
	}
	r := &ioUring{fd: fd, flags: p.Flags}

	sqSize := int(p.SqOff.Array) + int(p.SqEntries)*4
	cqSize := int(p.CqOff.Cqes) + int(p.CqEntries)*int(unsafe.Sizeof(ioUringCqe{}))
	if p.Features&_IORING_FEAT_SINGLE_MMAP != 0 {
		// Kernels with NO_SQARRAY all have SINGLE_MMAP.
		sqSize = max(sqSize, cqSize)
	}
	var err error
	if r.ringMem, err = mmapRing(fd, _IORING_OFF_SQ_RING, sqSize); err != nil {
		r.close()
		return nil, fmt.Errorf("mmap sq: %w", err)
	}
	r.cqMem = r.ringMem
	if p.Features&_IORING_FEAT_SINGLE_MMAP == 0 {
		if r.cqMem, err = mmapRing(fd, _IORING_OFF_CQ_RING, cqSize); err != nil {
			r.close()
			return nil, fmt.Errorf("mmap cq: %w", err)
		}
	}
	if r.sqeMem, err = mmapRing(fd, _IORING_OFF_SQES, int(p.SqEntries)*ioUringSqeSize); err != nil {
		r.close()
		return nil, fmt.Errorf("mmap sqes: %w", err)
	}
	sq := r.ringMem
	cq := r.cqMem
	r.sqes = unsafe.Slice((*ioUringSqe)(unsafe.Pointer(&r.sqeMem[0])), p.SqEntries)
	r.sqHead = (*uint32)(unsafe.Pointer(&sq[p.SqOff.Head]))
	r.sqTail = (*uint32)(unsafe.Pointer(&sq[p.SqOff.Tail]))
	r.sqMask = *(*uint32)(unsafe.Pointer(&sq[p.SqOff.RingMask]))
	r.sqSize = p.SqEntries
	r.sqLocal = *r.sqTail
	if p.Flags&_IORING_SETUP_NO_SQARRAY == 0 {
		arr := unsafe.Slice((*uint32)(unsafe.Pointer(&sq[p.SqOff.Array])), p.SqEntries)
		for i := range arr {
			arr[i] = uint32(i)
		}
	}
	r.cqHead = (*uint32)(unsafe.Pointer(&cq[p.CqOff.Head]))
	r.cqTail = (*uint32)(unsafe.Pointer(&cq[p.CqOff.Tail]))
	r.cqMask = *(*uint32)(unsafe.Pointer(&cq[p.CqOff.RingMask]))
	r.cqes = unsafe.Slice((*ioUringCqe)(unsafe.Pointer(&cq[p.CqOff.Cqes])), p.CqEntries)
	return r, nil
}

// getSqe returns a zeroed SQE, submitting queued SQEs if the
// submission queue is full.
func (r *ioUring) getSqe() (*ioUringSqe, error) {
	for r.sqLocal-atomic.LoadUint32(r.sqHead) >= r.sqSize {
		if _, err := r.enter(0, 0); err != nil {
			return nil, err
		}
	}
	sqe := &r.sqes[r.sqLocal&r.sqMask]
	*sqe = ioUringSqe{}
	r.sqLocal++
	return sqe, nil
}

// pending returns the number of SQEs not yet published.
func (r *ioUring) pending() uint32 {
	return r.sqLocal - *r.sqTail
}

// enter publishes queued SQEs, submits them, and waits for at least
// minComplete completions.
func (r *ioUring) enter(minComplete uint32, flags uint32) (int, error) {
	toSubmit := r.pending()
	atomic.StoreUint32(r.sqTail, r.sqLocal)
	if minComplete > 0 {
		flags |= _IORING_ENTER_GETEVENTS
	}
	for {
		n, _, errno := syscall.Syscall6(unix.SYS_IO_URING_ENTER, uintptr(r.fd),
			uintptr(toSubmit), uintptr(minComplete), uintptr(flags), 0, 0)
		if errno == syscall.EINTR {
			// Submission happens before the wait, so
			// retry only the wait.
			toSubmit = 0
			continue
		}
		if errno != 0 {
			return 0, errno
		}
		return int(n), nil
	}
}

// peekCqe returns the oldest unconsumed completion, or nil.
func (r *ioUring) peekCqe() *ioUringCqe {
	head := *r.cqHead
	if head == atomic.LoadUint32(r.cqTail) {
		return nil
	}
	return &r.cqes[head&r.cqMask]
}

func (r *ioUring) advanceCq() {
	atomic.StoreUint32(r.cqHead, *r.cqHead+1)
}

func (r *ioUring) register(op uint32, arg unsafe.Pointer, nr uint32) error {
	_, _, errno := syscall.Syscall6(unix.SYS_IO_URING_REGISTER, uintptr(r.fd), uintptr(op), uintptr(arg), uintptr(nr), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// registerSparseBuffers sets up a buffer table of n empty slots.
func (r *ioUring) registerSparseBuffers(n uint32) error {
	reg := ioUringRsrcRegister{Nr: n, Flags: _IORING_RSRC_REGISTER_SPARSE}
	return r.register(_IORING_REGISTER_BUFFERS2, unsafe.Pointer(&reg), uint32(unsafe.Sizeof(reg)))
}

// updateBuffer puts buf in slot idx of the buffer table.
func (r *ioUring) updateBuffer(idx uint32, buf []byte) error {
	iov := syscall.Iovec{Base: &buf[0]}
	iov.SetLen(len(buf))
	upd := ioUringRsrcUpdate2{
		Offset: idx,
		Data:   uint64(uintptr(unsafe.Pointer(&iov))),
		Nr:     1,
	}
	return r.register(_IORING_REGISTER_BUFFERS_UPDATE, unsafe.Pointer(&upd), uint32(unsafe.Sizeof(upd)))
}

func (r *ioUring) close() {
	if r.sqeMem != nil {
		unix.Munmap(r.sqeMem)
	}
	if r.cqMem != nil && &r.cqMem[0] != &r.ringMem[0] {
		unix.Munmap(r.cqMem)
	}
	if r.ringMem != nil {
		unix.Munmap(r.ringMem)
	}
	r.sqeMem, r.cqMem, r.ringMem = nil, nil, nil
	if r.fd >= 0 {
		syscall.Close(r.fd)
		r.fd = -1
	}
}
