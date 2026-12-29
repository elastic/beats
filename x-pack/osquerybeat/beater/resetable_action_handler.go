// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package beater

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/elastic-agent-client/v7/pkg/client"
)

const defaultTimeout = 15 * time.Second // expecting the osquery to be restarted within 15 secs for the action to be retried

var (
	errActionHandlerIsNotSet = errors.New("action handler is not set")
	errActionTimeout         = errors.New("action timeout")
	errActionCanceled        = errors.New("action canceled")
)

// resetableActionHandler implements the client.Action interface for the action handling.
// This wrapper for the action hanler:
// 1. Captures the "broken pipe" error. The osquery restart is expected after this.
// 2. Blocks the Execute call until the new action handler is set.
// 3. Retries the action with the new action handler once
//
// The lifetime of this should the a scope of the beat Run
type resetableActionHandler struct {
	live *liveResultDispatcher
	pub  actionResultPublisher

	log *logp.Logger

	// running holds a token while an action runs, so that actions run one at a
	// time. It is separate from mx so that Name, Attach and Clear never wait
	// for an action: the agent manager calls Name while holding its own lock,
	// and a restarted osqueryd gets no configuration changes until Attach
	// returns.
	running chan struct{}

	mx      sync.Mutex // protects current
	current attachment

	timeout time.Duration
}

// attachment is one attached action handler, or none.
type attachment struct {
	ah       client.Action // nil when no handler is attached
	replaced chan struct{} // closed when Attach or Clear replaces this
}

type optionFunc func(a *resetableActionHandler)

// newResetableActionHandler returns a handler that publishes each action
// response through live, after the action's results.
func newResetableActionHandler(live *liveResultDispatcher, pub actionResultPublisher, log *logp.Logger, opts ...optionFunc) *resetableActionHandler {
	a := &resetableActionHandler{
		live:    live,
		pub:     pub,
		log:     log,
		running: make(chan struct{}, 1),
		current: attachment{replaced: make(chan struct{})},
		timeout: defaultTimeout,
	}
	for _, opt := range opts {
		opt(a)
	}
	return a
}

func resetableActionHandlerWithTimeout(timeout time.Duration) optionFunc {
	return func(a *resetableActionHandler) {
		a.timeout = timeout
	}
}

func (a *resetableActionHandler) Execute(ctx context.Context, req map[string]any) (res map[string]any, err error) {
	a.log.Debug(formatLogMessage("execute"))

	// Normalize error on exit, always return nil as error and encode it into result as per current contract
	defer func() {
		if err != nil {
			res = renderResult(res, err)
			err = nil
		}
		if a.pub != nil {
			a.live.enqueueResponse(a.pub, req, res)
		}
	}()

	res, used, err := a.execute(ctx, req)
	if err != nil {
		a.log.Error(formatLogMessage("execute error: %v", err))
		if !isBrokenPipeOrEOFError(err) {
			// Keep res: it may hold a partial count next to the error.
			return res, err
		}

		a.log.Info(formatLogMessage("broken pipe error, retry the action with timeout: %v", a.timeout))

		// Set the timer for timeout
		t := time.NewTimer(a.timeout)
		defer t.Stop()

		// Wait for either:
		// 1. The handler that failed to be replaced, which may have happened already
		// 2. Timeout
		// 3. Context cancelation
		select {
		case <-used.replaced:
			if a.attached().ah == nil {
				a.log.Debug(formatLogMessage("action handler cleared, exiting"))
				return nil, errActionCanceled
			}
			a.log.Debug(formatLogMessage("got new action handler, retrying the action"))
			res, _, err = a.execute(ctx, req)
			return res, err
		case <-t.C:
			a.log.Debug(formatLogMessage("action retry timed out, with timeout value: %v", a.timeout))
			return nil, errActionTimeout
		case <-ctx.Done():
			a.log.Debug(formatLogMessage("action retry canceled, context: %v", ctx.Err()))
			return nil, ctx.Err()
		}
	}
	return res, nil
}

func formatLogMessage(format string, args ...any) string {
	return "resetable action handler: " + fmt.Sprintf(format, args...)
}

func renderResult(res map[string]any, err error) map[string]any {
	if res == nil {
		now := time.Now().UTC()
		res = map[string]any{
			"started_at":   now.Format(time.RFC3339Nano),
			"completed_at": now.Format(time.RFC3339Nano),
		}
	}
	if err != nil {
		res["error"] = err.Error()
	}
	return res
}

// execute runs the action on the attached handler once no other action is
// running. It also returns the attachment it used, so that the caller can wait
// for that handler to be replaced.
func (a *resetableActionHandler) execute(ctx context.Context, req map[string]any) (map[string]any, attachment, error) {
	select {
	case a.running <- struct{}{}:
		defer func() { <-a.running }()
	case <-ctx.Done():
		return nil, attachment{}, ctx.Err()
	}

	used := a.attached()
	if used.ah == nil {
		return nil, used, errActionHandlerIsNotSet
	}

	// The current action handler always returns result and error set as a property in the result
	var err error
	res, _ := used.ah.Execute(ctx, req)
	if e, ok := res["error"]; ok {
		if emsg, ok := e.(string); ok {
			err = errors.New(emsg)
		}
	}
	return res, used, err
}

// Name returns the name of the attached action handler, or "" without one.
func (a *resetableActionHandler) Name() string {
	if ah := a.attached().ah; ah != nil {
		return ah.Name()
	}
	return ""
}

// Attach sets the handler for the next actions. An action that is already
// running finishes on the handler it started with.
func (a *resetableActionHandler) Attach(ah client.Action) {
	a.replace(ah)
}

// Clear removes the handler. An action waiting to be retried is canceled.
func (a *resetableActionHandler) Clear() {
	a.replace(nil)
}

func (a *resetableActionHandler) attached() attachment {
	a.mx.Lock()
	defer a.mx.Unlock()
	return a.current
}

func (a *resetableActionHandler) replace(ah client.Action) {
	a.mx.Lock()
	defer a.mx.Unlock()
	close(a.current.replaced)
	a.current = attachment{ah: ah, replaced: make(chan struct{})}
}
