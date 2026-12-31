// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package beater

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/elastic-agent-client/v7/pkg/client"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testActionHandlerTimeout = 400 * time.Millisecond

type mockActionHandler struct {
	err error
}

func (a *mockActionHandler) Execute(ctx context.Context, req map[string]any) (map[string]any, error) {
	now := time.Now().UTC()
	res := map[string]any{
		"started_at":   now.Format(time.RFC3339Nano),
		"completed_at": now.Format(time.RFC3339Nano),
	}
	// Fire error only if count
	if a.err != nil {
		res["error"] = a.err.Error()
	}

	return res, nil
}

func (a *mockActionHandler) Name() string {
	return "osquery"
}

type mockActionResultPublisher struct {
	req, res map[string]any
}

func (p *mockActionResultPublisher) PublishActionResult(req map[string]any, res map[string]any) {
	p.req = req
	p.res = res
}

func TestResetableActionHandler(t *testing.T) {
	ctx := t.Context()

	log := logp.NewLogger("resetable_action_handler_test")

	tests := []struct {
		name   string
		ah     client.Action
		nextAh client.Action
		err    error
	}{
		{
			name: "without action handler",
			err:  errActionHandlerIsNotSet,
		},
		{
			name: "with success action handler",
			ah:   &mockActionHandler{},
		},
		{
			name: "broken pipe followed with timeout",
			ah: &mockActionHandler{
				err: errors.New("write: broken pipe"),
			},
			err: errActionTimeout,
		},
		{
			name: "broken pipe followed success",
			ah: &mockActionHandler{
				err: errors.New("write: broken pipe"),
			},
			nextAh: &mockActionHandler{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pub := &mockActionResultPublisher{}
			live := newLiveResultDispatcher(nil, log, time.Second)
			defer live.stop()
			rah := newResetableActionHandler(live, pub, log, resetableActionHandlerWithTimeout(testActionHandlerTimeout))
			defer rah.Clear()

			if tc.ah != nil {
				rah.Attach(tc.ah)
			}

			// To test the next handler reattach
			if tc.nextAh != nil {
				go func() {
					time.Sleep(testActionHandlerTimeout - testActionHandlerTimeout/2)
					rah.Attach(tc.nextAh)
				}()
			}

			res, err := rah.Execute(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(res) == 0 {
				t.Fatal("unexpected nil or empty result map")
			}

			var resErr string
			if v, ok := res["error"]; ok {
				resErr = v.(string)
			}
			if tc.err != nil {
				diff := cmp.Diff(resErr, tc.err.Error())
				if diff != "" {
					t.Error(diff)
				}
			} else {
				if resErr != "" {
					t.Errorf("unexpected error: %v", resErr)
				}
			}

			var wantName string
			if tc.ah != nil {
				wantName = tc.ah.Name()
			}
			gotName := rah.Name()
			diff := cmp.Diff(wantName, gotName)
			if diff != "" {
				t.Error(diff)
			}
		})
	}

}

// heldActionHandler runs each action until release is closed.
type heldActionHandler struct {
	mockActionHandler
	name    string
	ran     int
	release chan struct{}
}

func (a *heldActionHandler) Name() string { return a.name }

func (a *heldActionHandler) Execute(ctx context.Context, req map[string]any) (map[string]any, error) {
	a.ran++
	<-a.release
	return a.mockActionHandler.Execute(ctx, req)
}

// executeAsync runs an action and sends the error from its result.
func executeAsync(ctx context.Context, rah *resetableActionHandler) <-chan any {
	done := make(chan any, 1)
	go func() {
		res, _ := rah.Execute(ctx, nil)
		done <- res["error"]
	}()
	return done
}

// TestResetableActionHandlerDuringAction checks what can happen while an action
// runs. synctest reports a deadlock, or the test hangs, if a call waits for the
// action.
func TestResetableActionHandlerDuringAction(t *testing.T) {
	brokenPipe := mockActionHandler{err: errors.New("write: broken pipe")}

	run := func(name string, first mockActionHandler, test func(t *testing.T, rah *resetableActionHandler, ah *heldActionHandler, done <-chan any)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := logptest.NewTestingLogger(t, "")
				live := newLiveResultDispatcher(nil, log, time.Second)
				defer live.stop()
				rah := newResetableActionHandler(live, nil, log)
				ah := &heldActionHandler{mockActionHandler: first, name: "first", release: make(chan struct{})}
				rah.Attach(ah)
				done := executeAsync(t.Context(), rah)
				synctest.Wait()
				require.Equal(t, 1, ah.ran, "the action must be running")
				test(t, rah, ah, done)
			})
		})
	}
	newSecond := func() *heldActionHandler {
		second := &heldActionHandler{name: "second", release: make(chan struct{})}
		close(second.release)
		return second
	}

	run("name, attach and clear do not wait", mockActionHandler{}, func(t *testing.T, rah *resetableActionHandler, ah *heldActionHandler, done <-chan any) {
		assert.Equal(t, "first", rah.Name(), "return the attached handler's name")
		rah.Attach(newSecond())
		assert.Equal(t, "second", rah.Name(), "return the new handler's name")
		rah.Clear()
		assert.Empty(t, rah.Name(), "there is no name without a handler")

		close(ah.release)
		assert.Nil(t, <-done, "the running action finishes on the handler it started with")
	})

	run("next action waits and uses the new handler", mockActionHandler{}, func(t *testing.T, rah *resetableActionHandler, ah *heldActionHandler, done <-chan any) {
		second := newSecond()
		rah.Attach(second)
		next := executeAsync(t.Context(), rah)
		synctest.Wait()
		assert.Zero(t, second.ran, "actions must run one at a time, also across handlers")

		close(ah.release)
		assert.Nil(t, <-done, "the first action succeeds")
		assert.Nil(t, <-next, "the next action succeeds")
		assert.Equal(t, 1, ah.ran, "the first handler runs only the first action")
		assert.Equal(t, 1, second.ran, "the new handler runs the next action")
	})

	run("waiting action stops when its context ends", mockActionHandler{}, func(t *testing.T, rah *resetableActionHandler, ah *heldActionHandler, done <-chan any) {
		ctx, cancel := context.WithCancel(t.Context())
		next := executeAsync(ctx, rah)
		synctest.Wait()
		cancel()
		assert.Equal(t, context.Canceled.Error(), <-next, "a waiting action must not outlive its context")
		assert.Equal(t, 1, ah.ran, "the canceled action must not run")

		close(ah.release)
		assert.Nil(t, <-done, "the running action is not affected")
	})

	run("broken pipe after the handler was replaced", brokenPipe, func(t *testing.T, rah *resetableActionHandler, ah *heldActionHandler, done <-chan any) {
		second := newSecond()
		rah.Attach(second)
		start := time.Now()
		close(ah.release)
		assert.Nil(t, <-done, "retry on the handler that is already attached")
		assert.Zero(t, time.Since(start), "the retry must not wait for another handler")
		assert.Equal(t, 1, second.ran, "the new handler runs the retry")
	})

	run("clear while waiting to retry", brokenPipe, func(t *testing.T, rah *resetableActionHandler, ah *heldActionHandler, done <-chan any) {
		close(ah.release)
		synctest.Wait()
		rah.Clear()
		assert.Equal(t, errActionCanceled.Error(), <-done, "clear cancels an action waiting to be retried")
	})
}
