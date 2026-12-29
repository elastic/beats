// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build windows

package osqsocket

import (
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// testPipe is a named pipe instance created the way Thrift's TNamedPipeServer
// creates osqueryd's.
type testPipe struct {
	path       string
	name       *uint16
	handle     windows.Handle
	overlapped *windows.Overlapped
}

// testPipePath has the same form as the paths from osqd.SocketPath.
func testPipePath() string {
	return `\\.\pipe\elastic\osquery\` + uuid.NewV4().String()
}

func newTestPipe(t *testing.T) *testPipe {
	t.Helper()
	path := testPipePath()
	name, err := windows.UTF16PtrFromString(path)
	require.NoError(t, err, "encode the pipe name")
	handle, err := windows.CreateNamedPipe(name,
		windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE,
		windows.PIPE_UNLIMITED_INSTANCES, 1024, 1024, 0, nil)
	require.NoError(t, err, "create the pipe")
	t.Cleanup(func() { assert.NoError(t, windows.CloseHandle(handle), "close the pipe") })
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	require.NoError(t, err, "create the connect event")
	t.Cleanup(func() { assert.NoError(t, windows.CloseHandle(event), "close the connect event") })
	return &testPipe{path: path, name: name, handle: handle, overlapped: &windows.Overlapped{HEvent: event}}
}

// accept starts waiting for a client. Thrift fails to start on any error other
// than ERROR_IO_PENDING and ERROR_PIPE_CONNECTED.
func (p *testPipe) accept(t *testing.T) {
	t.Helper()
	err := windows.ConnectNamedPipe(p.handle, p.overlapped)
	require.ErrorIs(t, err, windows.ERROR_IO_PENDING, "no client may have connected before the server accepts")
	t.Cleanup(func() {
		// The kernel may use overlapped until the operation has ended.
		_ = windows.CancelIoEx(p.handle, p.overlapped)
		var n uint32
		_ = windows.GetOverlappedResult(p.handle, p.overlapped, &n, true)
	})
}

func TestReadyDoesNotConnectBeforeAccept(t *testing.T) {
	pipe := newTestPipe(t)
	for range 10 {
		Ready(pipe.path)
	}
	pipe.accept(t)
}

func TestReadyDoesNotConnectWhileAccepting(t *testing.T) {
	pipe := newTestPipe(t)
	pipe.accept(t)
	for range 10 {
		assert.True(t, Ready(pipe.path), "a pipe waiting for a client must be ready")
	}
	var n uint32
	err := windows.GetOverlappedResult(pipe.handle, pipe.overlapped, &n, false)
	assert.ErrorIs(t, err, windows.ERROR_IO_INCOMPLETE, "the server must still be waiting for its first client")
}

func TestReadyIsFalseWithoutFreeInstance(t *testing.T) {
	assert.False(t, Ready(testPipePath()), "a missing pipe must not be ready")

	pipe := newTestPipe(t)
	pipe.accept(t)
	client, err := windows.CreateFile(pipe.name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0)
	require.NoError(t, err, "connect to the only instance")
	t.Cleanup(func() { assert.NoError(t, windows.CloseHandle(client), "close the client") })
	assert.False(t, Ready(pipe.path), "a pipe whose only instance is in use must not be ready")
}
