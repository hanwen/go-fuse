// Copyright 2026 the Go-FUSE Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !linux && !windows

package fuse

import "context"

type uringServer struct{}

func (s *Server) uringStart()                         {}
func (s *Server) uringStop(ctx context.Context) error { return nil }
func (s *Server) uringClose()                         {}
func (s *Server) uringDebugData() string              { return "" }
