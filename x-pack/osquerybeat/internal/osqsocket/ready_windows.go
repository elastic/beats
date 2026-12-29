// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build windows

package osqsocket

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// nmpwaitNoWait is NMPWAIT_NOWAIT. A timeout of 0 would instead select the
// default timeout set by the pipe's server.
const nmpwaitNoWait = 1

var procWaitNamedPipeW = windows.NewLazySystemDLL("kernel32.dll").NewProc("WaitNamedPipeW")

// Ready reports whether the named pipe at path has an instance that a client
// can connect to. It is false while every instance is in use.
//
// It must not open the pipe, which os.Stat does. If a client connects and
// disconnects before osqueryd's Thrift server calls ConnectNamedPipe, that call
// fails and osqueryd runs without its extension manager.
func Ready(path string) bool {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	ok, _, _ := procWaitNamedPipeW.Call(uintptr(unsafe.Pointer(name)), nmpwaitNoWait)
	return ok != 0
}
