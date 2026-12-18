// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package otelmanager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	gproto "google.golang.org/protobuf/proto"

	"github.com/elastic/beats/v7/libbeat/common/reload"
	"github.com/elastic/beats/v7/libbeat/management"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp"
	xpmanagement "github.com/elastic/beats/v7/x-pack/libbeat/management"
	"github.com/elastic/elastic-agent-client/v7/pkg/client"
	"github.com/elastic/elastic-agent-client/v7/pkg/proto"
)

// unitsDebounce is how long the manager waits for more unit changes before
// applying them, as the process manager does.
const unitsDebounce = time.Second

// UnitTransform turns an input unit's config into beat input configs.
type UnitTransform func(*proto.UnitExpectedConfig, *client.AgentInfo) ([]*reload.ConfigWithMeta, error)

// UnitsManager is the manager for a beat receiver that gets its inputs from
// Elastic Agent as units over the control protocol. The control protocol only
// delivers configuration: everything else works as with OtelManager, so the
// receiver reports status through the collector, and diagnostics and actions go
// through the collector extensions.
//
// Unlike the process manager, it doesn't report unit state, or apply log
// levels, features or APM configuration from the units.
type UnitsManager struct {
	*OtelManager

	client    client.V2
	registry  *reload.Registry
	transform UnitTransform
	logger    *logp.Logger

	// runnerReporter reports the status of the input units the manager handles
	// itself, through the same reporter the inputs report theirs. The receiver
	// sets it before the beat starts the manager, so the run loop can read it
	// without synchronisation.
	runnerReporter RunnerReporter

	ready     chan struct{}
	readyOnce sync.Once
	stop      chan struct{}
	wg        sync.WaitGroup

	// lifecycleMx guards started and stopped. The beat starts the manager from
	// its Run goroutine, while the receiver can stop it at any time, even
	// before the beat started it.
	lifecycleMx sync.Mutex
	started     bool
	stopped     bool

	// owned by the run loop
	units         map[string]*client.Unit
	lastOutput    *proto.UnitExpectedConfig
	lastInputs    map[string]*proto.UnitExpectedConfig
	lastAgentInfo *client.AgentInfo
	// failedUnits maps the ID of every input unit whose config the transform
	// rejected to the ID its status was reported under, so the failure can be
	// cleared once the unit is fixed or removed.
	failedUnits map[string]string

	// the configs last applied, for the beat-rendered-config diagnostic
	renderedMx     sync.Mutex
	renderedOutput *reload.ConfigWithMeta
	renderedInputs []*reload.ConfigWithMeta
	outputReady    bool
}

var _ management.Manager = (*UnitsManager)(nil)
var _ WithRunnerReporter = (*UnitsManager)(nil)

// NewUnitsManager returns a manager that applies the units it gets from
// agentClient to the beat's reloaders in registry.
func NewUnitsManager(agentClient client.V2, registry *reload.Registry, transform UnitTransform, logger *logp.Logger) *UnitsManager {
	management.SetUnderAgent(true)
	return &UnitsManager{
		OtelManager: &OtelManager{logger: logger},
		client:      agentClient,
		registry:    registry,
		transform:   transform,
		logger:      logger.Named("units-manager"),
		ready:       make(chan struct{}),
		stop:        make(chan struct{}),
		units:       make(map[string]*client.Unit),
		failedUnits: make(map[string]string),
	}
}

// SetRunnerReporter sets the reporter the manager reports the status of input
// units through. The receiver calls it before the beat starts the manager.
func (m *UnitsManager) SetRunnerReporter(reporter RunnerReporter) {
	m.runnerReporter = reporter
}

// ConfigFromControlProtocol returns true: the inputs come from Elastic Agent
// over the control protocol.
func (m *UnitsManager) ConfigFromControlProtocol() bool { return true }

// AgentInfo returns the agent info Elastic Agent sent.
func (m *UnitsManager) AgentInfo() management.AgentInfo {
	info := m.client.AgentInfo()
	if info == nil {
		return management.AgentInfo{}
	}
	return management.AgentInfo{
		ID:           info.ID,
		Version:      info.Version,
		Snapshot:     info.Snapshot,
		ManagedMode:  management.AgentManagedMode(info.ManagedMode),
		Unprivileged: info.Unprivileged,
		Tags:         info.Tags,
	}
}

// PreInit connects to Elastic Agent. Units are applied after PostInit. It does
// nothing once the manager is stopped.
func (m *UnitsManager) PreInit() error {
	m.lifecycleMx.Lock()
	defer m.lifecycleMx.Unlock()
	if m.stopped || m.started {
		return nil
	}
	if err := m.client.Start(context.Background()); err != nil {
		return err
	}
	m.started = true
	// The receiver sets the diagnostics extension before running the beat, so
	// the hook reaches it. This is the same file a beat process provides.
	m.RegisterDiagnosticHook("beat-rendered-config", "the rendered config used by the beat",
		"beat-rendered-config.yml", "application/yaml", m.renderedConfig)
	m.wg.Go(m.run)
	return nil
}

// PostInit lets the manager apply units, once the beat has registered its reloaders.
func (m *UnitsManager) PostInit() {
	m.readyOnce.Do(func() { close(m.ready) })
}

// Start calls PreInit and PostInit.
func (m *UnitsManager) Start() error {
	if err := m.PreInit(); err != nil {
		return err
	}
	m.PostInit()
	return nil
}

// Stop disconnects from Elastic Agent, stops the inputs it started, and calls
// OtelManager.Stop, which runs the stop callback if one was set. The receiver
// can outlive the beat in the collector, so the inputs must not keep running.
func (m *UnitsManager) Stop() {
	m.lifecycleMx.Lock()
	if !m.stopped {
		m.stopped = true
		if m.started {
			// The client blocks until its channels are read, so stop it while
			// the run loop still reads them.
			m.client.Stop()
			close(m.stop)
			m.wg.Wait()
			// A failed reload can still start inputs, so stop them even if no
			// reload succeeded.
			if list := m.registry.GetInputList(); list != nil {
				if err := list.Reload(nil); err != nil {
					m.logger.Errorf("failed to stop inputs: %v", err)
				}
			}
		}
	}
	m.lifecycleMx.Unlock()
	m.OtelManager.Stop()
}

func (m *UnitsManager) run() {
	timer := time.NewTimer(unitsDebounce)
	timer.Stop()
	ready := m.ready
	for {
		select {
		case <-m.stop:
			return
		case err := <-m.client.Errors():
			// Stopping the client cancels its gRPC streams, which then fail
			// with a Canceled status rather than context.Canceled.
			if !errors.Is(err, context.Canceled) && grpcstatus.Code(err) != codes.Canceled {
				m.logger.Errorf("elastic-agent-client error: %v", err)
			}
		case change := <-m.client.UnitChanges():
			switch change.Type {
			case client.UnitChangedAdded, client.UnitChangedModified:
				m.units[unitKey(change.Unit)] = change.Unit
			case client.UnitChangedRemoved:
				delete(m.units, unitKey(change.Unit))
			default:
				m.logger.Warnf("ignoring unit change of unknown type %v", change.Type)
				continue
			}
			timer.Reset(unitsDebounce)
		case <-ready:
			// apply the units that arrived before the beat was ready
			ready = nil
			timer.Reset(0)
		case <-timer.C:
			if ready == nil {
				m.apply()
			}
		}
	}
}

func unitKey(u *client.Unit) string {
	return u.Type().String() + "/" + u.ID()
}

// apply passes the current units to the beat's reloaders.
func (m *UnitsManager) apply() {
	var output *proto.UnitExpectedConfig
	inputs := make(map[string]*proto.UnitExpectedConfig)
	for _, u := range m.units {
		expected := u.Expected()
		if expected.State == client.UnitStateStopped || expected.Config == nil {
			continue
		}
		switch u.Type() {
		case client.UnitTypeOutput:
			output = expected.Config
		case client.UnitTypeInput:
			inputs[u.ID()] = expected.Config
		}
	}
	m.applyOutput(output)
	m.applyInputs(inputs)
}

// applyOutput keeps the output unit's config for beat-rendered-config, and
// passes it to the beat's output reloader if one is registered. The receiver
// doesn't publish through the output, but a beat may want to load config from
// it, as it can in a beat process.
func (m *UnitsManager) applyOutput(output *proto.UnitExpectedConfig) {
	if m.outputReady && gproto.Equal(output, m.lastOutput) {
		return
	}
	var cfg *reload.ConfigWithMeta
	if output != nil {
		var err error
		if cfg, err = xpmanagement.GroupByOutputs(output); err != nil {
			m.logger.Errorf("failed to generate output config: %v", err)
			return
		}
	}
	if reloader := m.registry.GetReloadableOutput(); reloader != nil {
		if err := reloader.Reload(cfg); err != nil {
			m.logger.Errorf("failed to reload output: %v", err)
			return
		}
	}
	m.lastOutput, m.outputReady = output, true
	m.renderedMx.Lock()
	m.renderedOutput = cfg
	m.renderedMx.Unlock()
}

func (m *UnitsManager) applyInputs(inputs map[string]*proto.UnitExpectedConfig) {
	list := m.registry.GetInputList()
	if list == nil {
		m.logger.Error("beat has no reloadable input list")
		return
	}
	// The transform adds the agent info to the inputs, so a change to it needs
	// a reload too. While a unit is failing, the units are always applied
	// again: removing that unit leaves the configs unchanged, but its failure
	// still has to be cleared.
	agentInfo := m.client.AgentInfo()
	if m.lastInputs != nil && len(m.failedUnits) == 0 && m.lastAgentInfo.Equal(agentInfo) &&
		maps.EqualFunc(m.lastInputs, inputs, func(a, b *proto.UnitExpectedConfig) bool { return gproto.Equal(a, b) }) {
		return
	}

	var configs []*reload.ConfigWithMeta
	failed := make(map[string]error)
	for _, id := range slices.Sorted(maps.Keys(inputs)) {
		unitConfigs, err := m.transform(inputs[id], agentInfo)
		if err != nil {
			// BeatV2Manager.reloadInputs stops at the first unit it can't
			// transform, because it reports the whole beat as failed anyway.
			// Here each unit is reported on its own, so all of them are
			// collected and every broken unit is reported.
			m.logger.Errorf("failed to generate configuration for unit %q: %v", id, err)
			failed[id] = err
			continue
		}
		for _, c := range unitConfigs {
			c.InputUnitID = id
		}
		configs = append(configs, unitConfigs...)
	}
	// Report before reloading, so that an input that starts again overrides
	// the status reported for it here with its own.
	m.reportInputUnits(inputs, failed)
	if len(failed) > 0 {
		// As in BeatV2Manager.reloadInputs, a unit the transform rejects
		// cancels the whole reload: the inputs that are running keep running,
		// instead of the broken unit also stopping the healthy ones. The
		// configs aren't remembered either, so the next unit change retries
		// them.
		return
	}
	// Input errors are reported through the collector status by the inputs.
	// After a failed reload the configs aren't remembered, so the next update
	// retries them, as with the process manager.
	if err := list.Reload(configs); err != nil {
		m.logger.Errorf("failed to reload inputs: %v", err)
		return
	}
	m.lastInputs = inputs
	m.lastAgentInfo = agentInfo
	m.renderedMx.Lock()
	m.renderedInputs = configs
	m.renderedMx.Unlock()
}

// reportInputUnits reports the input units the transform rejected as failed,
// and clears the ones that have been fixed or removed since.
//
// The statuses go to the receiver's status reporter, which is also where the
// inputs report theirs, under the unit's config ID: Heartbeat names a monitor
// after its input unless the monitor comes from the Synthetics app, and
// Elastic Agent falls back to the input unit's config ID when it maps a
// reported status back to a unit, so a failure reported here reaches the right
// unit in Fleet.
//
// Unlike BeatV2Manager, which also marks the whole beat as failed, only the
// unit is reported as failed. A receiver reports its status to the collector,
// which never lets a component leave PermanentError, so failing the receiver
// would make a unit with a broken config unrecoverable. The failed unit alone
// is enough for the aggregated status to show the problem.
func (m *UnitsManager) reportInputUnits(inputs map[string]*proto.UnitExpectedConfig, failed map[string]error) {
	var recovered []string
	for id, key := range m.failedUnits {
		if _, stillFailing := failed[id]; !stillFailing {
			recovered = append(recovered, key)
			delete(m.failedUnits, id)
		}
	}
	keys := make([]string, 0, len(failed))
	for id := range failed {
		key := statusKey(id, inputs[id])
		m.failedUnits[id] = key
		keys = append(keys, key)
	}
	if m.runnerReporter == nil {
		return
	}

	// The reporter keeps a status entry for every input a source wants
	// running, and drops the rest, so declaring the units reported here is
	// also what drops the entry of a unit that was fixed or removed, unless an
	// input of that unit is still running.
	slices.Sort(keys)
	m.runnerReporter.SetRunners(m, keys)
	for id, err := range failed {
		m.reportUnitStatus(statusKey(id, inputs[id]), status.Failed,
			fmt.Sprintf("failed to generate configuration for unit %q: %v", id, err))
	}
	// An entry the reporter kept because an input of that unit is still
	// running must not stay failed. That input reports its own status again
	// only when it is restarted, which a unit fixed by going back to the
	// config that is already running never is.
	for _, key := range recovered {
		m.reportUnitStatus(key, status.Running, "")
	}
}

// reportUnitStatus reports the status of one input unit, if the reporter has
// an entry for it. It has none when no source wants that input running, which
// here means the unit was fixed or removed and none of its inputs is running.
func (m *UnitsManager) reportUnitStatus(key string, state status.Status, msg string) {
	if reporter := m.runnerReporter.GetReporterForRunner(key); reporter != nil {
		reporter.UpdateStatus(state, msg)
	}
}

// statusKey returns the ID an input unit's status is reported under: the ID of
// its config, or the unit ID for a unit without one.
func statusKey(unitID string, cfg *proto.UnitExpectedConfig) string {
	if id := cfg.GetId(); id != "" {
		return id
	}
	return unitID
}

// renderedConfig returns the configs last applied, as the process manager does
// for beat-rendered-config.
func (m *UnitsManager) renderedConfig() []byte {
	m.renderedMx.Lock()
	defer m.renderedMx.Unlock()
	data, err := xpmanagement.RenderBeatConfig(m.renderedInputs, m.renderedOutput, nil, nil)
	if err != nil {
		m.logger.Errorf("failed to render beat config for diagnostics: %v", err)
		return nil
	}
	return data
}
