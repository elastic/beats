// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package beater

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/x-pack/osquerybeat/internal/config"
	"github.com/elastic/beats/v7/x-pack/osquerybeat/internal/osqd"
)

func TestOsqueryExit(t *testing.T) {
	exit78 := osqueryExitError(t, 78)
	otherExit := osqueryExitError(t, 1)

	t.Run("competing_extension_error_exit_78", func(t *testing.T) { testOsqueryCompetingExtensionError(t, exit78) })
	t.Run("competing_extension_error_other_exit", func(t *testing.T) { testOsqueryCompetingExtensionError(t, otherExit) })
	t.Run("classification", func(t *testing.T) { testOsqueryExitClassification(t, exit78, otherExit) })
	t.Run("startup_exit_then_ready", func(t *testing.T) { testOsqueryRunnerStartupExitThenReady(t, exit78) })
	t.Run("startup_exits_exhaust_budget", func(t *testing.T) { testOsqueryRunnerStartupExitsExhaustBudget(t, exit78) })
	t.Run("readiness_during_exit_cleanup", func(t *testing.T) { testOsqueryReadinessDuringExitCleanup(t, exit78) })
	t.Run("kill_after_cancellation", func(t *testing.T) { testOsqueryKillAfterCancellation(t, osqueryKilledError(t), exit78) })
}

func testOsqueryExitClassification(t *testing.T, exit78, otherExit error) {
	t.Helper()
	for _, tc := range []struct {
		name        string
		ready       bool
		err         error
		recoverable bool
	}{
		{
			name:        "startup_exit_78",
			ready:       false,
			err:         exit78,
			recoverable: true,
		},
		{
			name:        "runtime_exit_78",
			ready:       true,
			err:         exit78,
			recoverable: true,
		},
		{
			name:        "wrapped_runtime_exit_78",
			ready:       true,
			err:         fmt.Errorf("process: %w", exit78),
			recoverable: true,
		},
		{
			name:        "other_startup_exit",
			ready:       false,
			err:         otherExit,
			recoverable: true,
		},
		{
			name:        "clean_startup_exit",
			ready:       false,
			err:         nil,
			recoverable: true,
		},
		{
			name:        "cancelled_startup_exit",
			ready:       false,
			err:         errors.Join(context.Canceled, exit78),
			recoverable: false,
		},
		{
			// Not a process exit: osqd.Run could not start osqueryd at all.
			name:        "startup_error_without_exit",
			ready:       false,
			err:         errors.New("extension path does not exist"),
			recoverable: false,
		},
		{
			name:        "other_runtime_exit",
			ready:       true,
			err:         otherExit,
			recoverable: true,
		},
		{
			name:        "cancelled_runtime_exit",
			ready:       true,
			err:         errors.Join(context.Canceled, exit78),
			recoverable: false,
		},
		{
			name:        "deadline_runtime_exit",
			ready:       true,
			err:         errors.Join(context.DeadlineExceeded, exit78),
			recoverable: false,
		},
		{
			name:        "clean_exit",
			ready:       true,
			err:         nil,
			recoverable: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var state osqueryRunState
			if tc.ready {
				state.ready()
			}
			err := state.exit(tc.err)
			if tc.err != nil {
				assert.ErrorIs(t, err, tc.err, "preserve the original process error")
			}
			assert.Equal(t, tc.recoverable, isRecoverableOsqueryError(err), "only uncancelled process exits are recoverable")
			state.ready()
			assert.Equal(t, osqueryExited, state.state.Load(), "late config callback must not revive an exited process")
		})
	}
}

func testOsqueryRunnerStartupExitThenReady(t *testing.T, exit78 error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	runner := newOsqueryRunner(logptest.NewTestingLogger(t, "runner"))
	runner.retryInitial = time.Millisecond
	var states []status.Status
	var degraded []string
	runner.reportStatus = func(state status.Status, message string) {
		states = append(states, state)
		switch state {
		case status.Degraded:
			degraded = append(degraded, message)
		case status.Running:
			cancel()
		}
	}
	var runs atomic.Int32
	require.NoError(t, runner.Update(ctx, []config.InputConfig{{}}), "start a policy")
	err := runner.Run(ctx, func(ctx context.Context, _ osqd.Flags, _ config.ExtensionsConfig, _ <-chan []config.InputConfig) error {
		var state osqueryRunState
		if runs.Add(1) == 1 {
			return state.exit(exit78)
		}
		state.ready()
		notifyOsqueryReady(ctx)
		<-ctx.Done()
		return ctx.Err()
	})
	assert.ErrorIs(t, err, context.Canceled, "the runner must keep running until it is stopped")
	assert.Equal(t, int32(2), runs.Load(), "one startup exit must cause one restart")
	assert.Equal(t, []status.Status{status.Configuring, status.Degraded, status.Running}, states, "a startup exit must degrade, not fail, until osqueryd is ready")
	require.Len(t, degraded, 1, "report the restart once")
	assert.Contains(t, degraded[0], "Osqueryd restart 1/5", "the restart must count against the budget")
	assert.Contains(t, degraded[0], "exit status 78", "the status must include the exit error")
}

// Startup and runtime exits use the same restart budget.
func testOsqueryRunnerStartupExitsExhaustBudget(t *testing.T, exit78 error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	runner := newOsqueryRunner(logptest.NewTestingLogger(t, "runner"))
	runner.retryInitial = time.Millisecond
	var states []status.Status
	runner.reportStatus = func(state status.Status, _ string) {
		states = append(states, state)
	}
	var runs atomic.Int32
	require.NoError(t, runner.Update(ctx, []config.InputConfig{{}}), "start a policy")
	err := runner.Run(ctx, func(context.Context, osqd.Flags, config.ExtensionsConfig, <-chan []config.InputConfig) error {
		var state osqueryRunState
		if runs.Add(1) <= 2 {
			state.ready()
		}
		return state.exit(exit78)
	})
	assert.ErrorIs(t, err, exit78, "exhaustion must preserve the exit error")
	assert.ErrorContains(t, err, "exhausted 5 restart attempts", "startup exits must not restart without limit")
	assert.Equal(t, int32(6), runs.Load(), "the first run plus five restarts")
	require.NotEmpty(t, states, "the runner must report its status")
	assert.Equal(t, status.Failed, states[len(states)-1], "exhaustion must report failed")
}

// A clean osqueryd exit after readiness is an unexpected runtime exit, so it
// restarts with backoff. The same exit before readiness is a startup exit, which
// here uses up the restart budget.
func TestOsqueryCleanExitAfterReadinessRestarts(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	runner := newOsqueryRunner(logptest.NewTestingLogger(t, "clean_exit"))
	runner.retryInitial = time.Millisecond
	runner.maxRestarts = 1
	var states []status.Status
	runner.reportStatus = func(state status.Status, _ string) {
		states = append(states, state)
	}
	var attempts atomic.Int32
	require.NoError(t, runner.Update(ctx, []config.InputConfig{{}}), "start a policy")
	err := runner.Run(ctx, func(ctx context.Context, _ osqd.Flags, _ config.ExtensionsConfig, _ <-chan []config.InputConfig) error {
		var state osqueryRunState
		if attempts.Add(1) == 1 {
			state.ready()
		}
		// osqd.Run reports a clean exit as a nil error.
		return state.run(ctx, &mockOsqueryd{}, nil)
	})
	assert.ErrorIs(t, err, ErrOsquerydExited, "a clean exit must be reported as such")
	assert.ErrorIs(t, err, errOsqueryStartupExit, "a clean exit before readiness must be a startup exit")
	assert.Equal(t, int32(2), attempts.Load(), "a clean exit after readiness must restart once")
	assert.Contains(t, states, status.Degraded, "a clean runtime exit must report degraded while waiting to restart")
}

// delayedCleanupRunner reports child exit before allowing Run to return.
type delayedCleanupRunner struct {
	osqd.Runner
	err     error
	exited  chan struct{}
	cleanup chan struct{}
}

func (r *delayedCleanupRunner) Run(ctx context.Context, _ osqd.Flags, onExit func(error)) error {
	onExit(r.err)
	close(r.exited)
	select {
	case <-r.cleanup:
	case <-ctx.Done():
	}
	return r.err
}

func testOsqueryReadinessDuringExitCleanup(t *testing.T, exit78 error) {
	t.Helper()
	for _, initiallyReady := range []bool{false, true} {
		t.Run(fmt.Sprintf("ready=%v", initiallyReady), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			runner := &delayedCleanupRunner{err: exit78, exited: make(chan struct{}), cleanup: make(chan struct{})}
			var state osqueryRunState
			if initiallyReady {
				state.ready()
			}
			done := make(chan error, 1)
			go func() { done <- state.run(ctx, runner, nil) }()
			select {
			case <-runner.exited:
			case <-time.After(5 * time.Second):
				t.Fatal("child exit was not observed")
			}
			// Complete a config callback while Run is blocked in post-exit cleanup.
			state.ready()
			select {
			case <-done:
				t.Fatal("Run returned before cleanup was released")
			default:
			}
			close(runner.cleanup)
			select {
			case err := <-done:
				assert.ErrorIs(t, err, exit78, "preserve exit cause")
				assert.Equal(t, !initiallyReady, errors.Is(err, errOsqueryStartupExit), "readiness after the child exit must not count")
			case <-time.After(5 * time.Second):
				t.Fatal("Run did not finish cleanup")
			}
		})
	}
}

// TestOsqueryExitHelper runs only in a subprocess to produce a real exec.ExitError.
func TestOsqueryExitHelper(t *testing.T) {
	code := os.Getenv("OSQUERY_TEST_EXIT")
	if code == "" {
		t.Skip("exit code helper is not a test")
	}
	if code == "hang" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	value, err := strconv.Atoi(code)
	if err != nil {
		os.Exit(2)
	}
	os.Exit(value)
}

func osqueryExitError(t *testing.T, code int) error {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err, "locate the test executable")
	command := exec.CommandContext(t.Context(), executable, "-test.run=^TestOsqueryExitHelper$")
	command.Env = append(os.Environ(), "OSQUERY_TEST_EXIT="+strconv.Itoa(code))
	err = command.Run()
	require.Error(t, err, "helper must exit unsuccessfully")
	var exitError *exec.ExitError
	require.ErrorAs(t, err, &exitError, "helper must produce a real process exit error")
	return err
}

// osqueryKilledError returns the exit error of a killed process, as osqd.Run
// reports it after its context is cancelled.
func osqueryKilledError(t *testing.T) error {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err, "locate the test executable")
	command := exec.CommandContext(t.Context(), executable, "-test.run=^TestOsqueryExitHelper$")
	command.Env = append(os.Environ(), "OSQUERY_TEST_EXIT=hang")
	require.NoError(t, command.Start(), "start the helper")
	require.NoError(t, command.Process.Kill(), "kill the helper")
	err = command.Wait()
	var exitError *exec.ExitError
	require.ErrorAs(t, err, &exitError, "a killed helper must produce a real process exit error")
	return err
}

// killedOnCancelRunner behaves like osqd.Run when its context is cancelled:
// the process is killed, onExit receives the kill, and Run returns nil.
type killedOnCancelRunner struct {
	mockOsqueryd
	err error
}

func (r *killedOnCancelRunner) Run(ctx context.Context, _ osqd.Flags, onExit func(error)) error {
	<-ctx.Done()
	onExit(r.err)
	return nil
}

func testOsqueryKillAfterCancellation(t *testing.T, killed, exit78 error) {
	t.Helper()
	extensionErr := errors.New("extension ping failed: timeout after 200ms")
	for _, tc := range []struct {
		name string
		exit error
		want error
	}{
		{name: "sibling_failure_before_ready", exit: killed, want: extensionErr},
		// osqueryd may exit 78 on its own just after a sibling notices it is gone.
		{name: "startup_exit_78_after_sibling_failure", exit: exit78, want: exit78},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var state osqueryRunState
			g, ctx := errgroup.WithContext(t.Context())
			g.Go(func() error { return state.run(ctx, &killedOnCancelRunner{err: tc.exit}, nil) })
			g.Go(func() error { return extensionErr })
			err := state.result(t.Context(), g.Wait())
			assert.ErrorIs(t, err, tc.want, "keep the cause of the shutdown")
			assert.True(t, isRecoverableOsqueryError(err), "either cause must restart osqueryd")
		})
	}
	t.Run("intentional_restart_after_ready", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var state osqueryRunState
		state.ready()
		err := state.run(ctx, &killedOnCancelRunner{err: killed}, nil)
		assert.NoError(t, err, "a kill caused by our cancellation is not an osqueryd failure")
	})
}

// After an intentional stop, runOsquery turns the killed process's nil exit
// into ErrOsquerydExited, which can win the errgroup race. The cancellation
// must still be the result, with or without a startup error.
func TestOsqueryRunResultPrefersCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, startupErr := range []bool{false, true} {
		var state osqueryRunState
		if startupErr {
			assert.ErrorIs(t, state.exit(nil), ErrOsquerydExited, "a clean exit before readiness is a startup failure")
		}
		err := state.result(ctx, ErrOsquerydExited)
		assert.ErrorIs(t, err, context.Canceled, "an intentional stop must not report an osqueryd exit (startup error: %v)", startupErr)
	}
}

func TestRunOsqueryLogsCancelledExitAtInfo(t *testing.T) {
	log, logs := logptest.NewTestingLoggerWithObserver(t, "")
	ob, b, _ := newStatusTestBeater(t, func(ob *osquerybeat) { ob.log = log })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	runner := &killedOnCancelRunner{err: osqueryKilledError(t)}
	rah := newResetableActionHandler(ob.liveResults, ob.pub, log)
	metrics := newOsquerydMetrics(monitoring.NewRegistry(), log)
	err := ob.runOsquery(ctx, b, runner, nil, config.ExtensionsConfig{}, make(chan []config.InputConfig), rah, metrics)
	assert.ErrorIs(t, err, context.Canceled, "shutdown must report cancellation")
	assert.Zero(t, logs.FilterMessageSnippet("Failed to run osqueryd").Len(), "an intentional stop must not log a failure")
	assert.Equal(t, 1, logs.FilterMessage("osqueryd process exited").Len(), "an intentional stop logs the exit at info")
}

func testOsqueryCompetingExtensionError(t *testing.T, exit error) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		ready  bool
		cancel bool
	}{
		{name: "startup_exit"},
		{name: "runtime_exit", ready: true},
		{name: "parent_cancellation", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			var state osqueryRunState
			if tc.ready {
				state.ready()
			}
			runner := &delayedCleanupRunner{err: exit, exited: make(chan struct{}), cleanup: make(chan struct{})}
			var cleanupOnce sync.Once
			cleanup := func() { cleanupOnce.Do(func() { close(runner.cleanup) }) }
			defer cleanup()
			extensionErr := errors.New("extension ping failed: timeout after 200ms")
			g, ctx := errgroup.WithContext(parent)
			g.Go(func() error {
				// Simulate cleanup that remains blocked despite sibling cancellation.
				return state.run(parent, runner, nil)
			})
			g.Go(func() error {
				select {
				case <-runner.exited:
					return extensionErr
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("extension failure was not observed")
			}
			state.ready() // Late config callback while process cleanup is blocked.
			if tc.cancel {
				cancel()
			}
			cleanup()
			firstErr := g.Wait()
			require.ErrorIs(t, firstErr, extensionErr, "extension failure must win the errgroup race")
			err := state.result(parent, firstErr)
			switch {
			case tc.cancel:
				assert.ErrorIs(t, err, context.Canceled, "parent cancellation takes precedence")
			case tc.ready:
				assert.ErrorIs(t, err, extensionErr, "runtime recovery keeps existing error selection")
			default:
				assert.ErrorIs(t, err, exit, "startup exit must override the competing extension error")
				assert.ErrorIs(t, err, errOsqueryStartupExit, "an exit before readiness must be reported as a startup exit")
				assert.True(t, isRecoverableOsqueryError(err), "a startup exit must restart osqueryd")
			}
		})
	}
}
