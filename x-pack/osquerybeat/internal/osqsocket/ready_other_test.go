// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !windows

package osqsocket

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReady(t *testing.T) {
	// macOS's default temp directory can exceed the Unix socket path limit.
	dir, err := os.MkdirTemp("/tmp", "osqs-")
	require.NoError(t, err, "create a short socket directory")
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir), "remove the socket directory") })
	path := filepath.Join(dir, "osquery.sock")

	assert.False(t, Ready(path), "a missing socket must not be ready")

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	require.NoError(t, err, "listen on the socket")
	defer listener.Close()
	assert.True(t, Ready(path), "a listening socket must be ready")
}
