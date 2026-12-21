// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"context"
	"sync"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/pkg/logp"
)

// jobPipeline is the pipeline a job's input connects its clients to and
// publishes through. It wraps the host's pipeline to count, across every
// client the input connects, the events published, dropped by processors
// and acknowledged, so that the job can wait until everything it published
// was acknowledged. It also closes the input's clients when the job is
// cancelled.
//
// Counts come from each client's EventListener, which the pipeline wraps
// around the input's own. An acknowledgement is counted only once the
// input's listener has handled it: input-cursor writes the cursor of the
// acknowledged events there, so "every event acknowledged" also means "the
// cursor written".
//
// A client connected with publish mode DropIfFull is not supported: the
// pipeline reports an event it drops for a full queue as published, and
// never acknowledges it.
type jobPipeline struct {
	host beat.PipelineConnector
	log  *logp.Logger

	mu      sync.Mutex
	closed  bool // the job was cancelled: clients are closed as they connect
	ended   bool // the job has ended: acknowledgements from now on are late
	clients map[*jobClient]struct{}
	count   eventCounts
	// changed is signalled when events are acknowledged, for waitAcked.
	changed chan struct{}
}

type eventCounts struct {
	published, dropped, acked int64
}

func newJobPipeline(host beat.PipelineConnector, log *logp.Logger) *jobPipeline {
	return &jobPipeline{
		host:    host,
		log:     log,
		clients: map[*jobClient]struct{}{},
		changed: make(chan struct{}, 1),
	}
}

func (p *jobPipeline) Connect() (beat.Client, error) {
	return p.ConnectWith(beat.ClientConfig{})
}

func (p *jobPipeline) ConnectWith(cfg beat.ClientConfig) (beat.Client, error) {
	cfg.EventListener = &countingListener{p: p, next: cfg.EventListener}
	inner, err := p.host.ConnectWith(cfg)
	if err != nil {
		return nil, err
	}
	c := &jobClient{p: p, inner: inner}

	p.mu.Lock()
	closed := p.closed
	if !closed {
		p.clients[c] = struct{}{}
	}
	p.mu.Unlock()
	if closed {
		// Connected after the job was cancelled: the client accepts
		// nothing, as it would had it connected before.
		_ = c.stop()
	}
	return c, nil
}

// Disconnect does nothing: the host owns the pipeline. It is part of
// beat.Pipeline.
func (p *jobPipeline) Disconnect(context.Context) error { return nil }

// closeClients closes every client the input has open, and every client
// it connects from now on. A closed client drops what is published to it.
func (p *jobPipeline) closeClients() {
	p.mu.Lock()
	p.closed = true
	clients := make([]*jobClient, 0, len(p.clients))
	for c := range p.clients {
		clients = append(clients, c)
	}
	p.mu.Unlock()
	for _, c := range clients {
		_ = c.stop()
	}
}

// waitAcked waits until every published event was acknowledged, or until ctx
// ends. It is the checkpoint barrier.
func (p *jobPipeline) waitAcked(ctx context.Context) {
	for {
		p.mu.Lock()
		c := p.count
		p.mu.Unlock()
		if c.acked >= c.published {
			return
		}
		select {
		case <-p.changed:
		case <-ctx.Done():
			return
		}
	}
}

// end marks the job ended and returns its final counts. An event acknowledged
// from now on is counted in neither: it is logged as acknowledged after the
// job ended.
func (p *jobPipeline) end() eventCounts {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.ended = true
	return p.count
}

func (p *jobPipeline) forget(c *jobClient) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.clients, c)
}

// jobClient is a client of the host's pipeline that stops publishing when
// its job is cancelled.
//
// A libbeat pipeline client's Close waits for a Publish in progress, and does
// not release one blocked on a full queue. So jobClient never closes the
// host's client while a Publish is in progress: stop stops it accepting
// events and closes the host's client at once if nothing is publishing, or
// else the last Publish in progress closes it as it returns. A Publish that
// never returns leaves only its own goroutine behind, and the host's client
// open.
type jobClient struct {
	p     *jobPipeline
	inner beat.Client

	mu         sync.Mutex
	publishing int  // Publish and PublishAll calls in progress
	stopped    bool // accepts no more events
	closed     bool // the host's client is closed, or being closed
}

func (c *jobClient) Publish(e beat.Event) {
	if !c.begin() {
		return
	}
	defer c.end()
	c.inner.Publish(e)
}

func (c *jobClient) PublishAll(events []beat.Event) {
	if !c.begin() {
		return
	}
	defer c.end()
	c.inner.PublishAll(events)
}

// Close closes the client. Events published before Close are still
// acknowledged. It returns the error of closing the host's client, or nil if
// a Publish in progress on another goroutine closes it.
func (c *jobClient) Close() error {
	return c.stop()
}

// begin reports whether the client accepts an event, and if so counts a
// Publish in progress.
func (c *jobClient) begin() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return false
	}
	c.publishing++
	return true
}

// end ends a Publish, and closes the host's client if the client was stopped
// meanwhile and this was the last Publish in progress.
func (c *jobClient) end() {
	c.mu.Lock()
	c.publishing--
	closeNow := c.stopped && c.publishing == 0 && !c.closed
	c.closed = c.closed || closeNow
	c.mu.Unlock()
	if closeNow {
		_ = c.closeInner()
	}
}

// stop stops the client accepting events, and closes the host's client if
// nothing is publishing. Otherwise the last Publish in progress closes it.
func (c *jobClient) stop() error {
	c.mu.Lock()
	c.stopped = true
	closeNow := c.publishing == 0 && !c.closed
	c.closed = c.closed || closeNow
	c.mu.Unlock()
	if !closeNow {
		return nil
	}
	return c.closeInner()
}

func (c *jobClient) closeInner() error {
	c.p.forget(c)
	return c.inner.Close()
}

// countingListener counts a client's events for its job pipeline and passes
// them on to the input's own listener.
type countingListener struct {
	p    *jobPipeline
	next beat.EventListener
}

func (l *countingListener) AddEvent(e beat.Event, published bool) {
	l.p.mu.Lock()
	if published {
		l.p.count.published++
	} else {
		l.p.count.dropped++
	}
	l.p.mu.Unlock()
	if l.next != nil {
		l.next.AddEvent(e, published)
	}
}

func (l *countingListener) ACKEvents(n int) {
	// The input's listener first: an acknowledgement counts once the
	// input has handled it.
	if l.next != nil {
		l.next.ACKEvents(n)
	}
	l.p.mu.Lock()
	late := l.p.ended
	if !late {
		l.p.count.acked += int64(n)
	}
	l.p.mu.Unlock()
	if late {
		// The job reported its events as not acknowledged: they were
		// delivered after all.
		l.p.log.Infof("Events acknowledged after the job ended: %d", n)
		return
	}
	select {
	case l.p.changed <- struct{}{}:
	default:
	}
}

func (l *countingListener) ClientClosed() {
	if l.next != nil {
		l.next.ClientClosed()
	}
}
