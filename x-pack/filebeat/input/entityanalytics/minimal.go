// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package entityanalytics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"go.uber.org/zap/exp/zapslog"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/libbeat/statestore"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/pkg/paths"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/kvstore"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider"
	"github.com/elastic/entcollect"
	"github.com/elastic/go-concert/ctxtool"
)

// minimalStateInput implements v2.Input for the minimal-state path.
type minimalStateInput struct {
	provider         entcollect.Provider
	providerName     string
	fullSyncInterval time.Duration
	incrSyncInterval time.Duration

	// client is the provider's HTTP client, or nil. Run sets its
	// transport to transport, wrapped with the request tracer that
	// tracer configures, except for requests to the URL prefixes in
	// untraced.
	client    *http.Client
	transport http.RoundTripper
	tracer    *provider.TracerConfig
	untraced  []string

	logger *logp.Logger
	store  statestore.States
	path   *paths.Path

	// useESStore selects the Elasticsearch state store from store in
	// place of the local bbolt store.
	useESStore bool
	// storeReadyTimeout is how long a sync waits for the Elasticsearch
	// state store to become ready. Zero means defaultStoreReadyTimeout.
	storeReadyTimeout time.Duration
}

var _ v2.Input = (*minimalStateInput)(nil)

// Name returns the input's name with its provider, as the legacy inputs
// are named. Filebeat labels the input's metrics with it, so dashboards
// find both implementations the same way.
func (n *minimalStateInput) Name() string {
	return Name + "-" + n.providerName
}

func (n *minimalStateInput) Test(_ v2.TestContext) error {
	return nil
}

func (n *minimalStateInput) Run(runCtx v2.Context, connector beat.PipelineConnector) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("minimal input %s panic with: %+v\n%s", runCtx.ID, r, debug.Stack())
			runCtx.Logger.Errorf("Minimal input %s panic: %+v", runCtx.ID, err)
		}
	}()

	runCtx.UpdateStatus(status.Starting, "")
	log := runCtx.Logger.With("provider", n.providerName)

	if n.client != nil {
		ctx := ctxtool.FromCanceller(runCtx.Cancelation)
		var traced http.RoundTripper
		traced, err = provider.TraceRequests(ctx, n.transport, n.tracer, runCtx.Agent.Paths, n.providerName, runCtx.IDWithoutName, log)
		if err != nil {
			return fmt.Errorf("could not set up request tracer: %w", err)
		}
		n.client.Transport, err = provider.SkipTracing(traced, n.transport, n.untraced)
		if err != nil {
			return fmt.Errorf("could not set up request tracer: %w", err)
		}
	}

	client, err := connector.ConnectWith(beat.ClientConfig{
		EventListener: kvstore.NewTxACKHandler(),
	})
	if err != nil {
		return fmt.Errorf("could not connect to publishing pipeline: %w", err)
	}
	defer client.Close()

	syncer, err := n.newSyncer(runCtx, log)
	if err != nil {
		if errors.Is(err, context.Canceled) && runCtx.Cancelation.Err() != nil {
			return nil // The input stopped while waiting for the store.
		}
		return err
	}
	defer syncer.close()

	slogger := slogLogger(log)
	reg := runCtx.MetricsRegistry
	if reg == nil {
		// Inputs run by Filebeat always have a registry, but tests may
		// not, and NewSyncMetrics panics without one.
		reg = monitoring.NewRegistry()
	}
	metrics := provider.NewSyncMetrics(reg, log)

	syncTimer := time.NewTimer(0) // fire immediately on first run
	incrTimer := time.NewTimer(n.incrSyncInterval)
	defer syncTimer.Stop()
	defer incrTimer.Stop()

	// The most recent full sync error, the most recent failed incremental
	// sync and the most recent incomplete incremental sync. The input is
	// degraded while any is set. A failed incremental sync is redone by the
	// next one, so the next sync of either kind that commits clears it. What
	// an incomplete one skipped is only collected again by a full sync, so
	// only a successful full sync clears it, as it clears the other two.
	var fullErr, incrErr, incrIncomplete error
	retry := provider.RetryBackoff{Initial: n.incrSyncInterval, Max: n.fullSyncInterval}

	runCtx.UpdateStatus(status.Running, "")
	for {
		select {
		case <-runCtx.Cancelation.Done():
			if !errors.Is(runCtx.Cancelation.Err(), context.Canceled) {
				return runCtx.Cancelation.Err()
			}
			return nil

		case <-syncTimer.C:
			start := time.Now()
			err := provider.RecoverSync(runCtx, log, func() error {
				return syncer.runSync(runCtx, n.provider, client, slogger, true)
			})
			// As in the legacy providers, an interrupted sync counts as
			// an error. So does an incomplete one, which leaves the input
			// degraded.
			metrics.SyncTotal.Inc()
			metrics.SyncProcessingTime.Update(time.Since(start).Nanoseconds())
			if err != nil {
				metrics.SyncError.Inc()
			}
			wait := n.fullSyncInterval
			switch {
			case err == nil:
				fullErr, incrErr, incrIncomplete = nil, nil, nil
				retry.Reset()
			case provider.SyncInterrupted(runCtx, err):
				log.Infow(provider.SyncInterruptedMsg, "error", err)
				continue // The input is stopping.
			case incomplete(err):
				// The sync was committed. What it could not collect is
				// collected again by the next full sync, so don't retry early.
				log.Warnw("Incomplete full sync", "error", err)
				fullErr = err
				retry.Reset()
			default:
				log.Errorw("Error running full sync", "error", err)
				fullErr = err
				wait = retry.Failed()
			}
			updateSyncStatus(runCtx, fullErr, incrErr, incrIncomplete, "Successful full sync")
			syncTimer.Reset(wait)
			log.Debugf("Next full sync expected at: %v", time.Now().Add(wait))

			if !incrTimer.Stop() {
				select {
				case <-incrTimer.C:
				default:
				}
			}
			incrTimer.Reset(n.incrSyncInterval)

		case <-incrTimer.C:
			start := time.Now()
			err := provider.RecoverSync(runCtx, log, func() error {
				return syncer.runSync(runCtx, n.provider, client, slogger, false)
			})
			metrics.UpdateTotal.Inc()
			metrics.UpdateProcessingTime.Update(time.Since(start).Nanoseconds())
			if err != nil {
				metrics.UpdateError.Inc()
			}
			switch {
			case err == nil:
				incrErr = nil
			case provider.SyncInterrupted(runCtx, err):
				log.Infow(provider.SyncInterruptedMsg, "error", err)
				continue // The input is stopping.
			case incomplete(err):
				log.Warnw("Incomplete incremental sync", "error", err)
				incrErr, incrIncomplete = nil, err
			default:
				log.Errorw("Error running incremental sync", "error", err)
				incrErr = err
			}
			updateSyncStatus(runCtx, fullErr, incrErr, incrIncomplete, "Successful incremental sync")
			incrTimer.Reset(n.incrSyncInterval)
			log.Debugf("Next incremental sync expected at: %v", time.Now().Add(n.incrSyncInterval))
		}
	}
}

// incomplete reports whether err is an *entcollect.IncompleteError: the
// sync finished and was committed, but some data could not be collected.
func incomplete(err error) bool {
	var ie *entcollect.IncompleteError
	return errors.As(err, &ie)
}

// updateSyncStatus reports the input as degraded if any of the full sync
// error, the failed incremental sync error or the incomplete incremental
// sync error is set, and as running with msg otherwise.
func updateSyncStatus(runCtx v2.Context, fullErr, incrErr, incrIncomplete error, msg string) {
	switch {
	case fullErr != nil:
		runCtx.UpdateStatus(status.Degraded, degradedMsg("full", fullErr))
	case incrErr != nil:
		runCtx.UpdateStatus(status.Degraded, degradedMsg("incremental", incrErr))
	case incrIncomplete != nil:
		runCtx.UpdateStatus(status.Degraded, degradedMsg("incremental", incrIncomplete))
	default:
		runCtx.UpdateStatus(status.Running, msg)
	}
}

// degradedMsg returns the status message for a failed or incomplete sync
// of the given kind, "full" or "incremental".
func degradedMsg(kind string, err error) string {
	var ie *entcollect.IncompleteError
	if !errors.As(err, &ie) {
		return fmt.Sprintf("Error running %s sync: %v", kind, err)
	}
	if ie.Err == nil {
		return fmt.Sprintf("Incomplete %s sync", kind)
	}
	return fmt.Sprintf("Incomplete %s sync: %v", kind, ie.Err)
}

// syncer abstracts state storage for sync operations. The bbolt
// implementation uses transactions for atomicity; the ES-backed
// implementation relies on entcollect.Buffer for batching without
// transactional guarantees.
type syncer interface {
	runSync(runCtx v2.Context, provider entcollect.Provider, client beat.Client, slogger *slog.Logger, full bool) error
	close()
}

func (n *minimalStateInput) newSyncer(runCtx v2.Context, log *logp.Logger) (syncer, error) {
	if n.useESStore {
		if n.store == nil {
			return nil, errors.New("ES state store enabled but no statestore was injected")
		}
		return n.newESSyncer(runCtx, log)
	}
	return n.newBBoltSyncer(runCtx, log)
}

// bboltSyncer uses local bbolt storage with transactional semantics.
type bboltSyncer struct {
	store      *kvstore.Store
	bucketName string
}

func (n *minimalStateInput) newBBoltSyncer(runCtx v2.Context, log *logp.Logger) (*bboltSyncer, error) {
	store, err := kvstore.OpenInputStore(runCtx, n.path, log)
	if err != nil {
		return nil, err
	}
	return &bboltSyncer{
		store:      store,
		bucketName: "entcollect." + n.providerName,
	}, nil
}

func (s *bboltSyncer) runSync(runCtx v2.Context, provider entcollect.Provider, client beat.Client, slogger *slog.Logger, full bool) error {
	ctx := v2.GoContextFromCanceler(runCtx.Cancelation)
	tx, err := s.store.BeginTx(true)
	if err != nil {
		return fmt.Errorf("unable to begin transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // best-effort cleanup

	es := kvstore.NewEntcollectStore(tx, s.bucketName)
	buf := entcollect.NewBuffer(es)

	tracker := kvstore.NewTxTracker(ctx)
	pub := kvstore.NewPublisher(client, runCtx.ID, tracker)

	if full {
		err = provider.FullSync(ctx, buf, pub, slogger)
	} else {
		err = provider.IncrementalSync(ctx, buf, pub, slogger)
	}

	// Always wait for in-flight events to be ACKed, even on error.
	tracker.Wait()

	// An incomplete sync is committed, and its error returned after.
	if err != nil && !incomplete(err) {
		buf.Discard()
		return err
	}

	if ctx.Err() != nil {
		buf.Discard()
		return ctx.Err()
	}

	if err := buf.Commit(); err != nil {
		return fmt.Errorf("unable to commit buffer: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("unable to commit transaction: %w", err)
	}
	return err // The sync's IncompleteError, if any.
}

func (s *bboltSyncer) close() {
	s.store.Close()
}

// esSyncer uses the Elasticsearch-backed state store for agentless
// deployments. No transactional atomicity — entcollect.Buffer
// provides application-level batching.
type esSyncer struct {
	store        *statestore.Store
	readyTimeout time.Duration // Zero means defaultStoreReadyTimeout.
}

func (n *minimalStateInput) newESSyncer(runCtx v2.Context, log *logp.Logger) (*esSyncer, error) {
	s, err := n.store.StoreFor(Name, runCtx.ID)
	if err != nil {
		return nil, fmt.Errorf("unable to open ES state store: %w", err)
	}
	log.Info("Using Elasticsearch-backed state store")
	return &esSyncer{store: s, readyTimeout: n.storeReadyTimeout}, nil
}

func (s *esSyncer) runSync(runCtx v2.Context, provider entcollect.Provider, client beat.Client, slogger *slog.Logger, full bool) error {
	ctx := v2.GoContextFromCanceler(runCtx.Cancelation)

	if err := waitStoreReady(ctx, s.store, s.readyTimeout); err != nil {
		return err
	}

	es := kvstore.NewStateStoreAdapter(s.store)
	buf := entcollect.NewBuffer(es)

	tracker := kvstore.NewTxTracker(ctx)
	pub := kvstore.NewPublisher(client, runCtx.ID, tracker)

	var err error
	if full {
		err = provider.FullSync(ctx, buf, pub, slogger)
	} else {
		err = provider.IncrementalSync(ctx, buf, pub, slogger)
	}

	// Always wait for in-flight events to be ACKed, even on error.
	tracker.Wait()

	// An incomplete sync is committed, and its error returned after.
	if err != nil && !incomplete(err) {
		buf.Discard()
		return err
	}

	if ctx.Err() != nil {
		buf.Discard()
		return ctx.Err()
	}

	if err := buf.Commit(); err != nil {
		return fmt.Errorf("unable to commit buffer: %w", err)
	}
	return err // The sync's IncompleteError, if any.
}

// waitStoreReady waits for store to become ready, for at most timeout, or
// defaultStoreReadyTimeout if timeout is zero. If ctx is done first, the
// error wraps ctx's error.
func waitStoreReady(ctx context.Context, store *statestore.Store, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = defaultStoreReadyTimeout
	}
	readyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := store.WaitReady(readyCtx)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		return fmt.Errorf("elasticsearch state store not ready after %v: it has not received an Elasticsearch output configuration or has not finished connecting", timeout)
	default:
		return fmt.Errorf("elasticsearch state store not ready: %w", err)
	}
}

// defaultStoreReadyTimeout is how long a sync waits for the Elasticsearch
// state store to become ready before it fails. The store is not ready until
// Filebeat receives an Elasticsearch output configuration and has tried to
// connect with it, which may never happen. Store operations wait for that
// without regard to the input's context, so without this wait the sync
// could hang and the input could not be stopped or report the problem.
const defaultStoreReadyTimeout = 30 * time.Second

func (s *esSyncer) close() {
	s.store.Close()
}

// slogLogger bridges logp.Logger to *slog.Logger using zapslog.
func slogLogger(l *logp.Logger) *slog.Logger {
	opts := []zapslog.HandlerOption{zapslog.WithCaller(true)}
	if name := l.Name(); name != "" {
		opts = append(opts, zapslog.WithName(name))
	}
	return slog.New(zapslog.NewHandler(l.Core(), opts...))
}
