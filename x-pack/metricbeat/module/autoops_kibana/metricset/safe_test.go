// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package metricset

import (
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func deref(p *int) int { return *p }

func TestSafe(t *testing.T) {
	boom := errors.New("boom")

	for _, tc := range []struct {
		name    string
		fn      func() error
		wantErr error
		wantMsg string // of a panic: the value and the stack, which names this file
	}{
		{name: "no error", fn: func() error { return nil }},
		{name: "an error passes through", fn: func() error { return boom }, wantErr: boom},
		{name: "panic with a string", fn: func() error { panic("bad index") }, wantErr: ErrPanic, wantMsg: "bad index"},
		{name: "panic with an error", fn: func() error { panic(boom) }, wantErr: ErrPanic, wantMsg: "boom"},
		{
			name:    "runtime panic",
			fn:      func() error { return fmt.Errorf("%d", deref(nil)) },
			wantErr: ErrPanic, wantMsg: "nil pointer dereference",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Safe(tc.fn)

			if tc.wantErr == nil {
				assert.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tc.wantErr)
			if tc.wantErr == boom {
				assert.NotErrorIs(t, err, ErrPanic)
				return
			}
			assert.Contains(t, err.Error(), tc.wantMsg)
			assert.Contains(t, err.Error(), "safe_test.go")
		})
	}
}

func TestLogLimiterAllowsEachReasonOncePerInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l LogLimiter

		for _, r := range []Reason{ReasonTimeout, ReasonDNS, ReasonPanic} {
			assert.True(t, l.Allow(r), "the first log of %s", r)
			assert.False(t, l.Allow(r), "the second log of %s", r)
		}

		time.Sleep(logInterval - time.Second)
		assert.False(t, l.Allow(ReasonTimeout), "before the interval has elapsed")

		time.Sleep(time.Second)
		assert.True(t, l.Allow(ReasonTimeout), "once the interval has elapsed")
		assert.False(t, l.Allow(ReasonTimeout))
		assert.True(t, l.Allow(ReasonDNS), "the interval of each reason runs on its own")
	})
}
