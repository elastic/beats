// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/elastic/beats/v7/metricbeat/mb"
	"github.com/elastic/beats/v7/metricbeat/mb/parse"
	"github.com/elastic/beats/v7/pkg/version"
)

// Spec describes a metricset of the module.
type Spec struct {
	Name string
	// Floor is the first version that serves the endpoint of the metricset.
	Floor *version.V
	// TaskManager marks an endpoint that only a process that runs background
	// tasks serves.
	TaskManager bool
	// Window makes the metricset poll at every tick instead of once per boundary.
	// At each boundary it reports the sum of the polls since the last one, stamped
	// with the start of that window: delta sums and delta histograms add up and
	// every other kind keeps the latest poll. A poll that fails counts against
	// the window, see window.points.
	Window bool
	// Fetch requests the endpoint and returns the points to report, or the
	// disposition and reason that say why there are none: a reason means failure.
	// For a Window it returns the points of one poll.
	Fetch func(ctx context.Context, m *MetricSet, info InstanceInfo) ([]Point, Disposition, Reason)
}

// Register adds the metricset of the spec to the module. A configuration that
// names no metricset runs all of them, because Cloud may omit `metricsets`.
func Register(spec Spec) {
	mb.Registry.MustAddMetricSet(ModuleName, spec.Name, func(base mb.BaseMetricSet) (mb.MetricSet, error) {
		module, ok := base.Module().(*Module)
		if !ok {
			return nil, fmt.Errorf("module %s is not created by the factory of the autoops_kibana package", base.Module().Name())
		}
		cfg := module.Config()
		return &MetricSet{
			BaseMetricSet: base,
			spec:          spec,
			module:        module,
			state:         module.attach(base.Host()),
			deadline:      min(cfg.Timeout, cfg.Period),
			now:           time.Now,
		}, nil
	}, mb.WithHostParser(parse.URLHostParserBuilder{DefaultScheme: "http"}.Build()), mb.DefaultMetricSet())
}

// MetricSet reports once per 30 s boundary, in one event, what its Spec collects
// from one Kibana process.
type MetricSet struct {
	mb.BaseMetricSet
	spec     Spec
	module   *Module
	state    *HostState
	client   *Client // of the Fetch in progress, for a Spec.Fetch to request with
	emitter  Emitter // of a metricset that is not a Window
	window   *window // of a Window, open once it has polled
	seen     map[string]string
	deadline time.Duration
	now      func() time.Time
}

// Fetch emits at the first tick of each boundary, or for a Window flushes the
// polls of the boundary that ended and polls. It always returns nil: the fault
// of an emission is a status point, not an error event. What runs after the
// boundary check is guarded, the payload build included, because a point of a
// Spec that does not fit its spec panics there; Metricbeat ends a metricset
// that panics until the next reload. A Fetch that its context cancels reports
// nothing: see points, and fetchWindow for a Window.
func (m *MetricSet) Fetch(ctx context.Context, r mb.ReporterV2) error {
	if m.spec.Window {
		m.fetchWindow(ctx, r)
		return nil
	}
	boundary, ok := m.emitter.Due(m.now())
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, m.deadline)
	defer cancel()

	m.report(r, boundary, boundary, func() ([]Point, bool) { return m.points(ctx, boundary) })
	return nil
}

// fetchWindow reports the window of the boundary that ended before it polls,
// so that a poll that hangs does not hold the event back. A poll that ctx
// cancelled, which Metricbeat only does when the module entry stops or reloads,
// is not a fault of the host: it is neither counted nor logged. A poll that
// reached its deadline is a failed poll. Adding the poll to the window is
// guarded like the poll: a panic there makes it a failed poll.
func (m *MetricSet) fetchWindow(ctx context.Context, r mb.ReporterV2) {
	boundary := m.now().Truncate(bucketInterval)
	if w := m.window; w != nil && boundary.After(w.start) {
		m.report(r, boundary, w.start, func() ([]Point, bool) { return w.points(m.Name()), true })
		m.window = nil
	}
	if m.window == nil {
		m.window = newWindow(boundary)
	}

	ctx, cancel := context.WithTimeout(ctx, m.deadline)
	defer cancel()
	var (
		pts []Point
		d   Disposition
		why Reason
	)
	if err := Safe(func() error { pts, d, why = m.collect(ctx, boundary); return nil }); err != nil {
		m.logPanic(err)
		d, why = DispositionObservationUnavailable, ReasonPanic
	} else if errors.Is(ctx.Err(), context.Canceled) {
		return
	} else if why != "" {
		m.logFault(d, why)
	}
	if err := Safe(func() error { m.window.add(pts, d, why); return nil }); err != nil {
		m.logPanic(err)
		m.window.add(nil, DispositionObservationUnavailable, ReasonPanic)
	}
}

// report emits the points that points returns, in one event stamped with the
// boundary, and the status point instead when that panics. It emits nothing
// when points returns false.
func (m *MetricSet) report(r mb.ReporterV2, boundary, start time.Time, points func() ([]Point, bool)) {
	err := Safe(func() error {
		pts, ok := points()
		if !ok {
			return nil
		}
		return m.emit(r, boundary, start, pts)
	})
	if errors.Is(err, ErrPanic) {
		m.logPanic(err)
		err = Safe(func() error {
			return m.emit(r, boundary, boundary, []Point{StatusPoint(m.Name(), DispositionObservationUnavailable, ReasonPanic)})
		})
	}
	if err != nil {
		m.Logger().Errorf("%s of %s: %v", m.Name(), m.Host(), err)
	}
}

// emit reports the points in one event stamped with the boundary. start is the
// start of the points that are not gauges.
func (m *MetricSet) emit(r mb.ReporterV2, boundary, start time.Time, pts []Point) error {
	payload, err := Build(m.state.Resource(m.Host(), m.module.role), m.Name(), boundary, start, pts)
	if err != nil {
		return err
	}
	r.Event(NewEvent(boundary, payload))
	return nil
}

// SetClock replaces the clock of the metricset. It is for the tests of the
// metricsets that register with this package, which cannot reach the clock.
func (m *MetricSet) SetClock(now func() time.Time) { m.now = now }

// Close lets the module know; the last metricset of the module closes its clients.
func (m *MetricSet) Close() error {
	m.module.release()
	return nil
}

// points returns what the metricset emits at the boundary: the points of its
// endpoint, or the one status point that says why there are none. It returns
// false when ctx was cancelled, which Metricbeat only does when the module entry
// stops or reloads: what was cut is not a fault of the host, so nothing is
// reported or logged. A ctx that reached its deadline is a timeout.
func (m *MetricSet) points(ctx context.Context, boundary time.Time) ([]Point, bool) {
	pts, d, r := m.collect(ctx, boundary)
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, false
	}
	if r == "" {
		return pts, true
	}
	m.logFault(d, r)
	return []Point{StatusPoint(m.Name(), d, r)}, true
}

// logFault and logPanic log once per reason per interval, so that a fault that
// lasts does not log at every poll.
func (m *MetricSet) logFault(d Disposition, r Reason) {
	if m.module.limiter.Allow(r) {
		m.Logger().Warnf("%s of %s reports %s: %s", m.Name(), m.Host(), d, r)
	}
}

func (m *MetricSet) logPanic(err error) {
	if m.module.limiter.Allow(ReasonPanic) {
		m.Logger().Errorf("%s of %s: %v", m.Name(), m.Host(), err)
	}
}

// Changed reports whether the stamp differs from the one the last call gave for
// the key of this metricset. A Window that polls an endpoint that serves its
// last snapshot until the next one is made uses it to add each snapshot once.
func (m *MetricSet) Changed(key, stamp string) bool {
	if m.seen[key] == stamp {
		return false
	}
	if m.seen == nil {
		m.seen = make(map[string]string)
	}
	m.seen[key] = stamp
	return true
}

func (m *MetricSet) collect(ctx context.Context, boundary time.Time) ([]Point, Disposition, Reason) {
	if m.spec.TaskManager && m.module.role == RoleUI {
		return nil, DispositionRoleNotApplicable, m.module.roleSource
	}

	var err error
	if m.client, err = m.module.client(m.HostData(), m.Logger()); err != nil {
		d, r := Classify(err, 0)
		return nil, d, r
	}
	info, err := m.state.Identity(ctx, m.client, boundary)
	if err != nil {
		// Identity only fails with an IdentityError.
		var failure *IdentityError
		errors.As(err, &failure)
		return nil, failure.Disposition, failure.Reason
	}
	if info.Version.LessThanMajorMinor(m.spec.Floor) {
		return nil, DispositionUnsupportedVersion, ReasonVersionBelowFloor
	}
	return m.spec.Fetch(ctx, m, info)
}
