// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/elastic/beats/v7/libbeat/beat"
)

// jobPipeline is the pipeline a job's component connects its clients to and
// publishes through. It wraps the host's pipeline to count, across every
// client the component connects, the events published, dropped by processors
// and acknowledged, so that the job can wait until everything it published
// was acknowledged. It also closes the component's clients when the job is
// cancelled.
//
// Counts come from each client's EventListener, which the pipeline wraps
// around the component's own. An acknowledgement is counted only once the
// component's listener has handled it: input-cursor writes the cursor of the
// acknowledged events there, so "every event acknowledged" also means "the
// cursor written".
//
// A client connected with publish mode DropIfFull is not supported: the
// pipeline reports an event it drops for a full queue as published, and
// never acknowledges it.
type jobPipeline struct {
	host beat.PipelineConnector

	mu      sync.Mutex
	closed  bool // the job was cancelled: clients are closed as they connect
	clients map[*jobClient]struct{}
	count   eventCounts
	// changed is signalled when events are acknowledged, for waitAcked.
	changed chan struct{}
}

type eventCounts struct {
	published, dropped, acked int64
}

func newJobPipeline(host beat.PipelineConnector) *jobPipeline {
	return &jobPipeline{
		host:    host,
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
		c.closeAsync()
	}
	return c, nil
}

// Disconnect does nothing: the host owns the pipeline. It is part of
// beat.Pipeline.
func (p *jobPipeline) Disconnect(context.Context) error { return nil }

// closeClients closes every client the component has open, and every client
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
		c.closeAsync()
	}
}

// waitAcked waits until every published event was acknowledged, or until ctx
// ends. It is the checkpoint barrier.
func (p *jobPipeline) waitAcked(ctx context.Context) error {
	for {
		c := p.counts()
		if c.acked >= c.published {
			return nil
		}
		select {
		case <-p.changed:
		case <-ctx.Done():
			c = p.counts()
			if c.acked >= c.published {
				return nil
			}
			return fmt.Errorf("drain timed out with %d of %d published events not acknowledged", c.published-c.acked, c.published)
		}
	}
}

func (p *jobPipeline) counts() eventCounts {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.count
}

func (p *jobPipeline) forget(c *jobClient) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.clients, c)
}

// jobClient is a client of the host's pipeline that stops publishing
// when its job is cancelled.
type jobClient struct {
	p      *jobPipeline
	inner  beat.Client
	closed atomic.Bool

	closeOnce sync.Once
	closeErr  error
}

func (c *jobClient) Publish(e beat.Event) {
	if c.closed.Load() {
		return
	}
	c.inner.Publish(e)
}

func (c *jobClient) PublishAll(events []beat.Event) {
	if c.closed.Load() {
		return
	}
	c.inner.PublishAll(events)
}

// Close closes the client. Events published before Close are still
// acknowledged.
func (c *jobClient) Close() error {
	c.closed.Store(true)
	c.closeOnce.Do(func() {
		c.p.forget(c)
		c.closeErr = c.inner.Close()
	})
	return c.closeErr
}

// closeAsync stops the client accepting events at once, and closes the
// pipeline's client without waiting: a libbeat pipeline client's Close waits
// for a Publish blocked on a full queue to return.
func (c *jobClient) closeAsync() {
	c.closed.Store(true)
	go func() { _ = c.Close() }()
}

// countingListener counts a client's events for its job pipeline and passes
// them on to the component's own listener.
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
	// The component's listener first: an acknowledgement counts once the
	// component has handled it.
	if l.next != nil {
		l.next.ACKEvents(n)
	}
	l.p.mu.Lock()
	l.p.count.acked += int64(n)
	l.p.mu.Unlock()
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
