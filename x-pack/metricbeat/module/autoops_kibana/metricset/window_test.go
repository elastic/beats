// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package metricset

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

var (
	sumSpec       = &PointSpec{Name: "test.sum", Unit: "1", Kind: DeltaSum, AttrKeys: []string{"k"}}
	gaugeSpec     = &PointSpec{Name: "test.gauge", Unit: "1", Kind: Gauge}
	cumulSpec     = &PointSpec{Name: "test.cumulative", Unit: "1", Kind: CumulativeSum}
	histogramSpec = &PointSpec{Name: "test.histogram", Unit: "s", Kind: DeltaHistogram}
)

func TestWindowSumsEachSeries(t *testing.T) {
	w := newWindow(testStart)

	w.add([]Point{
		{Spec: sumSpec, Attrs: []string{"a"}, Value: 1},
		{Spec: gaugeSpec, Value: 10},
		{Spec: cumulSpec, Value: 100},
		{Spec: histogramSpec, Counts: []uint64{1, 0}, Bounds: []float64{0.1}},
	}, "", "")
	w.add([]Point{
		{Spec: sumSpec, Attrs: []string{"b"}, Value: 5},
		{Spec: gaugeSpec, Value: 20},
		{Spec: cumulSpec, Value: 200},
		{Spec: histogramSpec, Counts: []uint64{2, 3, 1}, Bounds: []float64{0.1, 0.2}},
	}, "", "")
	w.add([]Point{
		{Spec: sumSpec, Attrs: []string{"a"}, Value: 2},
		{Spec: histogramSpec, Counts: []uint64{0, 0}, Bounds: []float64{0.1}},
	}, "", "")

	got := w.points("test")

	assert.Equal(t, []Point{
		{Spec: sumSpec, Attrs: []string{"a"}, Value: 3},
		{Spec: sumSpec, Attrs: []string{"b"}, Value: 5},
		{Spec: gaugeSpec, Value: 20},
		{Spec: cumulSpec, Value: 200},
		{Spec: histogramSpec, Counts: []uint64{3, 3, 1}, Bounds: []float64{0.1, 0.2}},
	}, got, "points of a spec are together, in the order the specs first appeared")
}

func TestMergeBucketsOfHistogramsOfDifferentLength(t *testing.T) {
	a := &Point{Counts: []uint64{4, 0, 2, 7}, Bounds: []float64{0.1, 0.2, 0.3}}
	b := &Point{Counts: []uint64{1, 5}, Bounds: []float64{0.1}}

	bounds, counts := mergeBuckets(a, b)

	assert.Equal(t, []float64{0.1, 0.2, 0.3}, bounds)
	assert.Equal(t, []uint64{5, 0, 2, 12}, counts)
}

func TestWindowPoints(t *testing.T) {
	ok := []Point{{Spec: sumSpec, Attrs: []string{"a"}, Value: 1}}
	sum := func(n float64, status ...Point) []Point {
		return append([]Point{{Spec: sumSpec, Attrs: []string{"a"}, Value: n}}, status...)
	}
	status := func(d Disposition, r Reason) Point { return StatusPoint("test", d, r) }

	for _, tc := range []struct {
		name  string
		polls func(w *window)
		want  []Point
	}{
		{
			name:  "every poll gave points",
			polls: func(w *window) { w.add(ok, "", ""); w.add(ok, "", ""); w.add(ok, "", "") },
			want:  sum(3),
		},
		{
			name: "some polls failed: the sums and one observation_unavailable point",
			polls: func(w *window) {
				w.add(ok, "", "")
				w.add(nil, DispositionObservationUnavailable, ReasonTimeout)
				w.add(ok, "", "")
				w.add(ok, "", "")
			},
			want: sum(3, status(DispositionObservationUnavailable, ReasonTimeout)),
		},
		{
			name: "a failure of another disposition is observation_unavailable in a partial window",
			polls: func(w *window) {
				w.add(ok, "", "")
				w.add(nil, DispositionUnauthorized, ReasonHTTP401)
			},
			want: sum(1, status(DispositionObservationUnavailable, ReasonHTTP401)),
		},
		{
			name: "all polls failed: the status of the last",
			polls: func(w *window) {
				w.add(nil, DispositionObservationUnavailable, ReasonTimeout)
				w.add(nil, DispositionUnauthorized, ReasonHTTP401)
			},
			want: []Point{status(DispositionUnauthorized, ReasonHTTP401)},
		},
		{
			name: "one poll was redacted: only that status",
			polls: func(w *window) {
				w.add(ok, "", "")
				w.add(nil, DispositionUnauthorized, ReasonRedactedResponse)
				w.add(nil, DispositionObservationUnavailable, ReasonTimeout)
				w.add(ok, "", "")
			},
			want: []Point{status(DispositionUnauthorized, ReasonRedactedResponse)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWindow(testStart)
			tc.polls(w)

			assert.Equal(t, tc.want, w.points("test"))
		})
	}
}
