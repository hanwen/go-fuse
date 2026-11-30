// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package fuse

import "unsafe"

// FUSE-over-io_uring ABI, from include/uapi/linux/fuse.h (7.46).

const (
	_FUSE_URING_IN_OUT_HEADER_SZ = 128
	_FUSE_URING_OP_IN_OUT_SZ     = 128

	// fuse_uring_ent_in_out.flags
	_FUSE_URING_ENT_ZERO_COPY = 1 << 0

	// fuse_uring_cmd_req.flags for FUSE_IO_URING_CMD_ADD_QUEUE
	_FUSE_URING_ZERO_COPY = 1 << 0
)

// enum fuse_uring_cmd
const (
	_FUSE_IO_URING_CMD_REGISTER         = 1
	_FUSE_IO_URING_CMD_COMMIT_AND_FETCH = 2
	_FUSE_IO_URING_CMD_ADD_QUEUE        = 3
	_FUSE_IO_URING_CMD_ADD_BUFPOOL      = 4
)

// struct fuse_uring_ent_in_out
type fuseUringEntInOut struct {
	Flags     uint64
	CommitId  uint64
	PayloadSz uint32
	Offset    uint32
	Reserved  uint64
}

// struct fuse_uring_req_header
type fuseUringReqHeader struct {
	InOut        [_FUSE_URING_IN_OUT_HEADER_SZ]byte
	OpIn         [_FUSE_URING_OP_IN_OUT_SZ]byte
	RingEntInOut fuseUringEntInOut
}

// struct fuse_uring_cmd_req. The union holds either the bufpool
// (ADD_BUFPOOL) or ent_zero_copy_buf_index (REGISTER), which overlays
// the low 16 bits of BufpoolUaddr.
type fuseUringCmdReq struct {
	Flags           uint64
	CommitId        uint64
	Qid             uint16
	_               [6]uint8
	BufpoolUaddr    uint64
	BufpoolLen      uint32
	BufpoolReserved uint32
}

func (r *fuseUringCmdReq) setZeroCopyBufIndex(idx uint16) {
	*(*uint16)(unsafe.Pointer(&r.BufpoolUaddr)) = idx
}

var _ = [1]struct{}{}[unsafe.Sizeof(fuseUringEntInOut{})-32]
var _ = [1]struct{}{}[unsafe.Sizeof(fuseUringReqHeader{})-288]
var _ = [1]struct{}{}[unsafe.Sizeof(fuseUringCmdReq{})-40]
