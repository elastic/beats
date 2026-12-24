// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package input_logfile

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"

	inputv2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

// pollGracePeriod bounds how long an input's poll chain waits for one due source
// to finish polling (typically a stat()) before moving on to the next. It is well
// above normal stat() latency even under load, so a healthy poll always finishes
// within it; see pollWithGracePeriod.
const pollGracePeriod = 100 * time.Millisecond

// defaultStuckHarvesterGrace bounds how long StopHarvesters waits for cancelled
// harvesters to unwind before giving up: a harvester still blocked past it
// (e.g. stuck in Publish because output backpressure never clears) is left
// running in the background rather than hanging the input's shutdown forever.
const defaultStuckHarvesterGrace = time.Minute

// permanentHarvesterError marks a harvester setup failure that should degrade
// the input's status rather than being silently retried on the next scan.
type permanentHarvesterError struct {
	err error
}

func (e permanentHarvesterError) Error() string { return e.err.Error() }
func (e permanentHarvesterError) Unwrap() error { return e.err }

func isPermanentHarvesterError(err error) bool {
	var permanentErr permanentHarvesterError
	return errors.As(err, &permanentErr)
}

// sourceStatus is the scheduling state of a source. A source is in exactly one
// status at a time (guarded by harvesterRunner.mu), which guarantees a
// single reader goroutine operates a source's session at any moment.
type sourceStatus int

const (
	statusUnset   sourceStatus = iota // zero value: created, not yet scheduled
	statusNew                         // admitted with an open slot, no reader yet
	statusRunning                     // a reader goroutine is reading it
	statusParked                      // caught up to EOF; watched by the waker
	statusPolling                     // the waker is evaluating it
	statusWaiting                     // admitted but queued: no slot, no fd, no reader
	statusClosing                     // being torn down
)

// sourceState is the passive per-source state: the open reading session plus the
// registry resource, pipeline client, cursor and cancellation. A source's file
// handle (in the session) stays open while it is being harvested, but it only
// has a goroutine while it is actively reading.
type sourceState struct {
	runner *harvesterRunner

	srcID   string
	src     Source
	session HarvesterSession

	resource  *resource
	client    beat.Client
	cursor    Cursor
	publisher *cursorPublisher
	ctx       inputv2.Context
	cancel    context.CancelFunc

	// closedOffset is what finish reports to the observer for a source whose
	// session failed to open, if hasClosedOffset is set.
	closedOffset    int64
	hasClosedOffset bool

	// Runner bookkeeping, guarded by harvesterRunner.mu.
	status         sourceStatus
	holdsSlot      bool // occupies one of the harvesterLimit open slots
	setUp          bool // resources (lock/client/session) acquired
	isGZIP         bool // source reads a GZIP file; for the GZIP lifecycle metrics
	backoff        time.Duration
	nextCheck      time.Time
	nextStateCheck time.Time
	finished       bool
	done           chan struct{} // closed by finish; lets Restart wait for teardown
}

// harvesterRunner implements HarvesterGroup by spawning one short-lived
// reader goroutine per source that has data to read. A reader reads its source
// until the read would block (then parks it for the waker) or a terminal
// condition is reached (then tears it down), and exits. The waker re-spawns a
// reader when a parked source has new data. So the number of goroutines tracks
// the amount of active work, not the number of files: idle/tailing files cost no
// goroutine, while a burst of ready files gets full read concurrency.
//
// harvester_limit, when > 0, is a hard cap on the number of simultaneously open
// files: sources holding a file descriptor, whether actively reading or parked.
// A source that cannot get an open slot is queued and promoted (FIFO) when an
// open file closes, so the fd count never exceeds the limit; 0 (the default) is
// unbounded. The limit is per input: the engine shares scheduling, not the file
// descriptor budget.
type harvesterRunner struct {
	engine        *engine
	releaseEngine func()

	pipeline     beat.PipelineConnector
	harvester    Harvester
	cleanTimeout time.Duration
	store        *store
	ackCH        *updateChan
	identifier   *SourceIdentifier
	metrics      *Metrics
	inputID      string

	// harvesterLimit, when > 0, is a hard cap on the number of simultaneously
	// open files. Sources that cannot get an open slot are queued (see waiting).
	harvesterLimit uint64

	ctx      inputv2.Context // input lifetime context, for the waker
	observer HarvesterObserver

	// readUntilEOF, when enabled, makes StopHarvesters drain every source to EOF
	// (bounded by its Timeout) before tearing it down, instead of cancelling
	// in-flight reads. See StopHarvesters.
	readUntilEOF ReadUntilEOFConfig

	// backoff bounds how the waker paces re-checking a parked source; see
	// growBackoff.
	backoff BackoffConfig

	// stateCheckInterval is the maximum time a parked source can go without a
	// Poll, regardless of how far its read backoff has grown: it bounds how
	// promptly close.on_state_change.removed/renamed/inactive and
	// close.reader.after_interval are detected. See park.
	stateCheckInterval time.Duration

	// stuckGrace bounds how long StopHarvesters waits for cancelled harvesters to
	// unwind before leaving a stuck one running in the background; see
	// defaultStuckHarvesterGrace.
	stuckGrace time.Duration

	// Observability gauges (nil when no metrics registry is available).
	mActive  *monitoring.Uint // sources with a reader goroutine
	mParked  *monitoring.Uint // sources parked, watched by the waker
	mWaiting *monitoring.Uint // sources queued, waiting for an open slot

	// mu points at the engine's mutex, which guards this runner's scheduling
	// state as well as the engine's parked heap; see engine.mu.
	mu     *sync.Mutex
	states map[string]*sourceState
	closed bool
	// draining is set during a read_until_eof shutdown: while it is true a reader
	// that catches up to EOF tears its source down instead of parking it.
	draining bool
	// nActive/nParked track the gauge counts incrementally to avoid recounting
	// under the lock. Guarded by mu.
	nActive int
	nParked int
	// nOpen counts sources holding an open slot (an open fd, reading or parked).
	// waiting is the FIFO of sources admitted but not yet opened because the
	// limit was reached; they are promoted as slots free. nWaiting mirrors the
	// live waiting count for the gauge. All guarded by mu.
	nOpen    uint64
	waiting  []*sourceState
	nWaiting int

	// pollQueue holds the due sources the scheduler has handed to this input, and
	// polling reports whether a chain is draining them. At most one chain runs per
	// input, so an input's polls happen in turn while inputs poll concurrently
	// with one another. Guarded by mu. See enqueuePoll.
	pollQueue []*sourceState
	polling   bool

	wg sync.WaitGroup
}

func newHarvesterRunner(
	engine *engine,
	releaseEngine func(),
	ctx inputv2.Context,
	harvesterLimit uint64,
	pipeline beat.PipelineConnector,
	harvester Harvester,
	cleanTimeout time.Duration,
	store *store,
	ackCH *updateChan,
	identifier *SourceIdentifier,
	metrics *Metrics,
	inputID string,
	readUntilEOF ReadUntilEOFConfig,
	backoff BackoffConfig,
	stateCheckInterval time.Duration,
) *harvesterRunner {
	g := &harvesterRunner{
		engine:             engine,
		releaseEngine:      releaseEngine,
		mu:                 &engine.mu,
		pipeline:           pipeline,
		harvester:          harvester,
		cleanTimeout:       cleanTimeout,
		store:              store,
		ackCH:              ackCH,
		identifier:         identifier,
		metrics:            metrics,
		inputID:            inputID,
		readUntilEOF:       readUntilEOF,
		backoff:            backoff,
		stateCheckInterval: stateCheckInterval,
		stuckGrace:         defaultStuckHarvesterGrace,
		harvesterLimit:     harvesterLimit,
		ctx:                ctx,
		states:             map[string]*sourceState{},
	}

	if reg := ctx.MetricsRegistry; reg != nil {
		g.mActive = monitoring.NewUint(reg, "harvester_active_readers")
		g.mParked = monitoring.NewUint(reg, "harvester_parked")
		g.mWaiting = monitoring.NewUint(reg, "harvester_waiting")
	}

	return g
}

// start makes this runner ready to be scheduled.
func (g *harvesterRunner) start() {
	g.engine.start()

	if g.harvesterLimit > 0 {
		g.ctx.Logger.Infof("starting filestream harvester (max %d open files)", g.harvesterLimit)
	} else {
		g.ctx.Logger.Info("starting filestream harvester (unlimited open files)")
	}
}

func (g *harvesterRunner) SetObserver(o HarvesterObserver) { g.observer = o }

// run spawns a reader goroutine for state unless one is already reading it (or it is
// being torn down, or the group is shutting down). While draining (read_until_eof
// shutdown) a closed runner still spawns readers for parked sources.
func (g *harvesterRunner) run(state *sourceState) {
	g.mu.Lock()
	switch {
	// Shutting down without draining: finishRemaining sweeps remaining sources.
	case g.closed && !g.draining:
		g.mu.Unlock()
		return
	// A reader goroutine already owns state and will tear it down.
	case state.status == statusRunning:
		g.mu.Unlock()
		return
	// PollResume hand-off holder: Stop/stopAndWait may set statusClosing on a
	// polling source without finishing (see Stop); tear down here. finish() is
	// idempotent.
	case state.finished || state.status == statusClosing:
		g.mu.Unlock()
		g.finish(state)
		return
	}
	g.setStatus(state, statusRunning)
	g.wg.Add(1)
	g.mu.Unlock()

	go g.readOnce(state)
}

// readOnce reads a source until the read would block or a terminal condition is
// reached, then parks or tears it down and exits.
func (g *harvesterRunner) readOnce(state *sourceState) {
	defer g.wg.Done()

	g.mu.Lock()
	if state.status == statusClosing || state.finished {
		g.mu.Unlock()
		g.finish(state)
		return
	}
	needSetup := !state.setUp
	g.mu.Unlock()

	// First read of a source acquires its lock, client and session. Subsequent
	// reads (after a park/resume) reuse them, so a tailing file keeps its fd open.
	if needSetup {
		state.ctx.Logger.Debug("Starting harvester for file")
		if err := g.setup(state); err != nil {
			state.ctx.Logger.Errorf("could not set up harvester: %v", err)
			// Report permanent setup failures as a degraded state for the input.
			if isPermanentHarvesterError(err) {
				state.ctx.UpdateStatus(
					status.Degraded,
					fmt.Sprintf("Harvester for Filestream input %q failed: %s", g.inputID, err),
				)
			}
			g.finish(state)
			return
		}
		g.mu.Lock()
		state.setUp = true
		closing := state.status == statusClosing || state.finished
		g.mu.Unlock()
		if closing {
			g.finish(state)
			return
		}
	}

	for {
		beforePublished, beforeRead := state.session.Offset(), state.session.ReadOffset()
		verdict, err := state.session.ReadSlice(state.ctx, state.publisher)
		afterPublished, afterRead := state.session.Offset(), state.session.ReadOffset()
		// Bytes buffered by a stateful parser (e.g. multiline) advance the read
		// offset without advancing the published one; the source is still
		// active, so that counts as progress.
		progressed := afterPublished > beforePublished || afterRead > beforeRead

		g.mu.Lock()
		if state.status == statusClosing || state.finished {
			g.mu.Unlock()
			g.finish(state)
			return
		}

		if err != nil || verdict == SliceDone {
			g.mu.Unlock()
			if err != nil {
				state.ctx.Logger.Debugf("Harvester stopped with error: %v", err)
			}
			g.finish(state)
			return
		}

		if verdict == SliceBudget {
			// The slice budget elapsed but the file still has data. While draining
			// keep reading in this goroutine so the drain reaches EOF (bounded by
			// the drain-timeout cancel).
			if g.draining {
				g.mu.Unlock()
				continue
			}
			g.park(state, 0)
			g.mu.Unlock()
			g.signalWaker()
			return
		}

		// SliceYield: caught up to EOF. During a read_until_eof shutdown the source
		// has now been drained, so publish whatever a stateful parser still
		// buffers (it would otherwise be lost: nothing more is coming) and tear
		// the source down instead of parking it. Flush runs outside g.mu, as it
		// publishes; the cancel drainAndStop issues on timeout unblocks it.
		if g.draining {
			g.mu.Unlock()
			if err := state.session.Flush(state.ctx, state.publisher); err != nil {
				state.ctx.Logger.Debugf("Harvester flush stopped with error: %v", err)
			}
			g.finish(state)
			return
		}

		// Park for the waker and exit the goroutine. A slice that made progress resets
		// the backoff; one that read nothing grows it.
		if progressed {
			g.park(state, g.backoff.Init)
		} else {
			g.park(state, growBackoff(state.backoff, g.backoff.Init, g.backoff.Max))
		}
		g.mu.Unlock()
		g.signalWaker()
		return
	}
}

// currentResource reads the key, source, and store resource under the same
// lock as Migrate, so setup receives a consistent snapshot.
func (g *harvesterRunner) currentResource(state *sourceState) (string, Source, *resource) {
	g.mu.Lock()
	defer g.mu.Unlock()

	return state.srcID, state.src, g.store.Get(state.srcID)
}

// setup acquires the per-source resources: registry lock, pipeline client,
// cursor/publisher and the reading session, populating state. On error it releases
// whatever it acquired and leaves state's resource fields nil.
func (g *harvesterRunner) setup(state *sourceState) error {
	id, src, resource := g.currentResource(state)
	if err := lockResource(state.ctx, resource, id); err != nil {
		return err
	}

	client, err := g.pipeline.ConnectWith(beat.ClientConfig{
		EventListener: newInputACKHandler(g.ackCH),
		Processing: beat.ProcessingConfig{
			NormalizeInPlace: true,
		},
	})
	if err != nil {
		releaseResource(resource)
		// A pipeline connection failure is not transient; surface it as a
		// degraded input status rather than silently retrying each scan.
		return permanentHarvesterError{
			err: fmt.Errorf("error while connecting to output with pipeline: %w", err),
		}
	}

	g.store.UpdateTTL(resource, g.cleanTimeout)

	state.resource = resource
	state.client = client
	state.cursor = makeCursor(resource)
	state.publisher = &cursorPublisher{canceler: state.ctx.Cancelation, client: client, cursor: &state.cursor}

	session, err := g.harvester.OpenSession(state.ctx, src, id, state.cursor, g.metrics)
	if err != nil {
		// Unnotified, the watcher never emits another event for an unchanged
		// file, so a transient open failure (fd exhaustion) strands it. Read the
		// offset before releasing the resource, while the cursor is still readable.
		state.closedOffset, state.hasClosedOffset = cursorOffset(state.ctx.Logger, state.cursor)
		_ = client.Close()
		releaseResource(resource)
		state.resource = nil
		state.client = nil
		state.publisher = nil
		return err
	}
	g.publishSession(state, session)
	state.isGZIP = session.IsGZIP()

	g.metrics.FilesActive.Inc()
	g.metrics.HarvesterRunning.Inc()
	g.metrics.FilesOpened.Inc()
	g.metrics.HarvesterOpenFiles.Inc()
	g.metrics.HarvesterStarted.Inc()
	if state.isGZIP {
		g.metrics.FilesGZIPActive.Inc()
		g.metrics.HarvesterGZIPRunning.Inc()
		g.metrics.FilesGZIPOpened.Inc()
		g.metrics.HarvesterOpenGZIPFiles.Inc()
		g.metrics.HarvesterGZIPStarted.Inc()
	}

	return nil
}

// Start registers a newly discovered source and starts reading it.
func (g *harvesterRunner) Start(ctx inputv2.Context, src Source) {
	g.enqueue(ctx, src)
}

// Restart stops a possibly-running harvester for the source and starts a fresh
// one. It does not block.
func (g *harvesterRunner) Restart(ctx inputv2.Context, src Source) {
	g.spawn(func() {
		srcID := g.identifier.ID(src)
		g.mu.Lock()
		state := g.states[srcID]
		g.mu.Unlock()
		if state != nil {
			g.stopAndWait(state)
		}
		g.enqueue(ctx, src)
	})
}

// enqueue registers a source and spawns a reader for it. Repeated calls for an
// already-known source are ignored; a parked source is resumed by the waker, not
// here.
func (g *harvesterRunner) enqueue(ctx inputv2.Context, src Source) {
	srcID := g.identifier.ID(src)

	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	if _, exists := g.states[srcID]; exists {
		g.mu.Unlock()
		ctx.Logger.Debugf("Harvester already running for file %q", src.LogPath())
		return
	}

	// Standalone cancel context, deliberately NOT a child of the input context:
	// making 10k+ sources children of one parent serialises them on the parent's
	// mutex (context.removeChild on every create/cancel). Input shutdown cancels
	// every source explicitly via StopHarvesters (deferred in the prospector's
	// Run), and Stop cancels individual sources, so the parent link is not needed
	// for propagation.
	hctx, cancel := context.WithCancel(context.Background())
	ctx.Cancelation = hctx
	ctx.Logger = ctx.Logger.WithLazy(zap.String("source_file", src.LogPath()))

	state := &sourceState{
		runner: g,
		srcID:  srcID,
		src:    src,
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	g.states[srcID] = state

	// Hard open-files limit: if every slot is taken, queue the source instead of
	// opening it. It holds no fd and no goroutine until finish() promotes it when
	// an open file closes.
	if g.harvesterLimit > 0 && g.nOpen >= g.harvesterLimit {
		g.setStatus(state, statusWaiting)
		g.waiting = append(g.waiting, state)
		g.mu.Unlock()
		ctx.Logger.Debugf("harvester_limit (%d) reached, queueing file %q", g.harvesterLimit, src.LogPath())
		return
	}

	state.holdsSlot = true
	g.nOpen++
	g.setStatus(state, statusNew)
	g.mu.Unlock()

	g.run(state)
}

// promoteLocked moves the next live waiting source into an open slot and returns
// it so the caller can spawn a reader (outside g.mu). Stale entries — sources
// stopped while queued — are skipped. Returns nil if nothing is waiting. Caller
// holds g.mu.
func (g *harvesterRunner) promoteLocked() *sourceState {
	for len(g.waiting) > 0 {
		next := g.waiting[0]
		g.waiting[0] = nil
		g.waiting = g.waiting[1:]
		if len(g.waiting) == 0 {
			g.waiting = nil
		}
		if next.finished || next.status != statusWaiting {
			continue // stopped or already claimed while queued
		}
		next.holdsSlot = true
		g.nOpen++
		g.setStatus(next, statusNew)
		return next
	}
	return nil
}

func (s sourceStatus) isActive() bool {
	return s == statusNew || s == statusRunning || s == statusPolling
}

// noReader reports whether a source in this status has no goroutine that will
// tear it down after a cancel: a parked source is skipped by the waker, a
// waiting source has no reader at all, and a new source's run() finishes it
// without spawning a reader.
func (s sourceStatus) noReader() bool {
	return s == statusParked || s == statusNew || s == statusWaiting
}

// setStatus transitions state to ns and keeps the active/parked gauge counters in
// sync. statusClosing counts as neither. Caller holds g.mu.
func (g *harvesterRunner) setStatus(state *sourceState, ns sourceStatus) {
	old := state.status
	if old == ns {
		return
	}
	switch {
	case old == statusParked:
		g.nParked--
	case old == statusWaiting:
		g.nWaiting--
	case old.isActive():
		g.nActive--
	}
	switch {
	case ns == statusParked:
		g.nParked++
	case ns == statusWaiting:
		g.nWaiting++
	case ns.isActive():
		g.nActive++
	}
	state.status = ns
	g.publishGauges()
}

// park schedules state to be polled by the waker after backoff, recording it on the
// parked min-heap. Caller holds g.mu.
func (g *harvesterRunner) park(state *sourceState, backoff time.Duration) {
	state.backoff = backoff
	now := time.Now()
	if !state.nextStateCheck.After(now) {
		state.nextStateCheck = now.Add(g.stateCheckInterval)
	}
	due := now.Add(backoff)
	if state.nextStateCheck.Before(due) {
		due = state.nextStateCheck
	}
	// Parser state buffered across slices (e.g. a multiline event) must be
	// flushed when its deadline elapses, however far the backoff has grown. A
	// deadline already in the past makes the source due immediately.
	if state.session != nil {
		if deadline := state.session.PendingDeadline(); !deadline.IsZero() && deadline.Before(due) {
			due = deadline
		}
	}
	state.nextCheck = due
	g.setStatus(state, statusParked)
	heap.Push(&g.engine.parked, &parkedEntry{state: state, due: due})
}

// enqueuePoll hands a due source to this input's poll chain, starting the chain
// if one is not already draining. It does not block: the scheduler hands every
// due source to its own input and goes straight back to sleep, so no input waits
// on another's polls.
func (g *harvesterRunner) enqueuePoll(state *sourceState) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.closed {
		// The input began shutting down after the scheduler claimed this source;
		// finishRemaining tears it down. Starting a poll now would race that.
		return
	}
	g.pollQueue = append(g.pollQueue, state)
	if g.polling {
		return
	}
	g.polling = true
	if !g.spawnUnlocked(g.drainPolls) {
		g.polling = false
	}
}

// drainPolls polls this input's queued sources one at a time until the queue is
// empty, then exits. Only one chain runs per input (see polling), so an input's
// polls never overlap and a slow source delays only its own input's queue.
// Sources left queued when the input closes stay claimed; finishRemaining tears
// them down.
func (g *harvesterRunner) drainPolls() {
	for {
		g.mu.Lock()
		if g.closed || len(g.pollQueue) == 0 {
			g.polling = false
			g.pollQueue = nil
			g.mu.Unlock()
			return
		}
		state := g.pollQueue[0]
		g.pollQueue[0] = nil
		g.pollQueue = g.pollQueue[1:]
		g.mu.Unlock()

		g.pollWithGracePeriod(state)
	}
}

// pollWithGracePeriod runs pollParked for state on its own goroutine, waiting up
// to pollGracePeriod for it, so a stuck Poll (a stat() on an unresponsive mount)
// cannot hold up the rest of this input's queue. The abandoned poll keeps running
// in the background, tracked via g.spawn.
func (g *harvesterRunner) pollWithGracePeriod(state *sourceState) {
	done := make(chan struct{})
	if !g.spawn(func() {
		g.pollParked(state)
		close(done)
	}) {
		return
	}

	select {
	case <-done:
	case <-time.After(pollGracePeriod):
	}
}

// pollParked polls one due source and acts on the result: resume (spawn a
// reader), close (tear down) or re-park. Must be called without holding g.mu.
func (g *harvesterRunner) pollParked(state *sourceState) {
	result := state.session.Poll()

	g.mu.Lock()
	if state.status == statusClosing || state.finished {
		g.mu.Unlock()
		g.finish(state)
		return
	}
	if state.status != statusPolling {
		// Claimed by another actor (e.g. a drain reader during shutdown) while we
		// were polling; leave it to that actor.
		g.mu.Unlock()
		return
	}
	switch result {
	case PollResume:
		g.mu.Unlock()
		g.run(state) // new data: spawn a reader
	case PollClose:
		g.mu.Unlock()
		g.finish(state)
	default: // PollPark
		g.park(state, growBackoff(state.backoff, g.backoff.Init, g.backoff.Max))
		g.mu.Unlock()
		g.signalWaker()
	}
}

// publishGauges updates the observability gauges from the maintained counters.
// Caller holds g.mu.
func (g *harvesterRunner) publishGauges() {
	if g.mActive == nil {
		return
	}
	g.mActive.Set(uint64(g.nActive))   //nolint:gosec // counters are non-negative
	g.mParked.Set(uint64(g.nParked))   //nolint:gosec // counters are non-negative
	g.mWaiting.Set(uint64(g.nWaiting)) //nolint:gosec // counters are non-negative
}

// Stop stops a running harvester for a source. It does not block on an active
// read: it cancels the source and lets the reading goroutine tear it down.
func (g *harvesterRunner) Stop(src Source) {
	srcID := g.identifier.ID(src)

	g.mu.Lock()
	state := g.states[srcID]
	if state == nil {
		g.mu.Unlock()
		return
	}
	prev := state.status
	g.setStatus(state, statusClosing)
	cancel := state.cancel
	g.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	// If no goroutine holds the source (see noReader), tear it down here; for
	// running/polling, the reader or waker that holds it finishes it after the
	// cancel.
	if prev.noReader() {
		g.finish(state)
	}
}

// stopAndWait stops a source and blocks until it has been fully torn down. Used
// by Restart so the new harvester does not race the old one's resource lock.
func (g *harvesterRunner) stopAndWait(state *sourceState) {
	g.mu.Lock()
	if state.finished {
		// A finish is already in flight; wait for it to fully tear down (done is
		// closed last, after the source is removed) so a following enqueue does
		// not see the dying source and skip the restart.
		done := state.done
		g.mu.Unlock()
		<-done
		return
	}
	prev := state.status
	g.setStatus(state, statusClosing)
	cancel := state.cancel
	done := state.done
	g.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	// A source with no reader (see noReader) has no goroutine that will finish
	// it, so tear it down here; otherwise wait for the holder to do it.
	if prev.noReader() {
		g.finish(state)
		return
	}
	<-done
}

// finish tears down a source's resources exactly once and removes it from the
// runner. It must be called without holding g.mu and never while a goroutine
// is inside the source's ReadSlice (the status/cancel protocol guarantees this).
func (g *harvesterRunner) finish(state *sourceState) {
	g.mu.Lock()
	if state.finished {
		g.mu.Unlock()
		return
	}
	g.setStatus(state, statusClosing) // adjust gauge counters from whatever it was
	state.finished = true
	wasSetUp := state.setUp
	g.mu.Unlock()

	log := state.ctx.Logger
	offset, notify := state.closedOffset, state.hasClosedOffset
	if state.session != nil {
		offset, notify = state.session.Offset(), true
		state.resource.setEndedAtEOF(state.session.EndedAtEOF())
		log.Debug("Closing reader of filestream")
		_ = state.session.Close()
	}
	if state.client != nil {
		_ = state.client.Close()
	}
	if state.resource != nil {
		releaseResource(state.resource)
	}
	if state.cancel != nil {
		state.cancel()
	}

	// Only balance the metrics that setup incremented; a source torn down before
	// it was set up never incremented them.
	if wasSetUp {
		g.metrics.FilesActive.Dec()
		g.metrics.HarvesterRunning.Dec()
		g.metrics.FilesClosed.Inc()
		g.metrics.HarvesterOpenFiles.Dec()
		g.metrics.HarvesterClosed.Inc()
		if state.isGZIP {
			g.metrics.FilesGZIPActive.Dec()
			g.metrics.HarvesterGZIPRunning.Dec()
			g.metrics.FilesGZIPClosed.Inc()
			g.metrics.HarvesterOpenGZIPFiles.Dec()
			g.metrics.HarvesterGZIPClosed.Inc()
		}
		log.Debug("Stopped harvester for file")
	}

	// Remove the source from the runner only after its resources are released,
	// so anything that observes the removal (Restart's <-done wait, hasID) sees a
	// fully torn-down source rather than one still closing its session. The
	// observer is told only after the removal too, because a Start prompted by
	// the notification ignores a source that is still registered. Releasing
	// the slot here (after the fd is closed) and promoting the next queued source
	// keeps the open-files count at or below harvesterLimit at all times.
	g.mu.Lock()
	delete(g.states, state.srcID)
	var promoted *sourceState
	if state.holdsSlot {
		state.holdsSlot = false
		g.nOpen--
		if !g.closed {
			promoted = g.promoteLocked()
		}
	}
	g.mu.Unlock()

	if notify {
		g.notifyObserver(state, offset)
	}

	close(state.done)

	if promoted != nil {
		g.run(promoted)
	}
}

func (g *harvesterRunner) notifyObserver(state *sourceState, offset int64) {
	if g.observer == nil {
		return
	}
	g.observer.HarvesterClosed(HarvesterStatus{ID: state.srcID, Size: offset})
}

// cursorOffset returns the offset cursor holds in the registry, which is how much
// of its source has been ingested. It is the offset to report to the observer
// when a source has no session to ask (see notifyObserver).
func cursorOffset(log *logp.Logger, cursor Cursor) (int64, bool) {
	// The cursor struct used by Filestream, defined in
	// filebeat/input/filestream/input.go.
	st := struct {
		Offset int64 `json:"offset" struct:"offset"`
	}{}
	if err := cursor.Unpack(&st); err != nil {
		// Unpack should never fail: either the cursor structure had a breaking
		// change or the registry is corrupted. Either way it is better not to
		// notify the observer than to report a bogus offset.
		log.Errorf("cannot unpack cursor of a harvester that failed to open: %s", err)
		return 0, false
	}

	return st.Offset, true
}

// Continue starts a new harvester carrying over the state of a previous source.
func (g *harvesterRunner) Continue(ctx inputv2.Context, previous, next Source) {
	g.spawn(func() {
		prevID := g.identifier.ID(previous)
		nextID := g.identifier.ID(next)

		previousResource, err := lock(ctx, g.store, prevID)
		if err != nil {
			ctx.Logger.Errorf("Continue: cannot lock previous resource %s: %v", prevID, err)
			return
		}
		_ = g.store.remove(prevID)

		nextResource, err := lock(ctx, g.store, nextID)
		if err != nil {
			releaseResource(previousResource)
			ctx.Logger.Errorf("Continue: cannot lock next resource %s: %v", nextID, err)
			return
		}
		g.store.UpdateTTL(nextResource, g.cleanTimeout)
		previousResource.copyInto(nextResource)
		releaseResource(previousResource)
		releaseResource(nextResource)

		g.enqueue(ctx, next)
	})
}

// Migrate re-keys a running (or pending) source from oldID to next's identity
// without stopping it, so a later Start(next) finds it already registered and
// no-ops instead of spawning a duplicate. The registry re-key (updateStore) and
// the in-memory re-key happen in the same critical section: a Start racing with
// Migrate either lands before it (Migrate then refuses the now-occupied target)
// or after it (Start sees the migrated registration and no-ops), never both
// spawning a harvester for the same source. It is also safe to call when
// nothing is registered under oldID (or the registration is already tearing
// down): only the store is updated then. An open session is told its new
// source.
func (g *harvesterRunner) Migrate(oldID string, next Source, updateStore func(newID string) error) error {
	newID := g.identifier.ID(next)

	g.mu.Lock()
	defer g.mu.Unlock()

	if _, exists := g.states[newID]; exists {
		// Target occupied — don't clobber an existing registration, and leave
		// the store alone.
		return fmt.Errorf("a harvester is already registered for %q", newID)
	}

	if err := updateStore(newID); err != nil {
		return err
	}

	state := g.states[oldID]
	if state == nil || state.finished {
		// Nothing to re-key in memory: either no source is registered under
		// oldID, or it is already tearing down (finish deletes it under its
		// original key once torn down).
		return nil
	}

	delete(g.states, oldID)
	state.srcID = newID
	state.src = next
	g.states[newID] = state
	if state.session != nil {
		state.session.TrackSource(next)
	}
	return nil
}

// publishSession makes the open session visible to Migrate.
func (g *harvesterRunner) publishSession(state *sourceState, session HarvesterSession) {
	g.mu.Lock()
	defer g.mu.Unlock()

	state.session = session
	session.TrackSource(state.src)
}

// StopHarvesters tears down this input's harvesters and drops its reference to
// the shared engine, whose waker stops once the last input has left. Inputs
// registered with the same engine are untouched and keep running. With
// read_until_eof enabled it first drains every source to EOF (bounded by the
// configured Timeout) so data is not left unread on shutdown.
func (g *harvesterRunner) StopHarvesters() error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil
	}
	defer g.releaseEngine()

	if g.readUntilEOF.Enabled {
		return g.drainAndStop() // holds and releases g.mu
	}
	return g.stopNow() // holds and releases g.mu
}

// stopNow cancels every source of this input and tears them down without
// draining. The caller holds g.mu; stopNow releases it.
func (g *harvesterRunner) stopNow() error {
	g.closed = true
	for _, state := range g.states {
		if state != nil {
			g.setStatus(state, statusClosing)
			if state.cancel != nil {
				state.cancel()
			}
		}
	}
	g.mu.Unlock()

	g.signalWaker()
	if err := g.waitBounded(g.stuckGrace); err != nil {
		g.ctx.Logger.Errorf("%v; a stuck harvester will keep running in the background", err)
		return err
	}
	g.finishRemaining()
	return nil
}

// drainAndStop implements the read_until_eof shutdown: it lets in-flight readers
// finish and spawns drain readers for idle sources so every source is read to
// EOF before teardown, instead of cancelling mid-read. A Timeout bounds the
// drain so a stuck read or blocked output cannot hang shutdown. The caller holds
// g.mu; drainAndStop releases it.
func (g *harvesterRunner) drainAndStop() error {
	g.closed = true
	g.draining = true
	// Running sources are already draining themselves; spawn a reader for the rest
	// so they read any remaining data to EOF. Sources the waker is currently
	// polling are handled by that poll (pollParked re-spawns a reader on resume).
	toDrain := make([]*sourceState, 0, len(g.states))
	for _, state := range g.states {
		// Queued sources were never opened; shutdown should not open new files to
		// drain them. finishRemaining tears them down.
		if state != nil && state.status != statusRunning && state.status != statusPolling && state.status != statusWaiting {
			toDrain = append(toDrain, state)
		}
	}
	g.mu.Unlock()

	g.ctx.Logger.Debugf(
		"input closing, read_until_eof enabled, waiting EOF or %s timeout, whichever happens first",
		g.readUntilEOF.Timeout)

	// Drop this runner's parked sources from the shared heap now rather than at
	// the scheduler's next deadline.
	g.signalWaker()
	for _, state := range toDrain {
		g.run(state) // draining: read to EOF, then finish (not park)
	}

	// Let the readers drain to EOF on their own, bounded by the configured
	// Timeout. If they all finish in time the drain completed cleanly.
	reachedEOF := true
	if err := g.waitBounded(g.readUntilEOF.Timeout); err != nil {
		// The drain deadline elapsed: cancel every source to unblock a stuck read
		// or a blocked output, then allow a fixed grace for those goroutines to
		// unwind before giving up on any that stay stuck.
		reachedEOF = false
		g.cancelAll()
		if err := g.waitBounded(g.stuckGrace); err != nil {
			g.ctx.Logger.Errorf("%v; a stuck harvester will keep running in the background", err)
			return err
		}
	}
	g.finishRemaining()

	if reachedEOF {
		g.ctx.Logger.Debug("read_until_eof enabled, EOF reached. closing input")
	} else {
		g.ctx.Logger.Infof(
			"read_until_eof enabled, %s timeout reached. closing input",
			g.readUntilEOF.Timeout)
	}
	return nil
}

// cancelAll cancels every registered source so an in-flight read or a blocked
// publish unblocks and the reader goroutine can tear the source down.
func (g *harvesterRunner) cancelAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, state := range g.states {
		if state != nil && state.cancel != nil {
			state.cancel()
		}
	}
}

// waitBounded waits for every goroutine this runner spawned (its readers and
// polls) to finish, giving up after timeout instead of blocking forever. The
// waker is not among them: it belongs to the shared engine and outlives this
// input.
func (g *harvesterRunner) waitBounded(timeout time.Duration) error {
	done := make(chan struct{})
	go func() {
		g.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("harvester group stop timed out after %s waiting for harvesters to finish", timeout)
	}
}

// finishRemaining tears down any sources still registered once this runner's
// readers and polls have stopped: parked sources nothing drained, and sources
// the waker dropped because the runner is closed.
func (g *harvesterRunner) finishRemaining() {
	g.mu.Lock()
	remaining := make([]*sourceState, 0, len(g.states))
	for _, state := range g.states {
		if state != nil {
			remaining = append(remaining, state)
		}
	}
	g.mu.Unlock()
	for _, state := range remaining {
		g.finish(state)
	}
}

// spawnUnlocked adds fn to g.wg and launches it on a new goroutine; returns
// false if the runner is closed. Caller holds g.mu.
func (g *harvesterRunner) spawnUnlocked(fn func()) bool {
	if g.closed {
		return false
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		fn()
	}()
	return true
}

// spawn runs fn on a new goroutine tracked on g.wg, unless the runner is
// already closed, in which case it does nothing and returns false.
func (g *harvesterRunner) spawn(fn func()) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.spawnUnlocked(fn)
}

func (g *harvesterRunner) signalWaker() { g.engine.signalWaker() }

// growBackoff returns the next backoff for a still-idle parked source: init on
// the first (or a reset) call, doubling on every subsequent call up to max.
func growBackoff(cur, init, max time.Duration) time.Duration {
	if cur <= 0 {
		return init
	}
	return min(cur*2, max)
}
