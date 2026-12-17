// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package metricset

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/metricbeat/mb"
	mbtest "github.com/elastic/beats/v7/metricbeat/mb/testing"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/paths"
	"github.com/elastic/beats/v7/pkg/version"
)

var (
	testPoint = &PointSpec{Name: "test.value", Unit: "1", Kind: Gauge}
	// metricsets of the module that return one point and request nothing
	testNames = []string{"test_1", "test_2", "test_3", "test_4", "test_5", "test_6"}
	// the next Fetch of panics_once panics, and of malformed_once returns a point that Build panics on, when set
	injectPanic, injectMalformed atomic.Bool
	// windowedPolls is the answer of the poll of the windowed metricset, which each test sets
	windowedPolls func(context.Context) ([]Point, Disposition, Reason)
)

// The module package registers the module, but it imports this package, so a
// test of this package does it itself.
func init() {
	if err := mb.Registry.AddModule(ModuleName, NewModule); err != nil {
		panic(err)
	}
	ok := func(context.Context, *MetricSet, InstanceInfo) ([]Point, Disposition, Reason) {
		return []Point{{Spec: testPoint, Value: 1}}, "", ""
	}
	floor := version.MustNew("8.0.0")
	for _, name := range testNames {
		Register(Spec{Name: name, Floor: floor, Fetch: ok})
	}
	Register(Spec{Name: "task_manager", Floor: floor, TaskManager: true, Fetch: ok})
	Register(Spec{Name: "windowed", Floor: floor, Window: true, Fetch: func(ctx context.Context, _ *MetricSet, _ InstanceInfo) ([]Point, Disposition, Reason) {
		return windowedPolls(ctx)
	}})
	Register(Spec{Name: "panics_once", Floor: floor, Fetch: func(ctx context.Context, m *MetricSet, i InstanceInfo) ([]Point, Disposition, Reason) {
		if injectPanic.Swap(false) {
			panic("injected")
		}
		return ok(ctx, m, i)
	}})
	Register(Spec{Name: "malformed_once", Floor: floor, Fetch: func(ctx context.Context, m *MetricSet, i InstanceInfo) ([]Point, Disposition, Reason) {
		if injectMalformed.Swap(false) {
			// Attrs is shorter than AttrKeys.
			return []Point{{Spec: &PointSpec{Name: "test.malformed", Unit: "1", Kind: Gauge, AttrKeys: []string{"k"}}}}, "", ""
		}
		return ok(ctx, m, i)
	}})
}

func newMetricSets(t *testing.T, cfg map[string]any) []*MetricSet {
	t.Helper()
	cfg["module"] = ModuleName
	var out []*MetricSet
	for _, ms := range mbtest.NewMetricSets(t, cfg) {
		out = append(out, ms.(*MetricSet))
	}
	return out
}

// newObservedMetricSet is newMetricSets for one metricset, with a logger whose
// entries the test can read.
func newObservedMetricSet(t *testing.T, cfg map[string]any) (*MetricSet, *observer.ObservedLogs) {
	t.Helper()
	cfg["module"] = ModuleName
	c, err := conf.NewConfigFrom(cfg)
	require.NoError(t, err)
	logger, logs := logptest.NewTestingLoggerWithObserver(t, "")
	_, metricsets, err := mb.NewModule(c, mb.Registry, beat.Info{Paths: paths.New(), UserAgent: "test", Logger: logger})
	require.NoError(t, err)
	require.Len(t, metricsets, 1)
	return metricsets[0].(*MetricSet), logs
}

// loggedFaults counts the warnings and errors that were logged.
func loggedFaults(logs *observer.ObservedLogs) int {
	return logs.Filter(func(e observer.LoggedEntry) bool { return e.Level >= zapcore.WarnLevel }).Len()
}

// fetchAt makes the metricsets fetch at the time, one after the other, and returns what they report.
func fetchAt(t *testing.T, at time.Time, metricsets ...*MetricSet) []mb.Event {
	t.Helper()
	r := new(mbtest.CapturingReporterV2)
	for _, m := range metricsets {
		m.now = func() time.Time { return at }
		assert.NoError(t, m.Fetch(t.Context(), r))
	}
	return r.GetEvents()
}

func decodeEvent(t *testing.T, e mb.Event) (pmetric.ResourceMetrics, []decodedMetric) {
	t.Helper()
	payload, err := base64.StdEncoding.DecodeString(e.ModuleFields["otlp"].(string))
	require.NoError(t, err)
	rm, sm := roundTrip(t, payload)
	return rm, decodeMetrics(sm)
}

// requireStatus checks that the event holds only the status point of the metricset.
func requireStatus(t *testing.T, e mb.Event, metricset string, d Disposition, r Reason) {
	t.Helper()
	_, metrics := decodeEvent(t, e)
	require.Len(t, metrics, 1)
	require.Equal(t, "autoops.kibana.collection.status", metrics[0].Name)
	require.Len(t, metrics[0].Points, 1)
	assert.Equal(t, map[string]any{
		"autoops.kibana.collection.metricset":   metricset,
		"autoops.kibana.collection.disposition": string(d),
		"autoops.kibana.collection.reason":      string(r),
	}, metrics[0].Points[0].Attrs)
}

// statusServer answers /api/status, and nothing else, with the status and body, and counts the requests.
func statusServer(t *testing.T, status int, body string, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	return serve(t, map[string]http.HandlerFunc{"/api/status": func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		answer(status, body)(w, r)
	}})
}

func TestFetchEmitsOncePerBoundaryStampedWithIt(t *testing.T) {
	var requests atomic.Int32
	srv := statusServer(t, 200, fixture(t, "status.healthy.8.7.1.json"), &requests)
	m := newMetricSets(t, map[string]any{"metricsets": []string{"test_1"}, "hosts": []string{srv.URL}})[0]

	// Three ticks in one boundary: only the first emits.
	events := fetchAt(t, testTime.Add(7*time.Second), m)
	events = append(events, fetchAt(t, testTime.Add(17*time.Second), m)...)
	events = append(events, fetchAt(t, testTime.Add(29*time.Second), m)...)
	require.Len(t, events, 1)
	assert.Equal(t, testTime, events[0].Timestamp)
	_, metrics := decodeEvent(t, events[0])
	require.Len(t, metrics, 1)
	assert.Equal(t, "test.value", metrics[0].Name)
	assert.Equal(t, tsNanos, metrics[0].Points[0].Time)

	next := fetchAt(t, testTime.Add(bucketInterval+time.Second), m)
	require.Len(t, next, 1)
	assert.Equal(t, testTime.Add(bucketInterval), next[0].Timestamp)
	assert.EqualValues(t, 2, requests.Load(), "one identity request per boundary")
}

func TestIdentityFaultsGiveOneStatusPointPerBoundary(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		file        string
		disposition Disposition
		reason      Reason
	}{
		{"401", 401, "status.unauthorized.8.7.1.json", DispositionUnauthorized, ReasonHTTP401},
		{"redacted", 200, "status.redacted.9.6.0.json", DispositionUnauthorized, ReasonRedactedResponse},
		{"503", 503, "status.degraded.8.7.1.json", DispositionObservationUnavailable, ReasonHTTP5xx},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := statusServer(t, tc.status, fixture(t, tc.file), &requests)
			m := newMetricSets(t, map[string]any{"metricsets": []string{"test_1"}, "hosts": []string{srv.URL}})[0]

			for i := range 2 {
				at := testTime.Add(time.Duration(i) * bucketInterval)
				events := fetchAt(t, at.Add(time.Second), m)
				events = append(events, fetchAt(t, at.Add(10*time.Second), m)...)
				require.Len(t, events, 1)
				assert.Equal(t, at, events[0].Timestamp)
				requireStatus(t, events[0], "test_1", tc.disposition, tc.reason)
			}
			assert.EqualValues(t, 2, requests.Load())
		})
	}
}

func TestPanicGivesAStatusPointAndTheNextFetchWorks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		metricset string
		inject    *atomic.Bool
	}{
		{"Spec.Fetch panics", "panics_once", &injectPanic},
		{"Build panics on a point that does not fit its spec", "malformed_once", &injectMalformed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := statusServer(t, 200, fixture(t, "status.healthy.8.7.1.json"), &requests)
			m := newMetricSets(t, map[string]any{"metricsets": []string{tc.metricset}, "hosts": []string{srv.URL}})[0]

			tc.inject.Store(true)
			events := fetchAt(t, testTime, m)
			require.Len(t, events, 1)
			assert.Equal(t, testTime, events[0].Timestamp)
			requireStatus(t, events[0], tc.metricset, DispositionObservationUnavailable, ReasonPanic)

			events = fetchAt(t, testTime.Add(bucketInterval), m)
			require.Len(t, events, 1)
			_, metrics := decodeEvent(t, events[0])
			require.Len(t, metrics, 1)
			assert.Equal(t, "test.value", metrics[0].Name)
		})
	}
}

func TestRoleGate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cfg      map[string]any
		status   Reason // of the status point, none when the metricset collects
		requests int32
	}{
		{"ui by the setting", map[string]any{"role": "ui"}, ReasonRoleSetting, 0},
		{"ui by the component", map[string]any{"fields": map[string]any{"ece.component": "kibana-ui"}}, ReasonECEComponent, 0},
		{"invalid setting is ignored", map[string]any{"role": "boss", "fields": map[string]any{"ece.component": "kibana-ui"}}, ReasonECEComponent, 0},
		{"background tasks", map[string]any{"role": "background_tasks"}, "", 1},
		{"unknown role", map[string]any{}, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			srv := statusServer(t, 200, fixture(t, "status.healthy.8.7.1.json"), &requests)
			tc.cfg["metricsets"], tc.cfg["hosts"] = []string{"task_manager"}, []string{srv.URL}

			events := fetchAt(t, testTime, newMetricSets(t, tc.cfg)...)

			require.Len(t, events, 1)
			if tc.status != "" {
				requireStatus(t, events[0], "task_manager", DispositionRoleNotApplicable, tc.status)
			}
			assert.Equal(t, tc.requests, requests.Load())
		})
	}
}

func TestTwoPortsOfOneHostKeepTwoIdentities(t *testing.T) {
	var requests atomic.Int32
	a := statusServer(t, 200, fixture(t, "status.healthy.8.0.1.json"), &requests)
	b := statusServer(t, 200, fixture(t, "status.healthy.9.6.0.json"), &requests)
	ms := newMetricSets(t, map[string]any{"metricsets": []string{"test_1"}, "hosts": []string{a.URL, b.URL}})
	require.Len(t, ms, 2)

	events := fetchAt(t, testTime, ms...)

	require.Len(t, events, 2)
	rmA, _ := decodeEvent(t, events[0])
	rmB, _ := decodeEvent(t, events[1])
	idA, _ := rmA.Resource().Attributes().Get("service.instance.id")
	idB, _ := rmB.Resource().Attributes().Get("service.instance.id")
	assert.Equal(t, "4057f231-3adc-48e4-a24e-ba028afaa522", idA.Str())
	assert.Equal(t, "a252256e-7484-45cc-87d5-5d5b4aca459d", idB.Str())
	assert.EqualValues(t, 2, requests.Load())
}

func TestSixMetricsetsOfOneHostMakeOneIdentityRequest(t *testing.T) {
	var requests atomic.Int32
	srv := serve(t, map[string]http.HandlerFunc{"/api/status": func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		// Long enough for the other metricsets to queue behind this request.
		time.Sleep(100 * time.Millisecond)
		answer(200, fixture(t, "status.healthy.8.7.1.json"))(w, r)
	}})
	ms := newMetricSets(t, map[string]any{"metricsets": testNames, "hosts": []string{srv.URL}})
	require.Len(t, ms, 6)

	var wg sync.WaitGroup
	events := make([][]mb.Event, len(ms))
	for i, m := range ms {
		wg.Go(func() { events[i] = fetchAt(t, testTime, m) })
	}
	wg.Wait()

	for _, e := range events {
		assert.Len(t, e, 1)
	}
	assert.EqualValues(t, 1, requests.Load())
}

func TestFetchEndsAtTheShorterOfTimeoutAndPeriod(t *testing.T) {
	for _, tc := range []struct{ name, period, timeout string }{
		{"timeout is shorter", "10s", "200ms"},
		{"period is shorter", "200ms", "10s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := serve(t, map[string]http.HandlerFunc{"/api/status": func(_ http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			}})
			m := newMetricSets(t, map[string]any{
				"metricsets": []string{"test_1"}, "hosts": []string{srv.URL}, "period": tc.period, "timeout": tc.timeout,
			})[0]

			start := time.Now()
			events := fetchAt(t, testTime, m)

			require.Len(t, events, 1)
			requireStatus(t, events[0], "test_1", DispositionObservationUnavailable, ReasonTimeout)
			assert.Less(t, time.Since(start), 5*time.Second)
		})
	}
}

// TestCancelledFetchReportsNothing checks that a Fetch cut by the cancellation of
// its context, which is the module entry stopping, emits and logs nothing, while
// one that reaches its own deadline still reports the timeout.
func TestCancelledFetchReportsNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{"deadline", false},
		{"cancelled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requested := make(chan struct{})
			srv := serve(t, map[string]http.HandlerFunc{"/api/status": func(_ http.ResponseWriter, r *http.Request) {
				close(requested)
				<-r.Context().Done()
			}})
			m, logs := newObservedMetricSet(t, map[string]any{
				"metricsets": []string{"test_1"}, "hosts": []string{srv.URL}, "timeout": "500ms",
			})
			m.now = func() time.Time { return testTime }
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				go func() {
					<-requested
					cancel()
				}()
			}

			r := new(mbtest.CapturingReporterV2)
			require.NoError(t, m.Fetch(ctx, r))

			events := r.GetEvents()
			if tc.cancel {
				assert.Empty(t, events)
				assert.Zero(t, loggedFaults(logs))
				return
			}
			require.Len(t, events, 1)
			requireStatus(t, events[0], "test_1", DispositionObservationUnavailable, ReasonTimeout)
			assert.Equal(t, 1, loggedFaults(logs))
		})
	}
}

func TestNewFetchCloseCyclesDoNotLeakGoroutines(t *testing.T) {
	srv := serve(t, map[string]http.HandlerFunc{"/api/status": answer(200, fixture(t, "status.healthy.8.7.1.json"))})
	cycle := func() {
		m := newMetricSets(t, map[string]any{"metricsets": []string{"test_1"}, "hosts": []string{srv.URL}})[0]
		require.Len(t, fetchAt(t, testTime, m), 1)
		require.NoError(t, m.Close())
	}
	cycle() // starts what a cycle leaves running for good, such as the first server connection
	before := runtime.NumGoroutine()

	for range 50 {
		cycle()
	}

	assert.Eventually(t, func() bool { return runtime.NumGoroutine() <= before }, 5*time.Second, 20*time.Millisecond,
		"goroutines: %d before, %d after", before, runtime.NumGoroutine())
}

// windowedMetricSet returns the windowed metricset, which polls a server that answers /api/status with a 200.
func windowedMetricSet(t *testing.T, cfg map[string]any) *MetricSet {
	t.Helper()
	srv := statusServer(t, 200, fixture(t, "status.healthy.8.7.1.json"), new(atomic.Int32))
	cfg["metricsets"], cfg["hosts"] = []string{"windowed"}, []string{srv.URL}
	return newMetricSets(t, cfg)[0]
}

func TestWindowReportsTheSumOfItsPollsAtTheNextBoundary(t *testing.T) {
	sum := &PointSpec{Name: "test.sum", Unit: "1", Kind: DeltaSum}
	gauge := &PointSpec{Name: "test.gauge", Unit: "1", Kind: Gauge}
	var polls int
	windowedPolls = func(context.Context) ([]Point, Disposition, Reason) {
		polls++
		return []Point{{Spec: sum, Value: float64(polls)}, {Spec: gauge, Value: float64(polls)}}, "", ""
	}
	m := windowedMetricSet(t, map[string]any{})

	// Three polls in the boundary that opens the window: nothing is reported yet.
	var events []mb.Event
	for _, s := range []time.Duration{1, 11, 21} {
		events = append(events, fetchAt(t, testStart.Add(s*time.Second), m)...)
	}
	require.Empty(t, events)

	// The first tick of the next boundary reports the window, and its poll opens the next.
	events = fetchAt(t, testStart.Add(bucketInterval+time.Second), m)
	require.Len(t, events, 1)
	assert.Equal(t, testTime, events[0].Timestamp)
	_, metrics := decodeEvent(t, events[0])
	require.Len(t, metrics, 2)
	assert.Equal(t, []decodedPoint{{Start: startNanos, Time: tsNanos, Attrs: map[string]any{}, Value: int64(6)}}, metrics[0].Points, "the sum of three polls, from the start of the window")
	assert.Equal(t, []decodedPoint{{Time: tsNanos, Attrs: map[string]any{}, Value: int64(3)}}, metrics[1].Points, "the latest of the gauge")

	assert.Empty(t, fetchAt(t, testTime.Add(11*time.Second), m))
	events = fetchAt(t, testTime.Add(bucketInterval+time.Second), m)
	require.Len(t, events, 1)
	_, metrics = decodeEvent(t, events[0])
	assert.EqualValues(t, 4+5, metrics[0].Points[0].Value, "the poll of the tick that reported the first window is in the second")
	assert.Equal(t, pcommon.NewTimestampFromTime(testTime), metrics[0].Points[0].Start)
}

func TestWindowFaultsGiveOneStatusPointPerBoundary(t *testing.T) {
	var requests atomic.Int32
	srv := statusServer(t, 401, fixture(t, "status.unauthorized.8.7.1.json"), &requests)
	m := newMetricSets(t, map[string]any{"metricsets": []string{"windowed"}, "hosts": []string{srv.URL}})[0]
	windowedPolls = func(context.Context) ([]Point, Disposition, Reason) {
		t.Error("the endpoint is not requested without an identity")
		return nil, "", ""
	}

	var events []mb.Event
	for i := range 7 { // ticks of 10 s over three boundaries
		events = append(events, fetchAt(t, testStart.Add(time.Duration(i)*10*time.Second+time.Second), m)...)
	}

	require.Len(t, events, 2)
	for i, e := range events {
		assert.Equal(t, testTime.Add(time.Duration(i)*bucketInterval), e.Timestamp)
		requireStatus(t, e, "windowed", DispositionUnauthorized, ReasonHTTP401)
	}
	assert.EqualValues(t, 3, requests.Load(), "one identity request per boundary")
}

func TestWindowPanicIsAFailedPollAndTheNextPollWorks(t *testing.T) {
	sum := &PointSpec{Name: "test.sum", Unit: "1", Kind: DeltaSum}
	var polls int
	windowedPolls = func(context.Context) ([]Point, Disposition, Reason) {
		if polls++; polls == 2 {
			panic("injected")
		}
		return []Point{{Spec: sum, Value: 1}}, "", ""
	}
	m := windowedMetricSet(t, map[string]any{})

	for _, s := range []time.Duration{1, 11, 21} {
		fetchAt(t, testStart.Add(s*time.Second), m)
	}
	events := fetchAt(t, testTime.Add(time.Second), m)

	require.Len(t, events, 1)
	_, metrics := decodeEvent(t, events[0])
	require.Len(t, metrics, 2)
	assert.EqualValues(t, 2, metrics[0].Points[0].Value, "the polls that did not panic")
	assert.Equal(t, map[string]any{
		"autoops.kibana.collection.metricset":   "windowed",
		"autoops.kibana.collection.disposition": string(DispositionObservationUnavailable),
		"autoops.kibana.collection.reason":      string(ReasonPanic),
	}, metrics[1].Points[0].Attrs)
}

func TestWindowPollThatPanicsWhenAddedIsAFailedPoll(t *testing.T) {
	// Merging the second poll into the first reads a count that is not there.
	windowedPolls = func(context.Context) ([]Point, Disposition, Reason) {
		return []Point{{Spec: histogramSpec, Counts: []uint64{1}, Bounds: []float64{10, 20}}}, "", ""
	}
	m := windowedMetricSet(t, map[string]any{})

	require.NotPanics(t, func() {
		fetchAt(t, testStart.Add(time.Second), m)
		fetchAt(t, testStart.Add(11*time.Second), m)
	})
	events := fetchAt(t, testTime.Add(time.Second), m)

	require.Len(t, events, 1)
	_, metrics := decodeEvent(t, events[0])
	require.Len(t, metrics, 2)
	assert.Equal(t, map[string]any{
		"autoops.kibana.collection.metricset":   "windowed",
		"autoops.kibana.collection.disposition": string(DispositionObservationUnavailable),
		"autoops.kibana.collection.reason":      string(ReasonPanic),
	}, metrics[1].Points[0].Attrs)
}

func TestWindowThatDoesNotFitItsSpecGivesAStatusPoint(t *testing.T) {
	// Attrs is shorter than AttrKeys, which Build panics on.
	malformed := &PointSpec{Name: "test.malformed", Unit: "1", Kind: DeltaSum, AttrKeys: []string{"k"}}
	var polls int
	windowedPolls = func(context.Context) ([]Point, Disposition, Reason) {
		if polls++; polls == 1 {
			return []Point{{Spec: malformed, Value: 1}}, "", ""
		}
		return []Point{{Spec: testPoint, Value: 1}}, "", ""
	}
	m := windowedMetricSet(t, map[string]any{})
	fetchAt(t, testStart.Add(time.Second), m)

	events := fetchAt(t, testTime.Add(time.Second), m)
	require.Len(t, events, 1)
	assert.Equal(t, testTime, events[0].Timestamp)
	requireStatus(t, events[0], "windowed", DispositionObservationUnavailable, ReasonPanic)

	events = fetchAt(t, testTime.Add(bucketInterval+time.Second), m)
	require.Len(t, events, 1)
	_, metrics := decodeEvent(t, events[0])
	assert.Equal(t, "test.value", metrics[0].Name)
}

func TestWindowIsReportedBeforeThePollIsMade(t *testing.T) {
	r := new(mbtest.CapturingReporterV2)
	var reported int
	windowedPolls = func(context.Context) ([]Point, Disposition, Reason) {
		reported = len(r.GetEvents())
		return []Point{{Spec: testPoint, Value: 1}}, "", ""
	}
	m := windowedMetricSet(t, map[string]any{})
	for _, at := range []time.Time{testStart.Add(time.Second), testTime.Add(time.Second)} {
		m.now = func() time.Time { return at }
		require.NoError(t, m.Fetch(t.Context(), r))
	}

	assert.Equal(t, 1, reported, "the poll of the tick that reports the window runs after the report")
}

// TestCancelledWindowPollIsNotCounted checks that a poll cut by the cancellation
// of its context, which is the module entry stopping, is not counted as a failed
// poll and logs nothing, while one that reaches its deadline still is.
func TestCancelledWindowPollIsNotCounted(t *testing.T) {
	sum := &PointSpec{Name: "test.sum", Unit: "1", Kind: DeltaSum}
	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{"deadline", false},
		{"cancelled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := statusServer(t, 200, fixture(t, "status.healthy.8.7.1.json"), new(atomic.Int32))
			m, logs := newObservedMetricSet(t, map[string]any{
				"metricsets": []string{"windowed"}, "hosts": []string{srv.URL}, "timeout": "200ms",
			})
			cutCtx, cut := context.WithCancel(t.Context())
			defer cut()
			var polls int
			windowedPolls = func(ctx context.Context) ([]Point, Disposition, Reason) {
				if polls++; polls != 2 {
					return []Point{{Spec: sum, Value: 1}}, "", ""
				}
				// The second poll hangs until its context ends and fails like the request it cuts.
				if tc.cancel {
					cut()
				}
				<-ctx.Done()
				d, why := Classify(ctx.Err(), 0)
				return nil, d, why
			}

			r := new(mbtest.CapturingReporterV2)
			fetch := func(ctx context.Context, at time.Time) {
				m.now = func() time.Time { return at }
				require.NoError(t, m.Fetch(ctx, r))
			}
			fetch(t.Context(), testStart.Add(time.Second))
			fetch(cutCtx, testStart.Add(11*time.Second))
			fetch(t.Context(), testStart.Add(21*time.Second))
			require.Empty(t, r.GetEvents())
			fetch(t.Context(), testTime.Add(time.Second))

			events := r.GetEvents()
			require.Len(t, events, 1)
			_, metrics := decodeEvent(t, events[0])
			require.NotEmpty(t, metrics)
			assert.Equal(t, "test.sum", metrics[0].Name)
			assert.EqualValues(t, 2, metrics[0].Points[0].Value, "the polls that were not cut")
			if tc.cancel {
				assert.Len(t, metrics, 1, "no status point for a poll that was cancelled")
				assert.Zero(t, loggedFaults(logs))
				return
			}
			require.Len(t, metrics, 2)
			assert.Equal(t, map[string]any{
				"autoops.kibana.collection.metricset":   "windowed",
				"autoops.kibana.collection.disposition": string(DispositionObservationUnavailable),
				"autoops.kibana.collection.reason":      string(ReasonTimeout),
			}, metrics[1].Points[0].Attrs)
			assert.Equal(t, 1, loggedFaults(logs))
		})
	}
}

func TestChangedTellsASnapshotThatDidNotChange(t *testing.T) {
	m := windowedMetricSet(t, map[string]any{})

	assert.True(t, m.Changed("a", "t1"), "the first one is a change")
	assert.False(t, m.Changed("a", "t1"))
	assert.True(t, m.Changed("a", "t2"))
	assert.True(t, m.Changed("b", "t2"), "keys are apart")
	assert.False(t, m.Changed("b", "t2"))
}
