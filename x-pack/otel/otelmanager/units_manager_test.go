// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package otelmanager

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/elastic/beats/v7/libbeat/common/reload"
	"github.com/elastic/beats/v7/libbeat/management"
	"github.com/elastic/beats/v7/libbeat/management/status"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/elastic-agent-client/v7/pkg/client"
	"github.com/elastic/elastic-agent-client/v7/pkg/proto"
)

func TestUnitsManagerAppliesUnitsAfterPostInit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, m := startUnitsManager(t)
		agent.setUnits(outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		synctest.Wait()

		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Empty(t, inputs.reloads(), "units must not be applied before the beat is ready")

		m.PostInit()
		synctest.Wait()
		assert.Equal(t, [][]string{{"a"}}, inputs.reloads(), "units received before the beat was ready should be applied once it is")
	})
}

func TestUnitsManagerDebouncesChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, _ := startReadyUnitsManager(t, outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		require.Equal(t, [][]string{{"a"}}, inputs.reloads())

		// Changes keep postponing the reload until they stop for unitsDebounce.
		agent.setUnits(outputUnit(), inputUnit(t, "a", "@every 1m", 1), inputUnit(t, "b", "@every 1m", 1))
		synctest.Wait()
		time.Sleep(unitsDebounce / 2)
		agent.setUnits(outputUnit(), inputUnit(t, "a", "@every 1m", 1), inputUnit(t, "b", "@every 1m", 1), inputUnit(t, "c", "@every 1m", 1))
		synctest.Wait()
		time.Sleep(unitsDebounce - time.Nanosecond)
		synctest.Wait()
		assert.Len(t, inputs.reloads(), 1, "changes should not be applied before they stop for unitsDebounce")

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		assert.Equal(t, [][]string{{"a"}, {"a", "b", "c"}}, inputs.reloads(), "changes should be applied together")
	})
}

func TestUnitsManagerAppliesModifiedAndRemovedUnits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, _ := startReadyUnitsManager(t, outputUnit(), inputUnit(t, "a", "@every 1m", 1), inputUnit(t, "b", "@every 1m", 1))
		applyUnits(agent, outputUnit(), inputUnit(t, "a", "@every 5m", 2))
		assert.Equal(t, []string{"@every 5m"}, inputs.last(), "the modified config should be applied")
		applyUnits(agent, outputUnit())

		assert.Equal(t, [][]string{{"a", "b"}, {"a"}, nil}, inputs.reloads())
	})
}

func TestUnitsManagerSkipsUnchangedConfigs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, _ := startReadyUnitsManager(t, outputUnit(), inputUnit(t, "a", "@every 1m", 1))

		// A log level change modifies the unit, but not its config.
		unit := inputUnit(t, "a", "@every 1m", 1)
		unit.LogLevel = proto.UnitLogLevel_TRACE
		applyUnits(agent, outputUnit(), unit)
		assert.Len(t, inputs.reloads(), 1, "inputs should not be reloaded when their configs don't change")
	})
}

func TestUnitsManagerReloadsOnAgentInfoChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, _ := startReadyUnitsManager(t, outputUnit(), inputUnit(t, "a", "@every 1m", 1))

		// The transform adds the agent info to the inputs, so a change to it
		// alone must reload them.
		agent.mx.Lock()
		agent.agentInfo = &proto.AgentInfo{Id: "agent-id", Version: "9.9.9"}
		agent.mx.Unlock()
		applyUnits(agent, outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		assert.Len(t, inputs.reloads(), 2, "inputs should be reloaded when the agent info changes")
	})
}

func TestUnitsManagerRetriesFailedReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, m := startUnitsManager(t)
		inputs.failReloads(errors.New("reload failed"))
		agent.setUnits(outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		synctest.Wait()
		m.PostInit()
		synctest.Wait()
		require.Len(t, inputs.reloads(), 1)

		// A log level change modifies the unit, but not its config. As the last
		// reload failed, the inputs are reloaded anyway.
		inputs.failReloads(nil)
		unit := inputUnit(t, "a", "@every 1m", 1)
		unit.LogLevel = proto.UnitLogLevel_TRACE
		applyUnits(agent, outputUnit(), unit)
		assert.Equal(t, [][]string{{"a"}, {"a"}}, inputs.reloads(), "a failed reload should be retried")
	})
}

func TestUnitsManagerStopStopsInputsAfterFailedReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, m := startUnitsManager(t)
		inputs.failReloads(errors.New("reload failed"))
		agent.setUnits(outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		synctest.Wait()
		m.PostInit()
		synctest.Wait()

		// A failed reload can still start some inputs, so Stop must stop them.
		inputs.failReloads(nil)
		m.Stop()
		assert.Equal(t, [][]string{{"a"}, nil}, inputs.reloads(), "Stop should stop the inputs")
	})
}

func TestUnitsManagerStopStopsInputs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, inputs, m := startReadyUnitsManager(t, outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		m.Stop()
		assert.Equal(t, [][]string{{"a"}, nil}, inputs.reloads(), "Stop should stop the inputs")
	})
}

func TestUnitsManagerAgentInfo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, _, m := newTestUnitsManager(t)
		agent.mx.Lock()
		agent.agentInfo = &proto.AgentInfo{
			Id:           "agent-id",
			Version:      "9.9.9",
			Snapshot:     true,
			Mode:         proto.AgentManagedMode_MANAGED,
			Unprivileged: true,
			Tags:         []string{"tag-a", "tag-b"},
		}
		agent.mx.Unlock()
		agent.setUnits(outputUnit())
		require.NoError(t, m.Start())
		synctest.Wait()

		assert.Equal(t, management.AgentInfo{
			ID:           "agent-id",
			Version:      "9.9.9",
			Snapshot:     true,
			ManagedMode:  management.AgentManagedMode_MANAGED,
			Unprivileged: true,
			Tags:         []string{"tag-a", "tag-b"},
		}, m.AgentInfo())
	})
}

func TestUnitsManagerStopsWithoutErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, _, m := newTestUnitsManager(t)
		logger, logs := logptest.NewTestingLoggerWithObserver(t, "")
		m.logger = logger
		agent.setUnits(outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		require.NoError(t, m.Start())
		time.Sleep(unitsDebounce)
		synctest.Wait()
		m.Stop()
		assert.Empty(t, logs.FilterLevelExact(zapcore.ErrorLevel).All(), "stopping the manager should not log errors")
	})
}

// The receiver can stop the manager before the beat starts it. The manager must
// then not connect to Elastic Agent, as nothing would stop it again. synctest
// fails the test if the client's goroutines are left running.
func TestUnitsManagerStopBeforeStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, m := newTestUnitsManager(t)
		agent.setUnits(outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		m.Stop()
		require.NoError(t, m.Start())
		time.Sleep(unitsDebounce)
		synctest.Wait()
		assert.Empty(t, inputs.reloads(), "a stopped manager must not apply units")
	})
}

// The beat's Run goroutine can start the manager while the receiver stops it.
// Either can go first, so this asserts nothing about the outcome: it checks
// that the two don't race (with -race), and that whichever order they run in,
// no goroutines are left behind (synctest fails the test if any are).
func TestUnitsManagerStopDuringStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, _, m := newTestUnitsManager(t)
		agent.setUnits(outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		var wg sync.WaitGroup
		wg.Go(func() { assert.NoError(t, m.Start()) })
		wg.Go(m.Stop)
		wg.Wait()
		m.Stop()
	})
}

func TestUnitsManagerRendersConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, _, m := startReadyUnitsManager(t, outputUnit(), inputUnit(t, "a", "@every 1m", 1))

		// No output reloader is registered, but the output is still part of the
		// rendered config.
		rendered := string(m.renderedConfig())
		assert.Contains(t, rendered, "@every 1m")
		assert.Contains(t, rendered, "pretty: true")
	})
}

func TestUnitsManagerReportsTransformFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, m := startReadyUnitsManager(t, outputUnit(),
			inputUnit(t, "a", "@every 1m", 1), inputUnit(t, "b", invalidSchedule, 1))
		statuses := reportedStatuses(t, m)

		// A unit the transform rejects cancels the whole reload, so the inputs
		// that were running keep running. Here none had started yet.
		assert.Empty(t, inputs.reloads(), "inputs must not be reloaded when a unit can't be transformed")
		require.Len(t, statuses.all(), 1, "only the broken unit should be reported")
		failure := statuses.all()[0]
		assert.Equal(t, "b", failure.id, "the failure should be reported under the unit's config ID")
		assert.Equal(t, status.Failed, failure.state, "a unit that can't be transformed should be failed")
		assert.Contains(t, failure.msg, "invalid schedule", "the failure should carry the transform error")

		// Fixing the unit applies it and clears the failure: the manager stops
		// reporting for the unit, and the input it starts reports instead.
		applyUnits(agent, outputUnit(), inputUnit(t, "a", "@every 1m", 1), inputUnit(t, "b", "@every 5m", 2))
		assert.Equal(t, [][]string{{"a", "b"}}, inputs.reloads(), "the fixed units should be applied")
		assert.Equal(t, []statusUpdate{failure}, statuses.all(), "the manager should report nothing more for the fixed unit")
		assert.Equal(t, []string{"a", "b"}, statuses.runners(), "the inputs that run should be the ones reported")
	})
}

func TestUnitsManagerClearsFailureOfRunningInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, m := startReadyUnitsManager(t, outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		statuses := reportedStatuses(t, m)
		require.Equal(t, [][]string{{"a"}}, inputs.reloads())

		// The unit's new config is rejected, so its input keeps running with
		// the config it has, while the unit is reported as failed.
		applyUnits(agent, outputUnit(), inputUnit(t, "a", invalidSchedule, 2))
		assert.Equal(t, [][]string{{"a"}}, inputs.reloads(), "the running input should be kept")
		require.Len(t, statuses.all(), 1)
		assert.Equal(t, status.Failed, statuses.all()[0].state)

		// Going back to the config that is running fixes the unit without
		// restarting its input, so the manager has to clear the failure: the
		// input won't report its status again on its own.
		applyUnits(agent, outputUnit(), inputUnit(t, "a", "@every 1m", 3))
		require.Len(t, statuses.all(), 2)
		assert.Equal(t, statusUpdate{id: "a", state: status.Running}, statuses.all()[1],
			"the failure of a unit whose input runs should be cleared")
	})
}

func TestUnitsManagerKeepsInputsRunningOnTransformFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, m := startReadyUnitsManager(t, outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		statuses := reportedStatuses(t, m)
		require.Equal(t, [][]string{{"a"}}, inputs.reloads())

		// The broken unit doesn't stop the input that is already running.
		applyUnits(agent, outputUnit(), inputUnit(t, "a", "@every 1m", 1), inputUnit(t, "b", invalidSchedule, 1))
		assert.Equal(t, [][]string{{"a"}}, inputs.reloads(), "the running input should be kept")
		require.Len(t, statuses.all(), 1)
		assert.Equal(t, status.Failed, statuses.all()[0].state)

		// Removing the broken unit leaves the configs unchanged, but its
		// failure is still cleared: the manager stops reporting for the unit,
		// and no input of it runs, so it is no longer reported at all. The
		// reload that clears it is a no-op for the inputs, which are reloaded
		// by config hash.
		applyUnits(agent, outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		assert.Equal(t, [][]string{{"a"}, {"a"}}, inputs.reloads())
		assert.Len(t, statuses.all(), 1, "the manager should report nothing more for the removed unit")
		assert.Equal(t, []string{"a"}, statuses.runners(), "a removed unit should no longer be reported")

		// With nothing failing, unchanged configs are skipped again.
		unit := inputUnit(t, "a", "@every 1m", 1)
		unit.LogLevel = proto.UnitLogLevel_TRACE
		applyUnits(agent, outputUnit(), unit)
		assert.Len(t, inputs.reloads(), 2, "unchanged configs should not be reloaded")
	})
}

func TestUnitsManagerTransformFailureCancelsReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, _ := startReadyUnitsManager(t, outputUnit(), inputUnit(t, "a", "@every 1m", 1))
		require.Equal(t, []string{"@every 1m"}, inputs.last())

		// A broken unit holds back the changes to the other units, as with the
		// process manager: the beat config is generated for all of them
		// together.
		applyUnits(agent, outputUnit(), inputUnit(t, "a", "@every 5m", 2), inputUnit(t, "b", invalidSchedule, 1))
		assert.Equal(t, []string{"@every 1m"}, inputs.last(), "the changed unit must not be applied either")

		// Once the broken unit is gone, the held back change is retried.
		applyUnits(agent, outputUnit(), inputUnit(t, "a", "@every 5m", 2))
		assert.Equal(t, []string{"@every 5m"}, inputs.last(), "the change should be retried")
	})
}

func TestUnitsManagerWithoutStatusReporter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		agent, inputs, m := newTestUnitsManager(t)
		// A beater that reports no input status leaves the manager without a
		// reporter; a broken unit is then only logged.
		m.SetRunnerReporter(nil)
		require.NoError(t, m.PreInit())
		agent.setUnits(outputUnit(), inputUnit(t, "a", invalidSchedule, 1))
		synctest.Wait()
		m.PostInit()
		synctest.Wait()
		assert.Empty(t, inputs.reloads(), "inputs must not be reloaded when a unit can't be transformed")
	})
}

// startReadyUnitsManager starts a UnitsManager, sends it units and calls
// PostInit, so the units are applied.
func startReadyUnitsManager(t *testing.T, units ...*proto.UnitExpected) (*unitsAgent, *recordingInputs, *UnitsManager) {
	agent, inputs, m := startUnitsManager(t)
	agent.setUnits(units...)
	synctest.Wait()
	m.PostInit()
	synctest.Wait()
	return agent, inputs, m
}

// applyUnits sends units to the manager and waits until it applies them.
func applyUnits(agent *unitsAgent, units ...*proto.UnitExpected) {
	agent.setUnits(units...)
	synctest.Wait()
	time.Sleep(unitsDebounce)
	synctest.Wait()
}

// startUnitsManager starts a UnitsManager connected to a fake agent, without
// calling PostInit. The manager is stopped when the test ends.
func startUnitsManager(t *testing.T) (*unitsAgent, *recordingInputs, *UnitsManager) {
	agent, inputs, m := newTestUnitsManager(t)
	require.NoError(t, m.PreInit())
	return agent, inputs, m
}

// newTestUnitsManager returns a UnitsManager connected to a fake agent, without
// starting it. Everything runs over in-memory connections, so it works in a
// synctest bubble. The manager is stopped when the test ends.
func newTestUnitsManager(t *testing.T) (*unitsAgent, *recordingInputs, *UnitsManager) {
	agent := newUnitsAgent(t)
	agentClient := client.NewV2("pipe", "token", client.VersionInfo{Name: "test"},
		client.WithGRPCDialOptions(
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(agent.listener.dial),
		))

	reporter := &recordingReporter{}
	inputs := &recordingInputs{reporter: reporter}
	registry := reload.NewRegistry()
	registry.MustRegisterInput(inputs)

	m := NewUnitsManager(agentClient, registry, scheduleTransform, logptest.NewTestingLogger(t, ""))
	m.SetRunnerReporter(reporter)
	t.Cleanup(m.Stop)
	return agent, inputs, m
}

// invalidSchedule is the schedule of a unit scheduleTransform rejects, as
// Heartbeat's transform rejects a config it can't parse.
const invalidSchedule = "invalid"

// scheduleTransform turns an input unit into one input config holding the
// unit's schedule. A unit with invalidSchedule fails to transform.
func scheduleTransform(cfg *proto.UnitExpectedConfig, _ *client.AgentInfo) ([]*reload.ConfigWithMeta, error) {
	schedule := cfg.GetSource().AsMap()["schedule"]
	if schedule == invalidSchedule {
		return nil, errors.New("invalid schedule")
	}
	c, err := conf.NewConfigFrom(map[string]any{"id": cfg.GetId(), "schedule": schedule})
	if err != nil {
		return nil, err
	}
	return []*reload.ConfigWithMeta{{Config: c}}, nil
}

// statusUpdate is one status the manager reported for an input unit.
type statusUpdate struct {
	id    string
	state status.Status
	msg   string
}

// recordingReporter records every status the manager reports for an input. It
// keeps an entry for each input a source wants running, and reports no status
// for the others, as the group status reporter does.
type recordingReporter struct {
	mx      sync.Mutex
	wanted  map[any][]string
	updates []statusUpdate
}

func (r *recordingReporter) SetRunners(source any, ids []string) {
	r.mx.Lock()
	defer r.mx.Unlock()
	if r.wanted == nil {
		r.wanted = map[any][]string{}
	}
	if len(ids) == 0 {
		delete(r.wanted, source)
		return
	}
	r.wanted[source] = slices.Clone(ids)
}

func (r *recordingReporter) GetReporterForRunner(id string) status.StatusReporter {
	r.mx.Lock()
	defer r.mx.Unlock()
	for _, ids := range r.wanted {
		if slices.Contains(ids, id) {
			return &recordingSubReporter{id: id, reporter: r}
		}
	}
	return nil
}

// runners returns the IDs of the inputs the reporter has an entry for.
func (r *recordingReporter) runners() []string {
	r.mx.Lock()
	defer r.mx.Unlock()
	var ids []string
	for _, wanted := range r.wanted {
		for _, id := range wanted {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

func (r *recordingReporter) all() []statusUpdate {
	r.mx.Lock()
	defer r.mx.Unlock()
	return slices.Clone(r.updates)
}

type recordingSubReporter struct {
	id       string
	reporter *recordingReporter
}

func (s *recordingSubReporter) UpdateStatus(state status.Status, msg string) {
	s.reporter.mx.Lock()
	defer s.reporter.mx.Unlock()
	s.reporter.updates = append(s.reporter.updates, statusUpdate{id: s.id, state: state, msg: msg})
}

// reportedStatuses returns the reporter the test manager reports through.
func reportedStatuses(t *testing.T, m *UnitsManager) *recordingReporter {
	r, ok := m.runnerReporter.(*recordingReporter)
	require.True(t, ok, "the test manager should report through a recordingReporter")
	return r
}

// recordingInputs records the input unit IDs of every reload, and the
// schedules of the last one. Like the status reporter factory a beat receiver
// wraps its runner factory with, it tells the reporter which inputs it is
// asked to run.
type recordingInputs struct {
	reporter  RunnerReporter
	mx        sync.Mutex
	unitIDs   [][]string
	schedules []string
	err       error
}

// failReloads makes every following reload return err, after recording it.
func (r *recordingInputs) failReloads(err error) {
	r.mx.Lock()
	defer r.mx.Unlock()
	r.err = err
}

func (r *recordingInputs) Reload(configs []*reload.ConfigWithMeta) error {
	r.mx.Lock()
	defer r.mx.Unlock()
	var ids, schedules, inputIDs []string
	for _, c := range configs {
		ids = append(ids, c.InputUnitID)
		schedule, err := c.Config.String("schedule", -1)
		if err != nil {
			return err
		}
		schedules = append(schedules, schedule)
		inputID, err := c.Config.String("id", -1)
		if err != nil {
			return err
		}
		inputIDs = append(inputIDs, inputID)
	}
	r.unitIDs = append(r.unitIDs, ids)
	r.schedules = schedules
	if r.reporter != nil {
		r.reporter.SetRunners(r, inputIDs)
	}
	return r.err
}

func (r *recordingInputs) reloads() [][]string {
	r.mx.Lock()
	defer r.mx.Unlock()
	return slices.Clone(r.unitIDs)
}

func (r *recordingInputs) last() []string {
	r.mx.Lock()
	defer r.mx.Unlock()
	return slices.Clone(r.schedules)
}

// unitsAgent serves the control protocol, and sends the expected units
// whenever they change, as Elastic Agent does for receivers.
type unitsAgent struct {
	proto.UnimplementedElasticAgentServer

	listener *pipeListener

	mx        sync.Mutex
	agentInfo *proto.AgentInfo
	units     []*proto.UnitExpected
	changed   chan struct{}
}

func newUnitsAgent(t *testing.T) *unitsAgent {
	agent := &unitsAgent{listener: newPipeListener(), changed: make(chan struct{})}
	server := grpc.NewServer()
	proto.RegisterElasticAgentServer(server, agent)
	go func() { _ = server.Serve(agent.listener) }()
	t.Cleanup(server.Stop)
	return agent
}

func (a *unitsAgent) setUnits(units ...*proto.UnitExpected) {
	a.mx.Lock()
	defer a.mx.Unlock()
	a.units = units
	close(a.changed)
	a.changed = make(chan struct{})
}

func (a *unitsAgent) CheckinV2(server proto.ElasticAgent_CheckinV2Server) error {
	// recvDone is closed when the client stops sending.
	recvDone := make(chan struct{})
	go func() {
		defer close(recvDone)
		for {
			if _, err := server.Recv(); err != nil {
				return
			}
		}
	}()
	for {
		a.mx.Lock()
		expected := &proto.CheckinExpected{AgentInfo: a.agentInfo, Units: a.units}
		changed := a.changed
		a.mx.Unlock()
		if err := server.Send(expected); err != nil {
			return err
		}
		select {
		case <-changed:
		case <-recvDone:
			return nil
		}
	}
}

func (a *unitsAgent) Actions(server proto.ElasticAgent_ActionsServer) error {
	for {
		if _, err := server.Recv(); err != nil {
			return nil //nolint:nilerr // the stream ends when the client stops
		}
	}
}

// pipeListener is a listener for in-memory connections from dial.
type pipeListener struct {
	conns     chan net.Conn
	done      chan struct{}
	closeOnce sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) dial(ctx context.Context, _ string) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	select {
	case l.conns <- serverConn:
		return clientConn, nil
	case <-l.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

func outputUnit() *proto.UnitExpected {
	return &proto.UnitExpected{
		Id:             "output",
		Type:           proto.UnitType_OUTPUT,
		State:          proto.State_HEALTHY,
		ConfigStateIdx: 1,
		Config: &proto.UnitExpectedConfig{
			Id:   "default",
			Type: "console",
			Source: &structpb.Struct{Fields: map[string]*structpb.Value{
				"type":   structpb.NewStringValue("console"),
				"pretty": structpb.NewBoolValue(true),
			}},
		},
	}
}

func inputUnit(t *testing.T, id string, schedule string, configIdx uint64) *proto.UnitExpected {
	source, err := structpb.NewStruct(map[string]any{"id": id, "schedule": schedule})
	require.NoError(t, err)
	return &proto.UnitExpected{
		Id:             id,
		Type:           proto.UnitType_INPUT,
		ConfigStateIdx: configIdx,
		State:          proto.State_HEALTHY,
		Config: &proto.UnitExpectedConfig{
			Id:     id,
			Type:   "test",
			Source: source,
		},
	}
}
