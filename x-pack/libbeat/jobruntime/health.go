// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"sync"

	"github.com/elastic/beats/v7/libbeat/management/status"
)

// Health is a component's status, as it reports it to Elastic Agent.
type Health struct {
	Status  status.Status
	Message string
}

// healthRecorder is the status reporter of a job's component: it keeps the
// last status reported. Stopping and Stopped are not kept: a component that
// ends after its one cycle reports them at the end of every job, and they
// say nothing about its health.
type healthRecorder struct {
	mu   sync.Mutex
	last Health
}

func (h *healthRecorder) UpdateStatus(s status.Status, msg string) {
	if s == status.Stopping || s == status.Stopped {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.last = Health{Status: s, Message: msg}
}

func (h *healthRecorder) get() Health {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
}
