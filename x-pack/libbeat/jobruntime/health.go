// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"sync"

	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp"
)

// Health is an input's status, as it reports it through its status reporter.
type Health struct {
	Status  status.Status
	Message string
}

// healthRecorder is a job's status reporter. It logs every status change and
// keeps the last status for the Report. Stopping and Stopped are logged but not
// kept: the input reports them at the end of every job.
type healthRecorder struct {
	log *logp.Logger

	mu       sync.Mutex
	reported Health // the last status reported, logged once
	last     Health // the last status kept for the Report
}

func (h *healthRecorder) UpdateStatus(s status.Status, msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	update := Health{Status: s, Message: msg}
	if update != h.reported {
		h.reported = update
		h.log.Infof("Status change to %s: %s", s, msg)
	}
	if s == status.Stopping || s == status.Stopped {
		return
	}
	h.last = update
}

func (h *healthRecorder) get() Health {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
}
