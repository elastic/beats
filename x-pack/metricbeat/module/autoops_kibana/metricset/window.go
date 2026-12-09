// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"
)

// seriesKey identifies a series: the points of one spec with the same attribute values.
type seriesKey struct {
	spec  *PointSpec
	attrs string
}

// window is what a metricset of Spec.Window has polled since a boundary.
type window struct {
	start  time.Time
	series []Point
	index  map[seriesKey]int // of a series in series
	polled int               // the polls that gave points
	failed int
	fault  struct {
		disposition Disposition
		reason      Reason
	} // of the last poll that failed
	redacted bool
}

func newWindow(start time.Time) *window {
	return &window{start: start, index: make(map[seriesKey]int)}
}

// add records a poll: its points, or the disposition and reason that say why it
// has none.
func (w *window) add(pts []Point, d Disposition, r Reason) {
	if r != "" {
		w.failed++
		w.fault.disposition, w.fault.reason = d, r
		w.redacted = w.redacted || r == ReasonRedactedResponse
		return
	}
	w.polled++
	for _, p := range pts {
		w.merge(p)
	}
}

// merge adds the point to its series. A delta adds up, and any other kind keeps
// the latest.
func (w *window) merge(p Point) {
	key := seriesKey{spec: p.Spec, attrs: strings.Join(p.Attrs, "\x00")}
	i, ok := w.index[key]
	if !ok {
		w.index[key] = len(w.series)
		w.series = append(w.series, p)
		return
	}
	sum := &w.series[i]
	switch p.Spec.Kind {
	case DeltaSum:
		sum.Value += p.Value
	case DeltaHistogram:
		sum.Bounds, sum.Counts = mergeBuckets(sum, &p)
	default:
		sum.Value = p.Value
	}
}

// mergeBuckets adds the buckets of b to the buckets of a. Both come from one
// histogram of a Kibana, whose bounds are on a fixed grid, so equal bounds are
// the same bucket. A histogram has one more count than it has bounds.
func mergeBuckets(a, b *Point) ([]float64, []uint64) {
	counts := make(map[float64]uint64, len(a.Bounds)+len(b.Bounds))
	for _, p := range [...]*Point{a, b} {
		for i, bound := range p.Bounds {
			counts[bound] += p.Counts[i]
		}
	}
	bounds := slices.Sorted(maps.Keys(counts))
	merged := make([]uint64, len(bounds)+1)
	for i, bound := range bounds {
		merged[i] = counts[bound]
	}
	merged[len(bounds)] = a.Counts[len(a.Bounds)] + b.Counts[len(b.Bounds)]
	return bounds, merged
}

// points returns what the window reports. With no failed poll, that is the sums.
// A poll that was redacted, or no poll that gave points, leaves only the status
// point that says why. Otherwise the sums go out with one observation_unavailable
// point, because they miss what the failed polls would have added.
func (w *window) points(metricset string) []Point {
	switch {
	case w.redacted:
		return []Point{StatusPoint(metricset, DispositionUnauthorized, ReasonRedactedResponse)}
	case w.polled == 0:
		return []Point{StatusPoint(metricset, w.fault.disposition, w.fault.reason)}
	case w.failed == 0:
		return w.sums()
	}
	return append(w.sums(), StatusPoint(metricset, DispositionObservationUnavailable, w.fault.reason))
}

// sums returns the points with the points of a spec together, in the order the
// specs first appeared, as Build needs them.
func (w *window) sums() []Point {
	rank := make(map[*PointSpec]int)
	for _, p := range w.series {
		if _, ok := rank[p.Spec]; !ok {
			rank[p.Spec] = len(rank)
		}
	}
	slices.SortStableFunc(w.series, func(a, b Point) int { return cmp.Compare(rank[a.Spec], rank[b.Spec]) })
	return w.series
}
