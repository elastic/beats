// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package beater

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/elastic/beats/v7/x-pack/osquerybeat/internal/osqd"
)

// isBrokenPipeOrEOFError checks for broken pipe, disconnect, or EOF errors from osquery.
// Recovering from these errors lets osquerybeat restart osqueryd and rerun failed queries.
func isBrokenPipeOrEOFError(err error) bool {
	var netErr *net.OpError
	return (errors.As(err, &netErr) && (errors.Is(netErr.Err, syscall.EPIPE) || errors.Is(netErr.Err, syscall.ECONNRESET))) ||
		strings.HasSuffix(err.Error(), " broken pipe") || strings.HasSuffix(err.Error(), " EOF")
}

// extensionPingFailed is the prefix osquery-go adds when the extension manager
// watchdog loses communication with osqueryd.
// https://github.com/osquery/osquery-go/blob/0cc22f415e57/server.go#L274
const extensionPingFailed = "extension ping failed"

// isRecoverableOsqueryError reports whether an osquery run failure should restart osqueryd
// rather than terminate the beat.
//
// This matters more when osquerybeat runs as a beat receiver than it did as a supervised
// process. A terminal error from Run is reported as status.Failed, which maps to an OTel
// PermanentError, and nothing restarts a receiver. The osquery_manager unit then stays
// FAILED until the whole agent is restarted.
func isRecoverableOsqueryError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, errOsqueryStartupExit) || errors.Is(err, errOsqueryRuntimeExit78) || errors.Is(err, errOsqueryRuntimeExit) || isBrokenPipeOrEOFError(err) {
		return true
	}
	// osquery-go's extension manager watchdog shares a single thrift socket, and a single
	// 200ms lock, with extension registration and deregistration. Losing that lock race
	// surfaces as "extension ping failed: timeout after 200ms" and is indistinguishable
	// from osqueryd actually being gone. Either way, restarting osqueryd is the right move.
	if strings.Contains(err.Error(), extensionPingFailed) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isOsqueryExit78 recognizes the same exit used for both startup configuration
// errors and catastrophic runtime logger failures.
func isOsqueryExit78(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var exitError *exec.ExitError
	return errors.As(err, &exitError) && exitError.ExitCode() == 78
}

// osqueryRunState records whether osqueryd became ready before it exited.
// Exit seals the state before logger cleanup, so late config callbacks cannot
// mark an exited process ready.
type osqueryRunState struct {
	state atomic.Uint32
	// Written by the process-exit callback; read only after all run goroutines finish.
	startupErr error
}

const (
	osqueryStarting uint32 = iota
	osqueryReady
	osqueryExited
)

// errOsqueryStartupExit marks an exit before readiness. It is recoverable because
// osqueryd can fail to start for reasons that do not last, and exits with the
// same status 78 as for invalid configuration. The restart budget bounds the rest.
var errOsqueryStartupExit = errors.New("osqueryd exited before it was ready")
var errOsqueryRuntimeExit78 = errors.New("osqueryd runtime exit 78")
var errOsqueryRuntimeExit = errors.New("osqueryd unexpected runtime exit")

func (s *osqueryRunState) ready() bool {
	return s.state.CompareAndSwap(osqueryStarting, osqueryReady)
}

func (s *osqueryRunState) exit(err error) error {
	ready := s.state.Swap(osqueryExited) == osqueryReady
	var exitError *exec.ExitError
	if err != nil && !errors.As(err, &exitError) {
		return err
	}
	if !ready {
		if err == nil {
			err = ErrOsquerydExited
		}
		// isRecoverableOsqueryError still rejects a cancelled exit.
		s.startupErr = fmt.Errorf("%w: %w", errOsqueryStartupExit, err)
		return s.startupErr
	}
	switch {
	case isOsqueryExit78(err):
		return errors.Join(errOsqueryRuntimeExit78, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return errors.Join(errOsqueryRuntimeExit, err)
	}
}

// run classifies the process error before Run waits for output logging and cleanup.
// After ctx is cancelled, Run kills osqueryd, so the exit only reflects that kill;
// the error that cancelled ctx is the one to report. An exit 78 still counts,
// because osqueryd may fail on its own just before a sibling notices it is gone.
func (s *osqueryRunState) run(ctx context.Context, runner osqd.Runner, flags osqd.Flags) error {
	var exitErr error
	err := runner.Run(ctx, flags, func(err error) {
		if ctx.Err() != nil && !isOsqueryExit78(err) {
			s.state.Store(osqueryExited)
			return
		}
		exitErr = s.exit(err)
	})
	if exitErr != nil {
		return exitErr
	}
	return err
}

// result must be called after the run's errgroup finishes. A startup process exit
// takes precedence over an extension error reported during process cleanup, as
// it is the cause of that error.
func (s *osqueryRunState) result(parent context.Context, err error) error {
	if parent.Err() != nil {
		return parent.Err()
	}
	if s.startupErr != nil {
		return s.startupErr
	}
	return err
}
