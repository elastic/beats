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

// barrier is the pipeline a job's component publishes through. It wraps the
// host's pipeline to count, across every client the component connects, the
// events published, dropped by processors and acknowledged, so that the job
// can wait until everything it published was acknowledged. It also closes
// the component's clients when the job is cancelled.
//
// Counts come from each client's EventListener, which the barrier wraps
// around the component's own. An acknowledgement is counted only once the
// component's listener has handled it: input-cursor writes the cursor of the
// acknowledged events there, so "every event acknowledged" also means "the
// cursor written".
//
// A client connected with publish mode DropIfFull is not supported: the
// pipeline reports an event it drops for a full queue as published, and
// never acknowledges it.
type barrier struct {
	pipeline beat.PipelineConnector

	mu      sync.Mutex
	closed  bool // the job was cancelled: clients are closed as they connect
	clients map[*barrierClient]struct{}
	count   eventCounts
	// changed is signalled when events are acknowledged, for waitAcked.
	changed chan struct{}
}

type eventCounts struct {
	published, dropped, acked int64
}

func newBarrier(pipeline beat.PipelineConnector) *barrier {
	return &barrier{
		pipeline: pipeline,
		clients:  map[*barrierClient]struct{}{},
		changed:  make(chan struct{}, 1),
	}
}

func (b *barrier) Connect() (beat.Client, error) {
	return b.ConnectWith(beat.ClientConfig{})
}

func (b *barrier) ConnectWith(cfg beat.ClientConfig) (beat.Client, error) {
	cfg.EventListener = &countingListener{b: b, next: cfg.EventListener}
	inner, err := b.pipeline.ConnectWith(cfg)
	if err != nil {
		return nil, err
	}
	c := &barrierClient{b: b, inner: inner}

	b.mu.Lock()
	closed := b.closed
	if !closed {
		b.clients[c] = struct{}{}
	}
	b.mu.Unlock()
	if closed {
		// Connected after the job was cancelled: the client accepts
		// nothing, as it would had it connected before.
		c.closeAsync()
	}
	return c, nil
}

// Disconnect does nothing: the host owns the pipeline. It is part of
// beat.Pipeline.
func (b *barrier) Disconnect(context.Context) error { return nil }

// closeClients closes every client the component has open, and every client
// it connects from now on. A closed client drops what is published to it.
func (b *barrier) closeClients() {
	b.mu.Lock()
	b.closed = true
	clients := make([]*barrierClient, 0, len(b.clients))
	for c := range b.clients {
		clients = append(clients, c)
	}
	b.mu.Unlock()
	for _, c := range clients {
		c.closeAsync()
	}
}

// waitAcked waits until every published event was acknowledged, or until ctx
// ends. It is the checkpoint barrier.
func (b *barrier) waitAcked(ctx context.Context) error {
	for {
		c := b.counts()
		if c.acked >= c.published {
			return nil
		}
		select {
		case <-b.changed:
		case <-ctx.Done():
			c = b.counts()
			if c.acked >= c.published {
				return nil
			}
			return fmt.Errorf("drain timed out with %d of %d published events not acknowledged", c.published-c.acked, c.published)
		}
	}
}

func (b *barrier) counts() eventCounts {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.count
}

func (b *barrier) forget(c *barrierClient) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.clients, c)
}

// barrierClient is a client of the host's pipeline that stops publishing
// when its job is cancelled.
type barrierClient struct {
	b      *barrier
	inner  beat.Client
	closed atomic.Bool

	closeOnce sync.Once
	closeErr  error
}

func (c *barrierClient) Publish(e beat.Event) {
	if c.closed.Load() {
		return
	}
	c.inner.Publish(e)
}

func (c *barrierClient) PublishAll(events []beat.Event) {
	if c.closed.Load() {
		return
	}
	c.inner.PublishAll(events)
}

// Close closes the client. Events published before Close are still
// acknowledged.
func (c *barrierClient) Close() error {
	c.closed.Store(true)
	c.closeOnce.Do(func() {
		c.b.forget(c)
		c.closeErr = c.inner.Close()
	})
	return c.closeErr
}

// closeAsync stops the client accepting events at once, and closes the
// pipeline's client without waiting: a libbeat pipeline client's Close waits
// for a Publish blocked on a full queue to return.
func (c *barrierClient) closeAsync() {
	c.closed.Store(true)
	go func() { _ = c.Close() }()
}

// countingListener counts a client's events for its barrier and passes them
// on to the component's own listener.
type countingListener struct {
	b    *barrier
	next beat.EventListener
}

func (l *countingListener) AddEvent(e beat.Event, published bool) {
	l.b.mu.Lock()
	if published {
		l.b.count.published++
	} else {
		l.b.count.dropped++
	}
	l.b.mu.Unlock()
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
	l.b.mu.Lock()
	l.b.count.acked += int64(n)
	l.b.mu.Unlock()
	select {
	case l.b.changed <- struct{}{}:
	default:
	}
}

func (l *countingListener) ClientClosed() {
	if l.next != nil {
		l.next.ClientClosed()
	}
}
