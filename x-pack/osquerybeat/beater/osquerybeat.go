// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package beater

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/osquery/osquery-go"
	kconfig "github.com/osquery/osquery-go/plugin/config"
	klogger "github.com/osquery/osquery-go/plugin/logger"
	"golang.org/x/sync/errgroup"

	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/paths"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/cfgfile"
	"github.com/elastic/beats/v7/libbeat/common/proc"
	"github.com/elastic/beats/v7/libbeat/management/status"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/x-pack/osquerybeat/internal/config"
	"github.com/elastic/beats/v7/x-pack/osquerybeat/internal/distro"
	"github.com/elastic/beats/v7/x-pack/osquerybeat/internal/install"
	installartifact "github.com/elastic/beats/v7/x-pack/osquerybeat/internal/install/artifact"
	"github.com/elastic/beats/v7/x-pack/osquerybeat/internal/osqd"
	"github.com/elastic/beats/v7/x-pack/osquerybeat/internal/osqdcli"
	"github.com/elastic/beats/v7/x-pack/osquerybeat/internal/pub"
)

var (
	ErrInvalidQueryConfig = errors.New("invalid query configuration")
	ErrAlreadyRunning     = errors.New("already running")
	ErrQueryExecution     = errors.New("failed query execution")
	ErrActionRequest      = errors.New("invalid action request")
	ErrOsquerydExited     = errors.New("osqueryd exited")
)

const (
	adhocOsqueriesTypesCacheSize = 256 // The final cache size equals the number of periodic queries plus this value, in order to have additional cache for ad-hoc queries

	// The interval in second for configuration refresh;
	// osqueryd child process requests configuration from the configuration plugin implemented in osquerybeat
	configurationRefreshIntervalSecs = 60

	osqueryTimeout    = 1 * time.Minute
	osqueryMaxTimeout = 24 * time.Hour
)

const (
	osqueryInputType     = "osquery"
	extManagerServerName = "osqextman"
	configPluginName     = "osq_config"
	loggerPluginName     = "osq_logger"

	// scheduledQueryProfilesDiagTimeout is the timeout for the scheduled_query_profiles diagnostic hook.
	// Large schedules may need a longer timeout; increase if the diagnostic returns incomplete data.
	scheduledQueryProfilesDiagTimeout = 20 * time.Second
)

// osquerybeat configuration.
type osquerybeat struct {
	b      *beat.Beat
	config config.Config
	// osquery install settings are sourced from the result input's osquery.elastic_options.install.
	osqueryInstallConfig config.InstallConfig
	// checkTimeout is the osqueryd --version startup check deadline, from
	// elastic_options.check_timeout (default 15s).
	checkTimeout time.Duration
	// runtime-selected osquery metadata.
	osqueryVersion string
	osquerySource  string

	scheduledResults *scheduledResultDispatcher
	liveResults      *liveResultDispatcher
	pub              liveQueryPublisher
	qp               *queryProfiler
	liveProfiles     *liveProfileStore
	profileMetrics   *scheduledProfileMetrics

	log *logp.Logger

	// Beat lifecycle context, created in New so that a Stop delivered before
	// Run is not lost. Cancelled on Stop.
	ctx     context.Context
	cancel  context.CancelFunc
	started bool // Run has started, guarded by mx
	mx      sync.Mutex

	// clockSkewWarnLogged latches the pre-start clamp warning to once per
	// schedule name. handleScheduledQueryResult runs per result document, so without
	// this a persistently skewed agent would warn on every snapshot/diff hit.
	clockSkewWarnLogged map[string]struct{}

	diagMx          sync.RWMutex
	diagQueryExec   queryExecutor
	diagExtensions  config.ExtensionsConfig
	diagOsqueryData string

	// parent process watcher (disabled via disableWatcher when running as an OTel receiver)
	watcher        *Watcher
	disableWatcher bool

	osquerydFactory          osqd.RunnerFactory
	executablePath           func() (string, error)
	otelStatusFactoryWrapper cfgfile.FactoryWrapper

	// osqueryDataPath is the resolved osqueryd data directory, captured at
	// New() time. Capturing it here (during CreateLogs) rather than in Run()
	// prevents a race when multiple receivers are created concurrently: the
	// libbeat paths package has global state, and a second receiver's
	// CreateLogs call can overwrite it before the first receiver's Run()
	// goroutine reads it, causing both osqueryd instances to share the same
	// pidfile and kill each other.
	osqueryDataPath string
}

type osquerybeatPublisher interface {
	scheduledQueryPublisher
	queryProfilePublisher
	actionResultPublisher
	Configure(inputs []config.InputConfig) error
	Close()
}

var (
	_ osquerybeatPublisher = (*pub.Publisher)(nil)
	_ liveQueryPublisher   = (*pub.Publisher)(nil)
)

// New creates an instance of osquerybeat.
func New(b *beat.Beat, cfg *conf.C) (beat.Beater, error) {
	log := b.Info.Logger

	c := config.DefaultConfig
	if err := cfg.Unpack(&c); err != nil {
		return nil, fmt.Errorf("error reading config file: %w", err)
	}
	if err := config.CheckFIPS(c.Inputs); err != nil {
		return nil, fmt.Errorf("unsupported configuration: %w", err)
	}
	installCfg := config.GetOsqueryInstallConfig(c.Inputs)
	var err error
	installCfg, err = installCfg.NormalizeAndValidate()
	if err != nil {
		return nil, fmt.Errorf("invalid osquery.elastic_options.install configuration: %w", err)
	}
	checkTimeout, err := config.GetOsqueryCheckTimeout(c.Inputs)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	live := newLiveResultDispatcher(b.Monitoring.StatsRegistry(), log, config.DefaultLivePublishTimeout)
	bt := &osquerybeat{
		ctx:                  ctx,
		cancel:               cancel,
		b:                    b,
		config:               c,
		osqueryInstallConfig: installCfg,
		checkTimeout:         checkTimeout,
		log:                  log,
		pub: &liveClients{newPublisher: func() liveQueryPublisher {
			return pub.NewLive(live.ctx, b, log, live.rejected, live.cut)
		}},
		liveResults:     live,
		qp:              newQueryProfiler(log),
		osquerydFactory: osqd.New,
		executablePath:  os.Executable,
		// Resolve the osqueryd data path now, while b.Info.Paths still reflects
		// this specific receiver's configuration. Run() is called in a goroutine
		// and may execute after a concurrently-started receiver has overwritten
		// the global paths state.
		osqueryDataPath: b.Info.Paths.Resolve(paths.Data, "osquery"),
	}

	bt.scheduledResults = newScheduledResultDispatcher(b.Monitoring.StatsRegistry(), log, config.DefaultScheduledMaxEvents,
		func(ctx context.Context, allowed func() bool, dropped, rejected func(), cut func(int)) osquerybeatPublisher {
			return pub.NewScheduled(ctx, b, log, allowed, dropped, rejected, cut)
		}, bt.handleScheduledQueryResult)
	bt.scheduledResults.profile = bt.enqueueScheduledProfile
	bt.profileMetrics = newScheduledProfileMetrics(b.Monitoring.StatsRegistry())

	profileCfg := config.GetQueryProfileStorageConfig(c.Inputs)
	if profileCfg.EnabledOrDefault() {
		profileDir := b.Info.Paths.Resolve(paths.Data, filepath.Join("osquerybeat", "live_query_profiles"))
		store, err := newLiveProfileStore(log, profileDir, profileCfg.MaxProfilesOrDefault())
		if err != nil {
			log.Warnw("failed to initialize live query profile storage", "error", err)
		} else {
			bt.liveProfiles = store
		}
	}

	return bt, nil
}

func (bt *osquerybeat) init() (context.Context, error) {
	bt.mx.Lock()
	defer bt.mx.Unlock()
	if bt.started {
		return nil, ErrAlreadyRunning
	}
	bt.started = true

	if !bt.disableWatcher {
		if bt.watcher != nil {
			bt.watcher.Close()
		}
		bt.watcher = NewWatcher(bt.log)
	}
	return bt.ctx, nil
}

func (bt *osquerybeat) close() {
	bt.mx.Lock()
	defer bt.mx.Unlock()
	if bt.cancel != nil {
		bt.cancel()
	}

	if bt.scheduledResults != nil {
		bt.scheduledResults.stop()
	}
	if bt.liveResults != nil {
		bt.liveResults.stop()
	}
	// Close does not wait for a live publish stuck on a full output; that
	// client is closed when the pipeline releases its Publish.
	if bt.pub != nil {
		bt.pub.Close()
	}

	// Start watching the parent process only now, as a fallback for a
	// shutdown that never completes (for example when the management client
	// blocks after Elastic Agent has gone). The beat exits if the process
	// gets orphaned. See https://github.com/elastic/beats/pull/31931 and
	// https://github.com/elastic/elastic-agent/issues/556.
	if bt.watcher != nil {
		go bt.watcher.Run()
		bt.watcher = nil
	}
}

// Run starts osquerybeat.
func (bt *osquerybeat) Run(b *beat.Beat) error {
	// Stop was called before Run started, there is nothing to run.
	if bt.ctx.Err() != nil {
		return nil
	}

	pj, err := proc.CreateJobObject()
	if err != nil {
		return fmt.Errorf("failed to create process JobObject: %w", err)
	}
	defer pj.Close()

	ctx, err := bt.init()
	if err != nil {
		return err
	}
	defer bt.close()

	// Start checking in with Elastic Agent before validating osqueryd, but do not
	// apply configuration until startup has completed successfully.
	if err := b.Manager.PreInit(); err != nil {
		b.Manager.UpdateStatus(status.Failed, "Failed to pre-initialize manager: "+err.Error())
		return err
	}
	managerEarlyStop := b.Manager.Stop
	defer func() {
		if managerEarlyStop != nil {
			managerEarlyStop()
		}
	}()

	// Watch input configuration updates
	inputConfigCh := config.WatchInputs(ctx, bt.log, b.Registry, func(inputs []config.InputConfig) error {
		return validatePolicy(ctx, bt.log, inputs)
	})

	// Set up OTel status shim runner tracking. reconcileOtelRunners starts a
	// shim runner for each added input and stops runners for removed inputs so
	// that per-input componentstatus events stay current for both static and
	// dynamically delivered configs. This must happen before the osqueryd
	// setup so that status events reach the host even in environments where
	// osqueryd is unavailable.
	var (
		otelFactory cfgfile.RunnerFactory
		otelRunners = make(map[string]cfgfile.Runner)
	)
	daemonStatus := &osqueryInputRunnerFactory{}
	reportDaemonStatus := func(state status.Status, message string) {
		b.Manager.UpdateStatus(state, message)
		daemonStatus.UpdateStatus(state, message)
	}
	if bt.otelStatusFactoryWrapper != nil {
		otelFactory = bt.otelStatusFactoryWrapper(daemonStatus)
	}
	inputKey := func(idx int, ic config.InputConfig) string {
		if ic.ID != "" {
			return ic.ID
		}
		return fmt.Sprintf("index:%d", idx)
	}
	reconcileOtelRunners := func(inputs []config.InputConfig) {
		if otelFactory == nil {
			return
		}
		type newInput struct {
			key string
			cfg *conf.C
		}
		newKeys := make(map[string]struct{}, len(inputs))
		rawCfgs := make([]*conf.C, 0, len(inputs))
		var added []newInput
		for i := range inputs {
			key := inputKey(i, inputs[i])
			newKeys[key] = struct{}{}
			rawCfg, cfgErr := conf.NewConfigFrom(&inputs[i])
			if cfgErr != nil {
				bt.log.Warnf("otel status: failed to build config for input %s: %v", key, cfgErr)
				continue
			}
			rawCfgs = append(rawCfgs, rawCfg)
			if _, exists := otelRunners[key]; !exists {
				added = append(added, newInput{key: key, cfg: rawCfg})
			}
		}
		cfgfile.SetRunnerConfigs(otelFactory, bt, rawCfgs)
		for _, in := range added {
			key, rawCfg := in.key, in.cfg
			runner, cfgErr := otelFactory.Create(b.Publisher, rawCfg)
			if cfgErr != nil {
				bt.log.Warnf("otel status: failed to create status runner for input %s: %v", key, cfgErr)
				continue
			}
			runner.Start()
			otelRunners[key] = runner
		}
		for key, runner := range otelRunners {
			if _, ok := newKeys[key]; !ok {
				runner.Stop()
				delete(otelRunners, key)
			}
		}
	}
	reconcileOtelRunners(bt.config.Inputs)

	// Create socket path
	socketPath, cleanupFn, err := osqd.CreateSocketPath()
	if err != nil {
		reportDaemonStatus(status.Failed, "Failed to create socket path: "+err.Error())
		return err
	}
	defer cleanupFn()

	osqueryRuntime, err := bt.resolveOsqueryRuntime(ctx)
	if err != nil {
		reportDaemonStatus(status.Failed, "Failed to resolve osquery runtime: "+err.Error())
		return err
	}
	bt.osqueryVersion = osqueryRuntime.Version
	bt.osquerySource = osqueryRuntime.Source
	bt.log.Infof("using osquery runtime source=%s version=%s", bt.osquerySource, bt.osqueryVersion)

	opts := []osqd.Option{
		osqd.WithLogger(bt.log),
		osqd.WithConfigRefresh(configurationRefreshIntervalSecs),
		osqd.WithConfigPlugin(configPluginName),
		osqd.WithLoggerPlugin(loggerPluginName),
		osqd.WithDataPath(bt.osqueryDataPath),
		osqd.WithCheckTimeout(bt.checkTimeout),
	}
	if osqueryRuntime.BinDir != "" {
		opts = append(opts, osqd.WithBinaryPath(osqueryRuntime.BinDir))
	}
	if osqueryRuntime.ExtensionPath != "" {
		opts = append(opts, osqd.WithExtensionPath(osqueryRuntime.ExtensionPath))
	}

	// Create osqueryd runner using factory
	osq, err := bt.osquerydFactory(
		socketPath,
		opts...,
	)

	if err != nil {
		reportDaemonStatus(status.Failed, "Failed to create osqueryd: "+err.Error())
		return err
	}

	// Register diagnostic hooks before any operation that may fail so that
	// hooks are always available regardless of whether osqueryd is reachable.
	bt.registerDiagnosticHooks(b)

	// Check that osqueryd exists and runnable
	err = osq.Check(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			// Stop requested during the check; not a failure.
			reportDaemonStatus(status.Stopped, "Stopped")
			return err
		}
		reportDaemonStatus(status.Failed, "Failed to check osqueryd: "+err.Error())
		return err
	}

	// Initialize osqueryd health monitoring
	osqdMetrics := newOsquerydMetrics(bt.b.Monitoring.StatsRegistry(), bt.log)

	// Set reseable action handler
	rah := newResetableActionHandler(bt.liveResults, bt.pub, bt.log)
	defer rah.Clear()

	reportDaemonStatus(status.Configuring, "Initial configuration")
	if err := bt.configurePublishers(bt.config.Inputs); err != nil {
		reportDaemonStatus(status.Failed, err.Error())
		return err
	}
	if len(bt.config.Inputs) == 0 {
		reportDaemonStatus(status.Running, "No osquery inputs configured")
	}

	g, ctx := errgroup.WithContext(ctx)

	// Start osquery runner.
	// It restarts osquery on configuration options change
	// It exits if osqueryd fails to run for any reason, like a bad configuration for example
	runner := newOsqueryRunner(bt.log)
	runner.reportStatus = reportDaemonStatus
	g.Go(func() error {
		return runner.Run(ctx, func(ctx context.Context, flags osqd.Flags, extensions config.ExtensionsConfig, inputCh <-chan []config.InputConfig) error {
			return bt.runOsquery(ctx, b, osq, flags, extensions, inputCh, rah, osqdMetrics)
		})
	})

	// Start osquery only if config has inputs, otherwise it will be started on the first configuration sent from the agent
	// This way we don't need to persist the configuration for configuration plugin, because osquery is not running until
	// we have the first valid configuration
	if len(bt.config.Inputs) > 0 {
		_ = runner.Update(ctx, bt.config.Inputs)
	}

	b.Manager.PostInit()
	managerEarlyStop = nil

	// Set the osquery beat version to the manager payload. This allows the bundled osquery version to be reported to the stack.
	bt.setManagerPayload(b)

	// Run main loop
	g.Go(func() error {
		for {
			select {
			case <-ctx.Done():
				// A runner failure also ends ctx; it has reported FAILED already,
				// and Stopping before the final FAILED would flicker to healthy.
				if bt.ctx.Err() != nil {
					reportDaemonStatus(status.Stopping, "Context cancelled, stopping")
				}
				bt.log.Info("osquerybeat context cancelled, exiting")
				return ctx.Err()
			case inputConfigs := <-inputConfigCh:
				if len(inputConfigs) == 0 {
					bt.log.Warn("Osquery input unit was removed; osquery actions (live queries, scheduled packs) will not be available until an osquery input unit is received from Fleet. If the agent was moved to a new policy, ensure the destination policy includes Osquery Manager and that the policy was fully applied.")
				}
				err = bt.configurePublishers(inputConfigs)
				if err != nil {
					bt.log.Errorf("Failed to connect beat publisher client, err: %v", err)
					return err
				}
				err = runner.Update(ctx, inputConfigs)
				if err != nil {
					bt.log.Errorf("Failed to configure osquery runner, err: %v", err)
				}
				reconcileOtelRunners(inputConfigs)
			}
		}
	})

	// Wait for clean exit
	err = g.Wait()
	if err != nil {
		if errors.Is(err, context.Canceled) {
			reportDaemonStatus(status.Stopped, "Stopped")
			bt.log.Debugf("osquerybeat Run exited, context cancelled")
		} else {
			reportDaemonStatus(status.Failed, "Failed: "+err.Error())
			bt.log.Errorf("osquerybeat Run exited with error: %v", err)
		}
	} else {
		reportDaemonStatus(status.Stopped, "Stopped")
		bt.log.Debugf("osquerybeat Run exited")
	}
	return err
}

func (bt *osquerybeat) registerDiagnosticHooks(b *beat.Beat) {
	if b == nil || b.Manager == nil {
		return
	}

	b.Manager.RegisterDiagnosticHook(
		"scheduled_query_profiles",
		"Recent scheduled query profiles collected from osquery_schedule.",
		"scheduled_query_profiles.json",
		"application/json",
		func() []byte {
			ctx, cancel := context.WithTimeout(context.Background(), scheduledQueryProfilesDiagTimeout)
			defer cancel()

			payload := map[string]any{
				"generated_at": time.Now().UTC().Format(time.RFC3339Nano),
			}

			bt.diagMx.RLock()
			scheduledPayload, err := bt.qp.scheduledProfilesDiagnosticsPayload(ctx, bt.diagQueryExec)
			bt.diagMx.RUnlock()
			if err != nil {
				payload["error"] = err.Error()
			} else {
				maps.Copy(payload, scheduledPayload)
			}

			liveProfiles := []map[string]any{}
			if bt.liveProfiles != nil {
				liveProfiles = bt.liveProfiles.List()
			}
			payload["live_query_profiles"] = liveProfiles
			payload["live_query_profiles_count"] = len(liveProfiles)

			data, err := json.MarshalIndent(payload, "", "  ")
			if err != nil {
				if bt.log != nil {
					bt.log.Warnw("Failed to collect query profiles diagnostics.", "error", err)
				}
				return diagnosticsErrorJSON(err.Error())
			}
			return data
		},
	)

	b.Manager.RegisterDiagnosticHook(
		"osquery_extensions",
		"Customer-managed osquery extensions: configuration, autoload file, and extensions loaded by osqueryd.",
		"osquery_extensions.json",
		"application/json",
		func() []byte {
			ctx, cancel := context.WithTimeout(context.Background(), scheduledQueryProfilesDiagTimeout)
			defer cancel()

			data, err := json.MarshalIndent(bt.extensionsDiagnosticsPayload(ctx), "", "  ")
			if err != nil {
				if bt.log != nil {
					bt.log.Warnw("Failed to collect osquery extensions diagnostics.", "error", err)
				}
				return diagnosticsErrorJSON(err.Error())
			}
			return data
		},
	)
}

// extensionsDiagnosticsPayload reports the customer-managed extension configuration,
// the per-path pre-check result, the current autoload file contents, and the
// extensions osqueryd actually loaded (via the osquery_extensions table). This makes
// load failures (missing binary, unsafe permissions) visible in agent diagnostics.
func (bt *osquerybeat) extensionsDiagnosticsPayload(ctx context.Context) map[string]any {
	bt.diagMx.RLock()
	extensions := bt.diagExtensions
	dataPath := bt.diagOsqueryData
	qe := bt.diagQueryExec
	bt.diagMx.RUnlock()

	payload := map[string]any{
		"generated_at":       time.Now().UTC().Format(time.RFC3339Nano),
		"unsupported_notice": "Custom extensions are not developed, validated, or supported by Elastic. Customers are fully responsible for security, maintenance, and stability.",
	}

	resolved := osqd.ResolveExtensions(extensions.Paths)
	entries := make([]map[string]any, 0, len(resolved))
	loadedCount := 0
	for _, res := range resolved {
		entry := map[string]any{"entry": res.Entry}
		if res.Error != "" {
			entry["status"] = "error"
			entry["reason"] = res.Error
		} else {
			entry["status"] = "ok"
			entry["loaded"] = res.Loaded
			loadedCount += len(res.Loaded)
			if len(res.Skipped) > 0 {
				skipped := make([]map[string]any, 0, len(res.Skipped))
				for _, s := range res.Skipped {
					skipped = append(skipped, map[string]any{"path": s.Path, "reason": s.Reason})
				}
				entry["skipped"] = skipped
			}
		}
		entries = append(entries, entry)
	}
	payload["configured_entries"] = entries
	payload["configured_entries_count"] = len(entries)
	payload["discovered_extensions_count"] = loadedCount
	if extensions.Timeout > 0 {
		payload["extensions_timeout"] = extensions.Timeout
	}
	if len(extensions.Require) > 0 {
		payload["extensions_require"] = extensions.Require
	}

	if dataPath != "" {
		autoloadPath := osqd.AutoloadPath(dataPath)
		payload["autoload_path"] = autoloadPath
		if content, err := os.ReadFile(autoloadPath); err != nil {
			payload["autoload_error"] = err.Error()
		} else {
			entries := []string{}
			for l := range strings.SplitSeq(strings.TrimRight(string(content), "\n"), "\n") {
				if l != "" {
					entries = append(entries, l)
				}
			}
			payload["autoload_entries"] = entries
		}
	}

	if qe != nil {
		rows, err := qe.Query(ctx, "SELECT name, version, sdk_version, path, type FROM osquery_extensions;", 10*time.Second)
		if err != nil {
			payload["loaded_extensions_error"] = err.Error()
		} else {
			payload["loaded_extensions"] = rows
		}
	}

	return payload
}

// setDiagnosticsQueryExecutor takes a profilingQueryExecutor rather than any
// queryExecutor, so diagnostics cannot be given the shared result client.
func (bt *osquerybeat) setDiagnosticsQueryExecutor(qe profilingQueryExecutor) {
	bt.diagMx.Lock()
	defer bt.diagMx.Unlock()
	bt.diagQueryExec = qe
}

func (bt *osquerybeat) clearDiagnosticsQueryExecutor() {
	bt.diagMx.Lock()
	defer bt.diagMx.Unlock()
	bt.diagQueryExec = nil
}

func (bt *osquerybeat) setExtensionsDiagnostics(extensions config.ExtensionsConfig, dataPath string) {
	bt.diagMx.Lock()
	defer bt.diagMx.Unlock()
	bt.diagExtensions = extensions
	bt.diagOsqueryData = dataPath
}

func (bt *osquerybeat) runOsquery(ctx context.Context, b *beat.Beat, osq osqd.Runner, flags osqd.Flags, extensions config.ExtensionsConfig, inputCh <-chan []config.InputConfig, rah *resetableActionHandler, osqdMetrics *osquerydMetrics) error {
	socketPath := osq.SocketPath()

	// Apply customer-managed extension entries before starting osqueryd so prepare()
	// writes the autoload file for the current set, and record them for diagnostics
	// and monitoring metrics.
	osq.SetExtensions(extensions.PathsOrEmpty(), extensions.Timeout, extensions.Require)
	bt.setExtensionsDiagnostics(extensions, osq.DataPath())
	osqdMetrics.updateExtensionCounts(osqd.ResolveExtensions(extensions.PathsOrEmpty()))

	// Create a cache for queries types resolution
	cache, err := lru.New[string, map[string]string](adhocOsqueriesTypesCacheSize)
	if err != nil {
		bt.log.Errorf("Failed to create osquery query results types cache: %v", err)
		return err
	}

	// Start osqueryd. Readiness belongs to this process instance only.
	var runState osqueryRunState
	parentCtx := ctx
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		err := runState.run(ctx, osq, flags)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				bt.log.Errorf("Osqueryd exited: %v", err)
			} else {
				bt.log.Errorf("Failed to run osqueryd: %v", err)
			}
		} else {
			// When osqueryd is killed for example there is no error returned
			// but we can't continue running. Exiting.
			bt.log.Info("osqueryd process exited")
			err = ErrOsquerydExited
		}
		return err
	})

	// Create osqueryd client
	cli := osqdcli.New(socketPath,
		osqdcli.WithLogger(bt.log),
		osqdcli.WithTimeout(osqueryTimeout),
		osqdcli.WithMaxTimeout(osqueryMaxTimeout),
		osqdcli.WithCache(cache, adhocOsqueriesTypesCacheSize),
	)

	// Create osquery configuration plugin that loads a persisted configuration from the disk
	configPlugin := NewConfigPlugin(bt.log)
	// Resize cache
	cache.Resize(configPlugin.Count())

	// Create osquery logger plugin
	var scheduledProfiler *scheduledQueryProfiler
	loggerPlugin := NewLoggerPlugin(bt.log, func(res QueryResult) {
		bt.scheduledResults.enqueue(ctx, cli, configPlugin, res, scheduledProfiler)
	})
	defer bt.scheduledResults.prune()

	// Create recurrence query handler for scheduling queries with RRULE expressions
	var rruleHandler *recurrenceQueryHandler

	// Run main loop
	g.Go(func() error {
		// Connect to osqueryd
		err = cli.Connect(ctx)
		if err != nil {
			return err
		}
		defer cli.Close()
		// Results queued by an earlier run are resolved with this run's client.
		bt.scheduledResults.setClient(ctx, cli)
		// Stop handing cli to the result worker as soon as the run ends, not
		// after the rest of this run's teardown.
		stopClear := context.AfterFunc(ctx, func() { bt.scheduledResults.clearClient(cli) })
		defer func() {
			stopClear()
			bt.scheduledResults.clearClient(cli)
		}()
		profileCtx, cancelProfiles := context.WithCancel(ctx)
		profileExecutor := newProfilingQueryExecutor(profileCtx, socketPath, bt.log)
		metrics := bt.profileMetrics
		if metrics == nil {
			metrics = newScheduledProfileMetrics(nil)
		}
		scheduledProfiler = newScheduledQueryProfiler(profileCtx, scheduledProfilePendingJobs, profileExecutor, configPlugin, bt.qp, metrics, bt.scheduledResults.enqueueProfile)
		// osquery_schedule diagnostics need the same isolation as normal profiles.
		bt.setDiagnosticsQueryExecutor(profileExecutor)
		defer func() {
			cancelProfiles()
			bt.clearDiagnosticsQueryExecutor()
			scheduledProfiler.stop()
		}()

		// Initialize and start RRULE query handler after osqueryd connection is established
		rruleHandler = newRecurrenceQueryHandler(bt.log, cli, configPlugin, bt.scheduledResults, bt.liveProfiles, bt.osqueryVersion)
		rruleHandler.Start(ctx)
		defer rruleHandler.Stop()

		// Drive RRULE updates from the same moment native osqueryd applies policy: GenerateConfig
		// promotes staged query metadata after osqueryd pulls config (see ConfigPlugin.GenerateConfig).
		configPlugin.SetOnGenerateConfigApplied(func() {
			if runState.ready() {
				notifyOsqueryReady(parentCtx)
			}
			if rruleHandler != nil {
				if err := rruleHandler.UpdateFromConfig(configPlugin.EffectiveOsqueryConfig()); err != nil {
					bt.log.Errorf("failed to update RRULE scheduled queries: %v", err)
					if clearErr := rruleHandler.UpdateFromConfig(nil); clearErr != nil {
						bt.log.Errorf("failed to clear RRULE scheduled queries after update error: %v", clearErr)
					}
				}
			}
		})

		// Stage the first policy before exposing the config extension, so an
		// initial empty GenerateConfig cannot mark the daemon ready.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case initialInputs := <-inputCh:
			if err := configPlugin.Set(initialInputs); err != nil {
				return err
			}
			cache.Resize(configPlugin.Count())
		}

		// Start osqueryd health monitoring after connection is established
		g.Go(func() error {
			monitorOsquerydHealth(ctx, cli, osqdMetrics, bt.log)
			return nil
		})

		// Run extensions only after successful connect, otherwise the extension server fails with windows pipes if the pipe was not created by osqueryd yet
		g.Go(func() error {
			return runExtensionServer(ctx, socketPath, configPlugin, loggerPlugin, osqueryTimeout)
		})

		// Register action handler
		bt.registerActionHandler(b, cli, configPlugin, rah)
		defer bt.unregisterActionHandler(b, rah)

		// Process Elastic Agent/Fleet input. The input reloader rejects a policy that Set would
		// fail (invalid ECS mapping, schedule rules, and so on) before it reaches this loop, so a
		// failed Set here is unexpected; we exit this runner rather than continue with stale or
		// partial osquery extension state.
		for {
			select {
			case <-ctx.Done():
				bt.log.Info("runOsquery context cancelled, exiting")
				return ctx.Err()
			case inputConfigs := <-inputCh:
				err = configPlugin.Set(inputConfigs)
				if err != nil {
					bt.log.Errorf("failed to set configuration from inputs: %v", err)
					return err
				}
				cache.Resize(configPlugin.Count())
			}
		}
	})

	err = runState.result(parentCtx, g.Wait())
	if err != nil {
		if errors.Is(err, context.Canceled) {
			bt.log.Debugf("runOsquery exited, context cancelled")
		} else {
			bt.log.Errorf("runOsquery exited with error: %v", err)
		}
	} else {
		bt.log.Debugf("runOsquery exited")
	}
	return err
}

func runExtensionServer(ctx context.Context, socketPath string, configPlugin *ConfigPlugin, loggerPlugin *LoggerPlugin, timeout time.Duration) (err error) {
	// Register config and logger extensions
	extserver, err := osquery.NewExtensionManagerServer(extManagerServerName, socketPath, osquery.ServerTimeout(timeout))
	if err != nil {
		return err
	}

	// Register osquery configuration plugin
	extserver.RegisterPlugin(kconfig.NewPlugin(configPluginName, configPlugin.GenerateConfig))
	// Register osquery logger plugin
	extserver.RegisterPlugin(klogger.NewPlugin(loggerPluginName, loggerPlugin.Log))

	g, ctx := errgroup.WithContext(ctx)
	// Run extension server
	g.Go(func() error {
		return extserver.Run()
	})

	// Run extension server shutdown goroutine, otherwise it waits for ping failure
	g.Go(func() error {
		<-ctx.Done()
		return extserver.Shutdown(context.Background())
	})

	return g.Wait()
}

// nativeScheduleTiming returns deterministic timing metadata for a native
// interval schedule. A run reported before a valid start date is clamped to the
// first execution and its planned start date so clock skew cannot produce an
// execution count of zero or a pre-schedule planned time.
func nativeScheduleTiming(startDateRFC3339 string, intervalSecs int, runTimeUnix int64) (executionCount int64, plannedScheduleTime time.Time, clockSkewClamped bool) {
	runTime := time.Unix(runTimeUnix, 0).UTC()
	if startDateRFC3339 == "" || intervalSecs <= 0 {
		return 0, runTime, false
	}

	startTime, err := time.Parse(time.RFC3339, startDateRFC3339)
	if err != nil {
		return 0, runTime, false
	}
	startTime = startTime.UTC()

	if runTime.Before(startTime) {
		return 1, startTime, true
	}

	elapsedSeconds := runTimeUnix - startTime.Unix()
	executionCount = 1 + (elapsedSeconds / int64(intervalSecs))
	plannedScheduleTime = startTime.Add(time.Duration(executionCount-1) * time.Duration(intervalSecs) * time.Second)
	return executionCount, plannedScheduleTime, false
}

// nativeScheduleExecutionCount returns the 1-based execution count for a native
// interval schedule. It returns 0 for missing or invalid schedule metadata.
func nativeScheduleExecutionCount(startDateRFC3339 string, intervalSecs int, runTimeUnix int64) int64 {
	executionCount, _, _ := nativeScheduleTiming(startDateRFC3339, intervalSecs, runTimeUnix)
	return executionCount
}

// nativePlannedScheduleTime returns the intended schedule slot for a native interval schedule.
// Falls back to runTimeUnix when schedule metadata is missing or invalid.
func nativePlannedScheduleTime(startDateRFC3339 string, intervalSecs int, runTimeUnix int64) time.Time {
	_, plannedScheduleTime, _ := nativeScheduleTiming(startDateRFC3339, intervalSecs, runTimeUnix)
	return plannedScheduleTime
}

// shouldLogClockSkewWarn reports whether a clock-skew clamp warning should be
// emitted for scheduleName. The first call for a name returns true; later
// calls for the same name return false.
func (bt *osquerybeat) shouldLogClockSkewWarn(scheduleName string) bool {
	bt.mx.Lock()
	defer bt.mx.Unlock()
	if bt.clockSkewWarnLogged == nil {
		bt.clockSkewWarnLogged = make(map[string]struct{})
	}
	if _, logged := bt.clockSkewWarnLogged[scheduleName]; logged {
		return false
	}
	bt.clockSkewWarnLogged[scheduleName] = struct{}{}
	return true
}

func (bt *osquerybeat) enqueueScheduledProfile(profiler *scheduledQueryProfiler, ns string, qi QueryInfo, res QueryResult, responseID string) {
	// The pending policy decides, so profiling starts as soon as a policy
	// enables it rather than after osqueryd next fetches its configuration.
	if profiler == nil || !profiler.config.LookupQueryProfile(res.Name) {
		return
	}
	scheduleID := qi.ScheduleID
	if scheduleID == "" {
		scheduleID = res.Name
	}
	executionCount, _, _ := nativeScheduleTiming(qi.StartDate, qi.Interval, res.UnixTime)
	profiler.enqueue(scheduledProfileRequest{
		name: res.Name, query: qi.Query, namespace: ns, scheduleID: scheduleID,
		responseID: responseID, spaceID: qi.SpaceID, scheduleExecutionCount: executionCount,
	})
}

// handleScheduledQueryResult resolves and publishes res. It returns the rows,
// including the response, it did not publish because ResolveResult failed.
func (bt *osquerybeat) handleScheduledQueryResult(ctx context.Context, cli scheduledQueryClient, publisher scheduledQueryPublisher, ns string, qi QueryInfo, res QueryResult, responseID string) int {
	// Use policy schedule_id when set, otherwise query name.
	scheduleID := idOrDefault(qi.ScheduleID, res.Name)
	var totalHits int

	runTime := time.Unix(res.UnixTime, 0).UTC()
	scheduleExecutionCount, plannedScheduleTime, clockSkewClamped := nativeScheduleTiming(qi.StartDate, qi.Interval, res.UnixTime)
	if clockSkewClamped && bt.shouldLogClockSkewWarn(res.Name) {
		bt.log.Warnf(
			"Native scheduled query %q reported run time %s before start_date %s; possible clock skew, clamping to execution 1",
			res.Name,
			runTime.Format(time.RFC3339Nano),
			plannedScheduleTime.Format(time.RFC3339Nano),
		)
	}
	publishResolved := func(resultType, action string, hits []map[string]any) {
		totalHits += len(hits)
		meta := queryResultMeta(resultType, action, res, scheduleExecutionCount, plannedScheduleTime)
		publisher.Publish(config.Datastream(ns), scheduleID, "schedule_id", responseID, qi.SpaceID, qi.PackID, qi.PackName, qi.QueryName, meta, hits, qi.ECSMapping, nil)
	}

	if res.Action == "snapshot" {
		snapshot, err := cli.ResolveResult(ctx, qi.Query, res.Hits)
		if err != nil {
			bt.log.Errorf("failed to resolve snapshot query result types: %s", res.Name)
			return len(res.Hits) + 1
		}
		publishResolved("snapshot", "", snapshot)
	} else {
		if len(res.DiffResults.Added) > 0 {
			added, err := cli.ResolveResult(ctx, qi.Query, res.DiffResults.Added)
			if err != nil {
				bt.log.Errorf(`failed to resolve diff query "added" result types: %s`, res.Name)
				return len(res.DiffResults.Added) + len(res.DiffResults.Removed) + 1
			}
			publishResolved("diff", "added", added)
		}
		if len(res.DiffResults.Removed) > 0 {
			removed, err := cli.ResolveResult(ctx, qi.Query, res.DiffResults.Removed)
			if err != nil {
				bt.log.Errorf(`failed to resolve diff query "removed" result types: %s`, res.Name)
				return len(res.DiffResults.Removed) + 1
			}
			publishResolved("diff", "removed", removed)
		}
	}

	publisher.PublishScheduledResponse(scheduleID, qi.PackID, qi.PackName, qi.QueryName, qi.SpaceID, responseID, runTime, runTime, plannedScheduleTime, totalHits, scheduleExecutionCount)
	return 0
}

func queryResultMeta(typ, action string, res QueryResult, scheduleExecutionCount int64, plannedScheduleTime time.Time) map[string]any {
	m := map[string]any{
		"type":                     typ,
		"calendar_type":            res.CalendarTime,
		"unix_time":                res.UnixTime,
		"planned_schedule_time":    plannedScheduleTime.Format(time.RFC3339Nano),
		"epoch":                    res.Epoch,
		"counter":                  res.Counter,
		"schedule_execution_count": scheduleExecutionCount,
	}

	if action != "" {
		m["action"] = action
	}
	return m
}

func (bt *osquerybeat) setManagerPayload(b *beat.Beat) {
	if b.Manager != nil {
		b.Manager.SetPayload(map[string]any{
			"osquery_version": bt.osqueryVersion,
			"osquery_source":  bt.osquerySource,
		})
	}
}

type osqueryRuntimeSelection struct {
	BinDir        string
	ExtensionPath string
	Version       string
	Source        string
}

func (bt *osquerybeat) resolveOsqueryRuntime(ctx context.Context) (osqueryRuntimeSelection, error) {
	execPathFn := bt.executablePath
	if execPathFn == nil {
		execPathFn = os.Executable
	}
	exePath, err := execPathFn()
	if err != nil {
		return osqueryRuntimeSelection{}, err
	}
	bundledDir := filepath.Dir(exePath)

	bundledVersion, err := install.VerifyOsqueryBinary(runtime.GOOS, bundledDir, bt.log)
	if err != nil {
		bt.log.Warnf("failed to validate bundled osquery binary, fallback to distro version metadata: %v", err)
		bundledVersion = distro.OsquerydVersion()
	}
	result := osqueryRuntimeSelection{
		Version: bundledVersion,
		Source:  "bundled",
	}

	installDir := bundledDir
	installCfg := bt.osqueryInstallConfig
	if !installCfg.EnabledForPlatform(runtime.GOOS, runtime.GOARCH) {
		if err := installartifact.RemoveInstalled(installDir); err != nil {
			bt.log.Warnf("failed to cleanup previous custom osquery install, continue with bundled osquery: %v", err)
		}
		return result, nil
	}

	installed, err := installartifact.Ensure(ctx, installCfg, installDir, bt.log)
	if err != nil {
		return osqueryRuntimeSelection{}, err
	}
	bundledExtPath := osqd.OsqueryExtensionPathForPlatform(runtime.GOOS, bundledDir)
	if _, err := os.Stat(bundledExtPath); err != nil {
		return osqueryRuntimeSelection{}, fmt.Errorf("bundled osquery extension is required for custom runtime: %w", err)
	}

	return osqueryRuntimeSelection{
		BinDir:        installed.BinDir,
		ExtensionPath: bundledExtPath,
		Version:       installed.Version,
		Source:        "custom_artifact",
	}, nil
}

// Stop stops osquerybeat.
func (bt *osquerybeat) Stop() {
	bt.close()
}

func (bt *osquerybeat) WithOtelFactoryWrapper(wrapper cfgfile.FactoryWrapper) {
	bt.otelStatusFactoryWrapper = wrapper
}

func (bt *osquerybeat) registerActionHandler(b *beat.Beat, cli *osqdcli.Client, configPlugin *ConfigPlugin, rah *resetableActionHandler) {
	if b.Manager == nil {
		return
	}

	ah := &actionHandler{
		log:             bt.log,
		inputType:       osqueryInputType,
		publisher:       bt.pub,
		live:            bt.liveResults,
		queryExec:       cli,
		np:              configPlugin,
		profiles:        bt.liveProfiles,
		profileDefaults: configPlugin,
	}
	rah.Attach(ah)
	b.Manager.RegisterAction(rah)
}

func (bt *osquerybeat) unregisterActionHandler(b *beat.Beat, rah *resetableActionHandler) {
	if b.Manager != nil && rah != nil {
		b.Manager.UnregisterAction(rah)
	}
}

func (bt *osquerybeat) configurePublishers(inputs []config.InputConfig) error {
	publishing, err := config.GetPublishingConfig(inputs)
	if err != nil {
		return err
	}
	if bt.scheduledResults != nil {
		if err := bt.scheduledResults.configure(inputs, publishing.Scheduled); err != nil {
			return err
		}
	}
	// With no inputs the publishers keep their settings.
	if bt.liveResults != nil && len(inputs) > 0 {
		bt.liveResults.setTimeout(publishing.Live.Timeout)
	}
	return bt.pub.Configure(inputs)
}

// validatePolicy dry-runs the policy steps of configurePublishers and
// runOsquery, so that a policy that would fail them is rejected before any of
// it is applied. It also rejects settings that the build does not support.
func validatePolicy(ctx context.Context, log *logp.Logger, inputs []config.InputConfig) error {
	if err := config.CheckFIPS(inputs); err != nil {
		return fmt.Errorf("unsupported configuration: %w", err)
	}
	if _, err := config.GetPublishingConfig(inputs); err != nil {
		return err
	}
	if err := pub.CheckProcessors(inputs, log); err != nil {
		return err
	}
	_, err := newPolicyView(ctx, log, inputs)
	return err
}
