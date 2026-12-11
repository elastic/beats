// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package metricset

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestEmitterDue(t *testing.T) {
	b := time.Date(2026, 12, 9, 12, 0, 30, 0, time.UTC)

	var e Emitter
	for _, tc := range []struct {
		name     string
		now      time.Time
		boundary time.Time
		due      bool
	}{
		{"1 ms before a boundary belongs to the previous one", b.Add(-time.Millisecond), b.Add(-30 * time.Second), true},
		{"1 ms after a boundary is a new one", b.Add(time.Millisecond), b, true},
		{"second tick in the window", b.Add(10 * time.Second), b, false},
		{"third tick in the window", b.Add(20 * time.Second), b, false},
		{"last instant of the window", b.Add(30*time.Second - time.Nanosecond), b, false},
		{"the next boundary itself", b.Add(30 * time.Second), b.Add(30 * time.Second), true},
	} {
		boundary, due := e.Due(tc.now)
		assert.Equal(t, tc.boundary, boundary, tc.name)
		assert.Equal(t, tc.due, due, tc.name)
	}
}
