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

// jobPipeline wraps the host's pipeline to count the events a job's input
// publishes, has dropped and has acknowledged, and closes the input's clients
// when the job is cancelled. An acknowledgement counts only after the input's
// own listener handled it, so for input-cursor "all acknowledged" also means
// "cursor written".
//
// Publish mode DropIfFull is not supported: the pipeline reports an event it
// drops for a full queue as published, and never acknowledges it.
//
// Every client gets an EventListener. A host client that can cancel a
// publish anyway, as a Beat receiver pipeline's can (and so the
// OTelPipeline's), is published to through PublishContext with a context
// that ends when the job closes its clients, so a cancelled job releases an
// input blocked publishing. On a host pipeline that cancels a
// PublishContext only for clients without a listener, as a Beat's own
// pipeline (memqueue) does, a job's publishes are never cancelled.
type jobPipeline struct {
	host beat.PipelineConnector
	log  *logp.Logger

	// closing ends when closeClients is called.
	closing       context.Context
	cancelClosing context.CancelFunc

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

var (
	_ beat.PipelineConnector = (*jobPipeline)(nil)
	_ beat.ContextPublisher  = (*jobClient)(nil)
)

func newJobPipeline(host beat.PipelineConnector, log *logp.Logger) *jobPipeline {
	p := &jobPipeline{
		host:    host,
		log:     log,
		clients: map[*jobClient]struct{}{},
		changed: make(chan struct{}, 1),
	}
	p.closing, p.cancelClosing = context.WithCancel(context.Background())
	return p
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
		// Connected after the job was cancelled: accept nothing.
		_ = c.stop()
	}
	return c, nil
}

// Disconnect does nothing: the host owns the pipeline. It is part of
// beat.Pipeline.
func (p *jobPipeline) Disconnect(context.Context) error { return nil }

// closeClients closes every client the input has open, and every client
// it connects from now on. A closed client drops what is published to it.
// A publish in progress is released first, if the host's client can be.
func (p *jobPipeline) closeClients() {
	p.cancelClosing()
	p.stopClients()
}

func (p *jobPipeline) stopClients() {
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

// waitAcked waits until every published event is acknowledged, or ctx ends.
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

// end marks the job ended and returns its final counts. Later
// acknowledgements are logged, not counted.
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

// jobClient stops publishing when its job is cancelled. A libbeat client's
// Close blocks while a Publish is in progress, so the host's client is closed
// only when no Publish is in progress: by stop, or else by the last Publish as
// it returns.
type jobClient struct {
	p     *jobPipeline
	inner beat.Client

	mu         sync.Mutex
	publishing int  // publish calls in progress
	stopped    bool // accepts no more events
	closed     bool // the host's client is closed, or being closed
}

func (c *jobClient) Publish(e beat.Event) {
	if !c.begin() {
		return
	}
	defer c.end()
	// Publish has no error to return: a publish the job released is dropped.
	_ = c.publish(c.p.closing, e)
}

func (c *jobClient) PublishAll(events []beat.Event) {
	if !c.begin() {
		return
	}
	defer c.end()
	if _, ok := c.inner.(beat.ContextPublisher); !ok {
		c.inner.PublishAll(events)
		return
	}
	for _, e := range events {
		if c.publish(c.p.closing, e) != nil {
			return
		}
	}
}

// PublishContext implements beat.ContextPublisher. It publishes like Publish
// if the host's client does not implement it.
func (c *jobClient) PublishContext(ctx context.Context, e beat.Event) error {
	if !c.begin() {
		return beat.ErrClientClosed
	}
	defer c.end()
	if _, ok := c.inner.(beat.ContextPublisher); !ok {
		c.inner.Publish(e)
		return nil
	}
	// Give up when ctx ends or the job closes its clients.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(c.p.closing, cancel)()
	return c.publish(ctx, e)
}

// publish publishes e through the host client's PublishContext, if it has
// one, so that ctx can release it.
func (c *jobClient) publish(ctx context.Context, e beat.Event) error {
	if cp, ok := c.inner.(beat.ContextPublisher); ok {
		return cp.PublishContext(ctx, e)
	}
	c.inner.Publish(e)
	return nil
}

// Close closes the client. Events published before Close are still
// acknowledged.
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
	// The input's listener first, so a counted ACK has been handled.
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
