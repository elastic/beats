// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awss3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// sqsStopReturnTimeout bounds the call that makes a stopped message visible
// again. The input's stop waits for it, and if it fails the message only
// comes back after the visibility timeout, so a stop does not wait long.
const sqsStopReturnTimeout = 5 * time.Second

// sqsDiscoveryV2 implements the SQS receive loop and notification parsing for
// the V2 input. It delegates S3 object processing to objectProcessorV2.
type sqsDiscoveryV2 struct {
	sqs               sqsAPI
	s3Move            s3Mover
	queueURL          string
	visibilityTimeout time.Duration
	maxReceiveCount   int
	script            *script
	processor         *objectProcessorV2
	metrics           *inputMetrics
	log               *logp.Logger
	health            *sqsHealth
	warnOnce          sync.Once
	stopReturnTimeout time.Duration

	// inFlight counts the messages ProcessMessage handed out whose Done has
	// not finished.
	inFlight inFlightMessages
}

// sqsDiscoveryV2Config holds the parameters for creating V2 SQS discovery.
type sqsDiscoveryV2Config struct {
	SQS               sqsAPI
	S3Move            s3Mover
	QueueURL          string
	VisibilityTimeout time.Duration
	MaxReceiveCount   int
	Script            *script
	Processor         *objectProcessorV2
	Metrics           *inputMetrics
	Log               *logp.Logger
	Health            *sqsHealth
}

func newSQSDiscoveryV2(cfg sqsDiscoveryV2Config) *sqsDiscoveryV2 {
	return &sqsDiscoveryV2{
		sqs:               cfg.SQS,
		s3Move:            cfg.S3Move,
		queueURL:          cfg.QueueURL,
		visibilityTimeout: cfg.VisibilityTimeout,
		maxReceiveCount:   cfg.MaxReceiveCount,
		script:            cfg.Script,
		processor:         cfg.Processor,
		metrics:           cfg.Metrics,
		log:               cfg.Log,
		health:            cfg.Health,
		stopReturnTimeout: sqsStopReturnTimeout,
	}
}

// sqsResultV2 captures the outcome of processing a single SQS message.
type sqsResultV2 struct {
	disc         *sqsDiscoveryV2
	msg          *types.Message
	receiveCount int
	eventCount   int
	cancelKeep   context.CancelFunc
	waitKeep     func()
	err          error
	// stopped is set when processing failed because the input stopped: its
	// context ended. It is decided from the context, not from err, because
	// a network timeout while the input runs matches
	// context.DeadlineExceeded too, and must count as a failure.
	stopped    bool
	finalizers []func() error
}

// ProcessMessage parses an SQS message, processes each S3 object notification,
// and returns a result that must be finalized via Done() after all events are
// ACKed.
func (d *sqsDiscoveryV2) ProcessMessage(ctx context.Context, msg *types.Message, pub func(beat.Event)) sqsResultV2 {
	d.inFlight.add()
	log := d.log.With("message_id", *msg.MessageId, "message_receipt_time", time.Now().UTC())

	keepCtx, keepCancel := context.WithCancel(ctx)

	keepDone := make(chan struct{})
	go func() {
		defer close(keepDone)
		d.keepalive(keepCtx, log, msg)
	}()

	receiveCount := getSQSReceiveCount(msg.Attributes)
	if receiveCount == 1 {
		if s, found := msg.Attributes[sqsSentTimestampAttribute]; found {
			if millis, err := strconv.ParseInt(s, 10, 64); err == nil {
				d.metrics.sqsLagTime.Update(time.Since(time.UnixMilli(millis)).Nanoseconds())
			}
		}
	}

	eventCount := 0
	finalizers, procErr := d.processNotifications(ctx, log, *msg.Body, func(e beat.Event) {
		eventCount++
		pub(e)
	})

	return sqsResultV2{
		disc:         d,
		msg:          msg,
		receiveCount: receiveCount,
		eventCount:   eventCount,
		cancelKeep:   keepCancel,
		waitKeep:     func() { <-keepDone },
		err:          procErr,
		stopped:      procErr != nil && ctx.Err() != nil,
		finalizers:   finalizers,
	}
}

// Done finalizes the SQS message: stops keepalive, decides disposition
// (delete or return), and runs S3 finalizers on success.
func (r sqsResultV2) Done() {
	d := r.disc
	defer d.inFlight.done()
	r.cancelKeep()
	r.waitKeep()

	if r.err == nil {
		if err := d.sqs.DeleteMessage(context.Background(), r.msg); err != nil {
			d.log.Errorf("failed deleting SQS message (may be reprocessed): %v", err)
			d.health.SetDeleteFailed(err)
			return
		}
		d.metrics.sqsMessagesDeletedTotal.Inc()
		var finErr error
		for _, fin := range r.finalizers {
			if err := fin(); err != nil {
				d.log.Errorf("S3 finalization failed (manual cleanup required): %v", err)
				finErr = err
			}
		}
		if finErr != nil {
			d.health.SetFinalizeFailed(finErr)
		} else {
			d.health.ClearDisposition()
		}
		return
	}

	procErr := r.err
	if r.stopped {
		// The input stopped while processing the message. That says nothing
		// about the message, so a stop does not delete it, even at
		// max_receive_count. Make it visible again now rather than after the
		// visibility timeout, so the next receiver takes it over at once.
		//
		// SQS still raises ApproximateReceiveCount on every receive, so a
		// stopped attempt uses one up, here and in any redrive policy. A
		// message that keeps being stopped can reach the limit, and then one
		// real failure deletes it with no retry.
		ctx, cancel := context.WithTimeout(context.Background(), d.stopReturnTimeout)
		defer cancel()
		if err := d.sqs.ChangeMessageVisibility(ctx, r.msg, 0); err != nil {
			d.log.Warnw("Failed to return SQS message after the input stopped; it returns after the visibility timeout.", "error", err)
		}
		d.metrics.sqsMessagesReturnedTotal.Inc()
		return
	}
	if d.maxReceiveCount > 0 && r.receiveCount >= d.maxReceiveCount {
		procErr = nonRetryableErrorWrap(fmt.Errorf(
			"sqs ApproximateReceiveCount <%v> exceeds threshold %v: %w",
			r.receiveCount, d.maxReceiveCount, procErr))
	}

	if errors.Is(procErr, &nonRetryableError{}) {
		if err := d.sqs.DeleteMessage(context.Background(), r.msg); err != nil {
			d.log.Errorf("failed deleting non-retryable SQS message: %v", err)
			d.health.SetDeleteFailed(err)
			return
		}
		d.metrics.sqsMessagesDeletedTotal.Inc()
		d.log.Warnf("deleted non-retryable SQS message: %v", procErr)
		d.health.RecordPoisonPill(procErr)
		return
	}

	d.metrics.sqsMessagesReturnedTotal.Inc()
	d.log.Warnf("SQS message will return after visibility timeout: %v", procErr)
}

// WaitDone waits until every message ProcessMessage handed out is done: its
// events acknowledged, the message deleted or returned to the queue, and its
// S3 finalizers run. It returns ctx.Err() if ctx ends first.
func (d *sqsDiscoveryV2) WaitDone(ctx context.Context) error {
	return d.inFlight.wait(ctx)
}

// inFlightMessages counts the messages handed out for processing whose Done
// has not finished.
type inFlightMessages struct {
	mu sync.Mutex
	n  int
	// none is closed when n drops to zero. It is nil while nobody waits.
	none chan struct{}
}

func (m *inFlightMessages) add() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.n++
}

func (m *inFlightMessages) done() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.n--
	if m.n == 0 && m.none != nil {
		close(m.none)
		m.none = nil
	}
}

func (m *inFlightMessages) wait(ctx context.Context) error {
	m.mu.Lock()
	if m.n == 0 {
		m.mu.Unlock()
		return nil
	}
	if m.none == nil {
		m.none = make(chan struct{})
	}
	none := m.none
	m.mu.Unlock()
	select {
	case <-none:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// keepalive extends the SQS message visibility timeout periodically.
func (d *sqsDiscoveryV2) keepalive(ctx context.Context, log *logp.Logger, msg *types.Message) {
	t := time.NewTicker(d.visibilityTimeout / 2)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.metrics.sqsVisibilityTimeoutExtensionsTotal.Inc()
			if err := d.sqs.ChangeMessageVisibility(ctx, msg, d.visibilityTimeout); err != nil {
				log.Warnw("Failed to extend SQS visibility timeout.", "error", err)
				return
			}
		}
	}
}

// processNotifications parses the SQS body into S3 events and processes each.
func (d *sqsDiscoveryV2) processNotifications(ctx context.Context, log *logp.Logger, body string, pub func(beat.Event)) ([]func() error, error) {
	s3Events, err := d.getS3Notifications(body)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, &nonRetryableError{Err: err}
	}
	if len(s3Events) == 0 {
		return nil, nil
	}
	log.Debugf("SQS message contained %d S3 event notifications.", len(s3Events))

	var errs []error
	var finalizers []func() error
	for i, evt := range s3Events {
		n, procErr := d.processor.ProcessObject(ctx, log, evt, pub)
		if procErr != nil {
			procErr = fmt.Errorf(
				"failed processing S3 object %q in bucket %q (record %d of %d): %w",
				evt.S3.Object.Key, evt.S3.Bucket.Name, i+1, len(s3Events), procErr)
			// A stop says nothing about the input's health, whatever error
			// it surfaced as. Decide from the context, as for the message.
			if ctx.Err() == nil {
				d.health.SetProcessingError(procErr)
			}
			errs = append(errs, procErr)
			continue
		}
		if n > 0 {
			finalizers = append(finalizers, func() error {
				// Finalizers run after the events were ACKed and the
				// message deleted, which can be after the input stopped.
				// The backup must still happen then.
				return d.processor.Finalize(context.WithoutCancel(ctx), d.s3Move, evt)
			})
		}
	}
	return finalizers, errors.Join(errs...)
}

// getS3Notifications parses the SQS body into S3 event references.
// Notification format auto-detection order: custom script, S3 v2.2, SNS
// wrapper, EventBridge.
func (d *sqsDiscoveryV2) getS3Notifications(body string) ([]s3EventV2, error) {
	if d.script != nil {
		return d.script.run(body)
	}

	var events s3EventsV2
	if err := json.NewDecoder(strings.NewReader(body)).Decode(&events); err != nil {
		return nil, fmt.Errorf("failed to decode SQS body as S3 notification: %w", err)
	}

	if events.Event == "s3:TestEvent" {
		return nil, nil
	}

	if events.TopicArn != "" {
		var inner s3EventsV2
		if err := json.NewDecoder(strings.NewReader(events.Message)).Decode(&inner); err != nil {
			return nil, fmt.Errorf("failed to decode SNS-wrapped S3 notification: %w", err)
		}
		if inner.Event == "s3:TestEvent" {
			return nil, nil
		}
		events = inner
	}

	if events.Records == nil {
		var eb eventBridgeEvent
		if err := json.NewDecoder(strings.NewReader(body)).Decode(&eb); err == nil {
			convertEventBridge(&eb, &events)
		}
	}

	if events.Records == nil {
		return nil, errors.New("invalid S3 notification: missing Records field")
	}

	return d.filterRecords(events.Records)
}

// filterRecords retains only ObjectCreated events and unescapes keys.
func (d *sqsDiscoveryV2) filterRecords(records []s3EventV2) ([]s3EventV2, error) {
	out := make([]s3EventV2, 0, len(records))
	for _, rec := range records {
		if rec.EventSource != "aws:s3" || !strings.HasPrefix(rec.EventName, "ObjectCreated:") {
			d.warnOnce.Do(func() {
				d.log.Warnf("Received S3 notification for %q event type; only ObjectCreated:* events are processed.", rec.EventName)
			})
			continue
		}
		key, err := url.QueryUnescape(rec.S3.Object.Key)
		if err != nil {
			return nil, fmt.Errorf("url unescape failed for %q: %w", rec.S3.Object.Key, err)
		}
		rec.S3.Object.Key = key
		out = append(out, rec)
	}
	return out, nil
}

// ReceiveUntilIdle is one cycle of the SQS receive loop. It receives messages
// and hands each to handle until a receive comes back empty, when the queue
// looks idle, and returns Exhausted. After handing on the messages of a
// non-empty receive it checks budget, and returns More once it is spent: every
// message received so far is then with handle, so this is a safe point. A
// failed receive is reported through the input's status and logged, and ends
// the cycle with the error; the scheduler decides when to retry. When ctx
// ends it returns ctx.Err() and no outcome. ctx bounds receiving only: handle
// is not given it, so work handle starts outlives the cycle. handle runs on
// the caller's goroutine and may still be processing messages when the cycle
// returns.
func (d *sqsDiscoveryV2) ReceiveUntilIdle(ctx context.Context, budget schedule.Budget, maxMessages int, handle func(types.Message)) (schedule.Outcome, error) {
	if maxMessages <= 0 {
		return 0, fmt.Errorf("invalid SQS receive size %d", maxMessages)
	}
	for ctx.Err() == nil {
		msgs, err := d.sqs.ReceiveMessage(ctx, maxMessages)
		if ctxErr := ctx.Err(); ctxErr != nil {
			// Stopped during the receive: not a failed receive.
			return 0, ctxErr
		}
		if err != nil {
			reportSQSReceiveError(d.log, d.health, d.queueURL, err)
			return 0, fmt.Errorf("SQS receive from queue '%s' failed: %w", d.queueURL, err)
		}
		if len(msgs) == 0 {
			// The queue looks idle; the input is running.
			d.health.UpdateStatus(status.Running, "Input is running")
			return schedule.Exhausted, nil
		}
		reportSQSReceived(d.log, d.health, d.metrics, msgs)
		for _, msg := range msgs {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return 0, ctxErr
			}
			handle(msg)
		}
		if budget.Spent() {
			return schedule.More, nil
		}
	}
	return 0, ctx.Err()
}
