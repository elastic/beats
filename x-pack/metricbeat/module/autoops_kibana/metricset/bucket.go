// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import "time"

// bucketInterval is the emission interval. Metricbeat ticks are not aligned to
// the wall clock, so the metricsets derive the boundary themselves.
const bucketInterval = 30 * time.Second

// Emitter tells a metricset whether it has already emitted for the current
// boundary. It is used by one metricset, which calls Fetch from one goroutine.
type Emitter struct{ last time.Time }

// Due returns the boundary now falls in and whether this is the first call for it.
func (e *Emitter) Due(now time.Time) (boundary time.Time, ok bool) {
	boundary = now.Truncate(bucketInterval)
	if boundary.Equal(e.last) {
		return boundary, false
	}
	e.last = boundary
	return boundary, true
}
