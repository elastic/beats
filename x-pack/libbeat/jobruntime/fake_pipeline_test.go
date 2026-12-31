// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"context"
	"sync"

	"github.com/elastic/beats/v7/libbeat/beat"
)

// fakePipeline stands in for a host's pipeline. Its clients call their
// EventListener as a libbeat pipeline client does: AddEvent for every event,
// with published false for an event whose "drop" field is set, as if a
// processor dropped it. Published events wait in an output queue until the
// test acknowledges them with ack, in order. Publish blocks while the client
// has queueSize events waiting. As with a libbeat pipeline client, Close waits
// for a Publish in progress to return and does not release it. With autoAck,
// every event is acknowledged as soon as it is queued. With contextPublisher,
// clients implement beat.ContextPublisher: PublishContext publishes like
// Publish and returns contextErr.
type fakePipeline struct {
	queueSize        int // zero: unbounded
	autoAck          bool
	contextPublisher bool
	contextErr       error

	mu      sync.Mutex
	cond    *sync.Cond
	pending []*fakeClient // the client of each queued event, in order
	clients []*fakeClient
}

func newFakePipeline() *fakePipeline {
	p := &fakePipeline{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *fakePipeline) Connect() (beat.Client, error) { return p.ConnectWith(beat.ClientConfig{}) }

func (p *fakePipeline) ConnectWith(cfg beat.ClientConfig) (beat.Client, error) {
	c := &fakeClient{p: p, listener: cfg.EventListener}
	p.mu.Lock()
	p.clients = append(p.clients, c)
	p.mu.Unlock()
	if p.contextPublisher {
		return &fakeContextClient{c}, nil
	}
	return c, nil
}

type fakeContextClient struct{ *fakeClient }

func (c *fakeContextClient) PublishContext(_ context.Context, e beat.Event) error {
	c.Publish(e)
	return c.p.contextErr
}

func (p *fakePipeline) Disconnect(context.Context) error { return nil }

// ack acknowledges up to n queued events, oldest first, and returns how many
// it acknowledged.
func (p *fakePipeline) ack(n int) int {
	p.mu.Lock()
	n = min(n, len(p.pending))
	acked := p.pending[:n]
	p.pending = p.pending[n:]
	for _, c := range acked {
		c.queued--
	}
	p.cond.Broadcast()
	p.mu.Unlock()
	for _, c := range acked {
		// One at a time, as an output with batches of one would.
		c.listener.ACKEvents(1)
	}
	return n
}

func (p *fakePipeline) allClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.clients {
		if !c.closed {
			return false
		}
	}
	return true
}

type fakeClient struct {
	p        *fakePipeline
	listener beat.EventListener
	// publishing is held by a Publish in progress, and taken by Close.
	publishing sync.Mutex
	queued     int  // guarded by p.mu
	closed     bool // guarded by p.mu
}

func (c *fakeClient) Publish(e beat.Event) {
	c.publishing.Lock()
	defer c.publishing.Unlock()
	if drop, _ := e.Fields["drop"].(bool); drop {
		c.listener.AddEvent(e, false)
		return
	}
	p := c.p
	p.mu.Lock()
	if c.closed {
		p.mu.Unlock()
		return
	}
	for p.queueSize > 0 && c.queued >= p.queueSize {
		p.cond.Wait()
	}
	c.listener.AddEvent(e, true)
	c.queued++
	p.pending = append(p.pending, c)
	p.mu.Unlock()
	if p.autoAck {
		p.ack(1)
	}
}

func (c *fakeClient) PublishAll(events []beat.Event) {
	for _, e := range events {
		c.Publish(e)
	}
}

func (c *fakeClient) Close() error {
	c.publishing.Lock()
	defer c.publishing.Unlock()
	c.p.mu.Lock()
	c.closed = true
	c.p.mu.Unlock()
	c.listener.ClientClosed()
	return nil
}
