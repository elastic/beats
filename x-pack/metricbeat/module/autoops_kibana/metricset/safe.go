// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// logInterval is how often one reason may log.
const logInterval = 5 * time.Minute

// ErrPanic is wrapped by the error Safe returns for a panic. The caller reports
// it as observation_unavailable with the reason panic.
var ErrPanic = errors.New("panic")

// Safe runs fn and returns its error. A panic of fn becomes an error that wraps
// ErrPanic and carries the stack, so the metricset stays alive for the next
// tick: Metricbeat ends a metricset that panics until the next reload.
func Safe(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w: %v\n%s", ErrPanic, r, debug.Stack())
		}
	}()
	return fn()
}

// LogLimiter lets each reason log once per logInterval, so a fault that lasts
// does not log at every emission. The reasons are a closed set, which bounds its
// memory. The zero value is ready to use and safe for concurrent use.
type LogLimiter struct {
	mu       sync.Mutex
	byReason map[Reason]*rate.Sometimes
}

// Allow reports whether the reason may log now. A true counts as a log.
func (l *LogLimiter) Allow(r Reason) bool {
	l.mu.Lock()
	s, ok := l.byReason[r]
	if !ok {
		if l.byReason == nil {
			l.byReason = make(map[Reason]*rate.Sometimes)
		}
		s = &rate.Sometimes{Interval: logInterval}
		l.byReason[r] = s
	}
	l.mu.Unlock()

	allowed := false
	s.Do(func() { allowed = true })
	return allowed
}
