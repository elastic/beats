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

package beat

import (
	"context"
	"errors"
	"time"

	"github.com/elastic/beats/v7/pkg/mapstr"
)

// Pipeline is the entry point for publishing events in libbeat. A Beater
// connects to it to obtain Clients, which it uses to publish events; the
// Pipeline applies processing, batches the events into the queue, forwards them
// to the configured outputs, and tracks their acknowledgments.
//
// A Beater owns the lifecycle of what it connects: it must Close every Client
// it created and Disconnect the Pipeline as part of its own shutdown. See
// https://github.com/elastic/beats/issues/49794.
type Pipeline interface {
	// ConnectWith creates a new Client that publishes events to the Pipeline,
	// configured by the given ClientConfig (publish mode, processors,
	// acknowledgment callbacks, etc.). The caller owns the returned Client and
	// must Close it when finished.
	ConnectWith(ClientConfig) (Client, error)

	// Connect creates a new Client using the default configuration. It is
	// shorthand for ConnectWith(ClientConfig{}).
	Connect() (Client, error)

	// Disconnect tears the Pipeline down. The Beater is expected to Close the
	// clients it created before disconnecting (Close stops a client from
	// accepting new events and closes its queue producer immediately, but acks
	// for already-published events keep being delivered). Disconnect then waits
	// — bounded by the supplied context's deadline, or the Pipeline's configured
	// WaitClose if the context has none — for outstanding acknowledgments before
	// finalizing the clients and releasing resources.
	Disconnect(ctx context.Context) error
}

// PipelineConnector wraps the Pipeline interface
type PipelineConnector = Pipeline

// Client holds a connection to the beats publisher pipeline
type Client interface {
	// Publish the event
	Publish(Event)
	// PublishAll events specified in the Event array
	PublishAll([]Event)
	Close() error
}

// ErrClientClosed is returned by ContextPublisher.PublishContext when the
// event was not queued because the client or its queue is closed.
var ErrClientClosed = errors.New("beat: client closed")

// ErrRejected is wrapped by the error ContextPublisher.PublishContext returns
// when the open client's queue refused the event, so check for it with
// errors.Is. The error includes the queue's reason when it has one. A client
// with DropIfFull never returns it.
var ErrRejected = errors.New("beat: event rejected by queue")

// ContextPublisher is an optional interface of a Client whose blocking publish
// can be cancelled. Find it with a type assertion on a Client and fall back to
// Publish when it is absent. A wrapper around a Client must forward
// PublishContext to keep it.
type ContextPublisher interface {
	// PublishContext publishes e like Publish, but stops waiting for room in
	// the queue when ctx is done or the client is closed. It returns nil if
	// the event was queued or filtered out by processors, ctx.Err() if ctx
	// ended first, ErrClientClosed if the event was not queued because the
	// client or queue is closed (Close releases a PublishContext in flight),
	// or an error wrapping ErrRejected if the open client's queue refused the
	// event. An event that is not queued is reported to the ClientListener as
	// DroppedOnPublish; a filtered event is reported as Filtered, not dropped.
	// If ctx is already done, an event that fits without waiting may still be
	// queued, and PublishContext returns nil.
	//
	// With DropIfFull it never blocks and returns nil for any event the queue
	// refuses while the client is open, including one dropped because the
	// queue is full.
	//
	// With an EventListener, PublishContext calls AddEvent only after the
	// queue accepts the event, so a cancelled publish is never reported to the
	// listener. If the queue ACKs the event before then, AddEvent is called on
	// the queue's goroutine for ACKs, just before the ACK (see EventListener).
	PublishContext(ctx context.Context, e Event) error
}

// ClientConfig defines common configuration options one can pass to
// Pipeline.ConnectWith to control the clients behavior and provide ACK support.
type ClientConfig struct {
	PublishMode PublishMode

	Processing ProcessingConfig

	// WaitClose sets the maximum duration to wait on ACK, if client still has events
	// active non-acknowledged events in the publisher pipeline.
	// WaitClose is only effective if one of ACKCount, ACKEvents and ACKLastEvents
	// is configured.
	//
	// Note: as of the two-stage client shutdown (issue #50104), Client.Close no
	// longer blocks for WaitClose. Waiting for outstanding acknowledgments is now
	// performed by Pipeline.Disconnect, bounded by its context.
	WaitClose time.Duration

	// Callbacks for when events are added / acknowledged
	EventListener EventListener

	// ClientListener configures callbacks for monitoring pipeline clients
	ClientListener ClientListener
}

// EventListener can be registered with a Client when connecting to the pipeline.
// The EventListener will be informed when events are added or dropped by the processors,
// and when an event has been ACKed by the outputs.
//
// The listener's methods are called from different goroutines and must be
// safe for concurrent use. AddEvent normally runs on the goroutine that
// publishes. ACKEvents runs on the queue's goroutine for ACKs, one call at a
// time and in order. ClientClosed runs on the goroutine that disconnects the
// client.
//
// AddEvent for an event always comes before the ACK for it. For an event
// published with PublishContext, the queue may ACK the event before
// PublishContext has called AddEvent. AddEvent then runs on the queue's
// goroutine for ACKs, just before the ACKEvents call that covers the event.
//
// ACKEvents, and AddEvent when it runs on the queue's goroutine for ACKs,
// must not wait for the publishing goroutine: it may be waiting for room in
// the queue, which needs ACKs. For example, sending on a channel that only
// the publishing goroutine reads can deadlock. ACKEvents must also not take
// a mutex the input holds while it publishes. ACKEvents may call back into
// the client.
type EventListener interface {
	// AddEvent informs the listener that a new event has been sent to the client.
	// AddEvent is called after the processors have handled the event. If the
	// event has been dropped by the processor `published` will be set to false.
	// This allows the ACKer to do some bookkeeping for dropped events.
	AddEvent(event Event, published bool)

	// ACKEvents ack events from the output and pipeline queue are forwarded to ACKEvents.
	// The number of reported events only matches the known number of events downstream.
	// ACKers might need to keep track of dropped events by themselves.
	ACKEvents(n int)

	// ClientClosed informs the ACKer that the Client used to publish to the pipeline has been closed.
	// No new events should be published anymore. It comes after the ACKs for every event the
	// pipeline acknowledged before disconnecting the client. If the pipeline disconnects a client
	// with events still pending, for example on a shutdown timeout, their ACKs may still arrive
	// afterwards. The Close signal can be used to suppress any ACK event propagation if required.
	ClientClosed()
}

// ProcessingConfig provides additional event processing settings a client can
// pass to the publisher pipeline on Connect.
type ProcessingConfig struct {
	// EventMetadata configures additional fields/tags to be added to published events.
	EventMetadata mapstr.EventMetadata

	// Meta provides additional metadata to be added to the Meta field in the beat.Event
	// structure.
	Meta mapstr.M

	// Fields provides additional 'global' fields to be added to every event
	Fields mapstr.M

	// DynamicFields provides additional fields to be added to every event, supporting live updates
	DynamicFields *mapstr.Pointer

	// Processors passes additional processor to the client, to be executed before
	// the pipeline processors.
	Processor ProcessorList

	// KeepNull determines whether published events will keep null values or omit them.
	KeepNull bool

	// Disables the addition of host.name if it was enabled for the publisher.
	DisableHost bool

	// EventNormalization controls whether the event normalization processor
	// is applied to events. If nil the Beat's default behavior prevails.
	EventNormalization *bool

	// NormalizeInPlace lets event normalization reuse Event.Fields maps. Set it
	// only if the producer exclusively owns every reachable map and never
	// accesses them after Publish.
	NormalizeInPlace bool

	// Disables the addition of input.type
	DisableType bool

	// Private contains additional information to be passed to the processing
	// pipeline builder.
	Private any
}

// ClientListener provides access to internal client events.
type ClientListener interface {
	Closing() // Closing indicates the client is being shutdown next
	Closed()  // Closed indicates the client being fully shutdown

	NewEvent()              // event has arrived at the pipeline
	Filtered()              // event has been filtered by the pipeline
	Published()             // event has successfully entered the queue
	DroppedOnPublish(Event) // event has been dropped, while waiting for the queue
}

type ProcessorList interface {
	Processor
	Close() error
	All() []Processor
}

// Processor defines the minimal required interface for processor, that can be
// registered with the publisher pipeline.
type Processor interface {
	String() string // print full processor description
	Run(in *Event) (event *Event, err error)
}

// PublishMode enum sets some requirements on the client connection to the beats
// publisher pipeline
type PublishMode uint8

const (
	// DefaultGuarantees are up to the pipeline configuration itself.
	DefaultGuarantees PublishMode = iota

	// GuaranteedSend ensures events are retried until acknowledged by the output.
	// Normally guaranteed sending should be used with some client ACK-handling
	// to update state keeping track of the sending status.
	GuaranteedSend

	// DropIfFull drops an event to be sent if the pipeline is currently full.
	// This ensures a beats internals can continue processing if the pipeline has
	// filled up. Useful if an event stream must be processed to keep internal
	// state up-to-date.
	DropIfFull
)

type CombinedClientListener struct {
	A, B ClientListener
}

func (c *CombinedClientListener) Closing() {
	c.A.Closing()
	c.B.Closing()
}

func (c *CombinedClientListener) Closed() {
	c.A.Closed()
	c.B.Closed()
}

func (c *CombinedClientListener) NewEvent() {
	c.A.NewEvent()
	c.B.NewEvent()
}

func (c *CombinedClientListener) Filtered() {
	c.A.Filtered()
	c.B.Filtered()
}

func (c *CombinedClientListener) Published() {
	c.A.Published()
	c.B.Published()
}

func (c *CombinedClientListener) DroppedOnPublish(event Event) {
	c.A.DroppedOnPublish(event)
	c.B.DroppedOnPublish(event)
}
