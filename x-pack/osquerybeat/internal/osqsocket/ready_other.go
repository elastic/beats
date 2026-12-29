// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !windows

package osqsocket

import "os"

// Ready reports whether the socket file at path exists.
func Ready(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
