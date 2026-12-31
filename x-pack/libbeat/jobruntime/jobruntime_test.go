// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jobruntime

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/acker"
	"github.com/elastic/beats/v7/libbeat/management/status"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/libbeat/schedule"
)

// The tests run in synctest bubbles: time is fake and advances only when
// every goroutine in the bubble is blocked, so budgets and timeouts are
// exact.

const (
	budget          = 10 * time.Second
	shutdownTimeout = 5 * time.Second
	interval        = time.Minute // the input's own interval; a job ignores it

	testID   = "test-input-id"
	testType = "test"
)

// testInput is a periodic input as a Beat runs it: it connects a client,
// hands its cycle to the scheduler it is given, and returns when the schedule
// ends. Its cycle publishes through publish.
type testInput struct {
	// listener is the input's own EventListener, if any.
	listener beat.EventListener
	// cycle is one pass of the input's work.
	cycle func(ctx context.Context, budget schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error)
}

// run is the adapter that runs it as a job.
func (c testInput) run() Input {
	return func(ctx context.Context, env Env) error {
		client, err := env.Pipeline.ConnectWith(beat.ClientConfig{EventListener: c.listener})
		if err != nil {
			return err
		}
		defer client.Close()
		env.Status.UpdateStatus(status.Running, "running")
		err = env.Scheduler.Run(ctx, interval, func(ctx context.Context, budget schedule.Budget) (schedule.Outcome, error) {
			return c.cycle(ctx, budget, client.Publish)
		})
		env.Status.UpdateStatus(status.Stopped, "stopped")
		if ctx.Err() != nil {
			// Stopping is not an error.
			return nil
		}
		return err
	}
}

// contextPublishInput is an input whose one cycle connects a client and runs
// publish with it.
func contextPublishInput(publish func(context.Context, beat.Client)) Input {
	return func(ctx context.Context, env Env) error {
		client, err := env.Pipeline.Connect()
		if err != nil {
			return err
		}
		defer client.Close()
		return env.Scheduler.Run(ctx, interval, func(ctx context.Context, _ schedule.Budget) (schedule.Outcome, error) {
			publish(ctx, client)
			return schedule.Exhausted, nil
		})
	}
}

func testLogger(t *testing.T) *logp.Logger {
	return logptest.NewTestingLogger(t, "")
}

func event(i int) beat.Event {
	return beat.Event{Timestamp: time.Now(), Fields: mapstr.M{"i": i}}
}

func dropped() beat.Event {
	return beat.Event{Timestamp: time.Now(), Fields: mapstr.M{"drop": true}}
}

// publishN is a cycle that publishes n events and is then exhausted.
func publishN(n int) func(context.Context, schedule.Budget, func(beat.Event)) (schedule.Outcome, error) {
	return func(_ context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
		for i := range n {
			publish(event(i))
		}
		return schedule.Exhausted, nil
	}
}

func TestRun(t *testing.T) {
	t.Run("an exhausted cycle whose events are all acknowledged is complete", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			p.autoAck = true
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget}, testInput{cycle: publishN(3)}.run())

			require.NoError(t, rep.Err)
			assert.Equal(t, schedule.Exhausted, rep.Outcome)
			assert.Equal(t, Succeeded, rep.Result)
			assert.EqualValues(t, 3, rep.Published)
			assert.EqualValues(t, 3, rep.Acked)
			assert.Zero(t, rep.Dropped)
			assert.True(t, p.allClosed())
		})
	})

	t.Run("a cycle stops at a safe point once the budget is spent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			p.autoAck = true
			const step = 3 * time.Second
			start := time.Now()
			var published int
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget}, testInput{
				cycle: func(_ context.Context, budget schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
					for !budget.Spent() {
						time.Sleep(step)
						publish(event(published))
						published++
					}
					return schedule.More, nil
				},
			}.run())

			require.NoError(t, rep.Err)
			assert.Equal(t, schedule.More, rep.Outcome)
			assert.Equal(t, 4, published, "the budget is spent after the fourth step")
			assert.EqualValues(t, 4, rep.Acked)
			assert.Equal(t, 4*step, time.Since(start))
		})
	})

	t.Run("the job waits until every published event is acknowledged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			const ackDelay = time.Second
			// The input's listener writes its cursor when events are
			// acknowledged, as input-cursor does.
			var cursor atomic.Int64
			listener := acker.EventPrivateReporter(func(_ int, private []any) {
				last, _ := private[len(private)-1].(int)
				cursor.Store(int64(last))
			})
			var returned time.Time
			go func() {
				// Acknowledge one event at a time, after the input
				// has returned.
				synctest.Wait()
				returned = time.Now()
				for range 3 {
					time.Sleep(ackDelay)
					p.ack(1)
				}
			}()
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget}, testInput{
				listener: listener,
				cycle: func(_ context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
					for i := range 3 {
						e := event(i)
						e.Private = i + 1
						publish(e)
					}
					return schedule.Exhausted, nil
				},
			}.run())

			require.NoError(t, rep.Err)
			assert.Equal(t, 3*ackDelay, time.Since(returned), "returns with the last acknowledgement")
			assert.EqualValues(t, 3, cursor.Load(), "the cursor of the last event is written before the job returns")
		})
	})

	t.Run("events dropped by processors are counted and not waited for", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			p.autoAck = true
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget}, testInput{
				cycle: func(_ context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
					publish(event(0))
					publish(dropped())
					publish(dropped())
					return schedule.Exhausted, nil
				},
			}.run())

			require.NoError(t, rep.Err)
			assert.EqualValues(t, 1, rep.Published)
			assert.EqualValues(t, 2, rep.Dropped)
			assert.EqualValues(t, 1, rep.Acked)
		})
	})

	t.Run("a drain that times out fails the job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			start := time.Now()
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget, ShutdownTimeout: shutdownTimeout}, testInput{cycle: publishN(3)}.run())

			require.ErrorContains(t, rep.Err, "drain timed out with 3 of 3 published events not acknowledged")
			assert.Equal(t, TimedOut, rep.Result)
			assert.Equal(t, schedule.Exhausted, rep.Outcome, "the cycle finished")
			assert.EqualValues(t, 3, rep.Published)
			assert.Zero(t, rep.Acked)
			assert.Equal(t, shutdownTimeout, time.Since(start), "the shutdown timeout starts when the input returns")
		})
	})

	t.Run("events acknowledged after the job ended are logged", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			log, logs := logptest.NewTestingLoggerWithObserver(t, "")
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: log, Pipeline: p, Budget: budget, ShutdownTimeout: shutdownTimeout}, testInput{cycle: publishN(3)}.run())
			require.ErrorContains(t, rep.Err, "drain timed out with 3 of 3 published events not acknowledged")
			assert.Equal(t, 1, logs.FilterMessage("3 of 3 published events were not acknowledged when the job ended.").Len())

			// The output delivers them after all.
			p.ack(3)
			assert.Equal(t, 3, logs.FilterMessage("Events acknowledged after the job ended: 1").Len())
			assert.Zero(t, rep.Acked, "the report is as the job ended")
		})
	})

	t.Run("the shutdown timeout starts when the budget is spent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline() // nothing is ever acknowledged
			const overrun = 3 * time.Second
			start := time.Now()
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget, ShutdownTimeout: shutdownTimeout}, testInput{
				cycle: func(_ context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
					// The batch in progress when the budget is spent
					// still finishes and publishes.
					time.Sleep(budget + overrun)
					publish(event(0))
					return schedule.More, nil
				},
			}.run())

			require.ErrorContains(t, rep.Err, "drain timed out with 1 of 1 published events not acknowledged")
			assert.Equal(t, TimedOut, rep.Result)
			assert.Equal(t, schedule.More, rep.Outcome)
			assert.EqualValues(t, 1, rep.Published)
			assert.Equal(t, budget+shutdownTimeout, time.Since(start), "the drain has what is left of the shutdown timeout")
		})
	})

	t.Run("a cycle that does not stop within the shutdown timeout is cancelled and abandoned", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			p.autoAck = true
			start := time.Now()
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget, ShutdownTimeout: shutdownTimeout}, testInput{
				cycle: func(ctx context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
					publish(event(0))
					<-ctx.Done()
					// Whatever a cycle returns after its context ended,
					// it did not finish.
					return schedule.Exhausted, nil
				},
			}.run())

			require.EqualError(t, rep.Err, "the input did not stop within the 5s shutdown timeout")
			assert.Equal(t, TimedOut, rep.Result)
			assert.Zero(t, rep.Outcome)
			assert.EqualValues(t, 1, rep.Acked)
			assert.Equal(t, budget+shutdownTimeout, time.Since(start))
			synctest.Wait() // the abandoned input returns, as it was cancelled
		})
	})

	t.Run("a job cancelled from outside drains what was published", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			ctx, cancel := context.WithCancel(t.Context())
			rep := Run(ctx, Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget, ShutdownTimeout: shutdownTimeout}, testInput{
				cycle: func(ctx context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
					publish(event(0))
					publish(event(1))
					cancel()
					synctest.Wait()   // until the cancellation closed the clients
					publish(event(2)) // dropped
					go func() {
						time.Sleep(time.Second)
						p.ack(2)
					}()
					<-ctx.Done()
					return schedule.Exhausted, nil
				},
			}.run())

			require.ErrorIs(t, rep.Err, context.Canceled)
			require.ErrorContains(t, rep.Err, "the job was cancelled")
			assert.Equal(t, Cancelled, rep.Result)
			assert.EqualValues(t, 2, rep.Published)
			assert.EqualValues(t, 2, rep.Acked)
		})
	})

	t.Run("a client blocked in a publish is closed when the publish returns", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			p.queueSize = 2 // and nothing is acknowledged until the test does
			start := time.Now()
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget, ShutdownTimeout: shutdownTimeout}, testInput{
				cycle: func(ctx context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
					for i := 0; ctx.Err() == nil; i++ {
						publish(event(i))
					}
					return schedule.Exhausted, nil
				},
			}.run())

			assert.Equal(t, TimedOut, rep.Result)
			require.ErrorContains(t, rep.Err, "the input did not stop within the 5s shutdown timeout")
			require.ErrorContains(t, rep.Err, "drain timed out with 2 of 2 published events not acknowledged")
			assert.Equal(t, budget+shutdownTimeout, time.Since(start))

			// A pipeline client's Close would wait for the blocked
			// publish, so the job leaves the client open and starts
			// nothing to close it.
			synctest.Wait()
			assert.False(t, p.allClosed())

			// Once the queue has room, the publish returns and closes
			// the client, and the cancelled input returns.
			p.ack(2)
			synctest.Wait()
			assert.True(t, p.allClosed())
		})
	})

	t.Run("an input that does not return after the cancellation is abandoned", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			release := make(chan struct{})
			start := time.Now()
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget, ShutdownTimeout: shutdownTimeout}, testInput{
				cycle: func(context.Context, schedule.Budget, func(beat.Event)) (schedule.Outcome, error) {
					<-release // ignores its context
					return schedule.Exhausted, nil
				},
			}.run())

			require.ErrorContains(t, rep.Err, "the input did not stop within the 5s shutdown timeout")
			assert.Equal(t, TimedOut, rep.Result)
			assert.Equal(t, budget+shutdownTimeout, time.Since(start))
			close(release)
			synctest.Wait() // the abandoned input returns before the test ends
		})
	})

	t.Run("a client connected after the cancellation accepts nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			p.autoAck = true
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			rep := Run(ctx, Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget}, func(_ context.Context, env Env) error {
				synctest.Wait() // until the cancellation closed the clients
				client, err := env.Pipeline.Connect()
				require.NoError(t, err)
				client.Publish(event(0))
				return client.Close()
			})
			require.ErrorIs(t, rep.Err, context.Canceled)
			assert.Equal(t, Cancelled, rep.Result)
			assert.Zero(t, rep.Published)
		})
	})

	t.Run("a cancellation after the cycle finished cancels the job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			p.autoAck = true
			ctx, cancel := context.WithCancel(t.Context())
			rep := Run(ctx, Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget}, func(ctx context.Context, env Env) error {
				if err := env.Scheduler.Run(ctx, interval, func(context.Context, schedule.Budget) (schedule.Outcome, error) {
					return schedule.Exhausted, nil
				}); err != nil {
					return err
				}
				// Work after the cycle, such as deleting what it
				// received, is cut short; the input stops quietly.
				cancel()
				<-ctx.Done()
				return nil
			})
			require.ErrorIs(t, rep.Err, context.Canceled)
			assert.Equal(t, Cancelled, rep.Result)
			assert.Equal(t, schedule.Exhausted, rep.Outcome, "the cycle itself finished")
		})
	})

	t.Run("a failed cycle fails the job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			p.autoAck = true
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget}, testInput{
				cycle: func(_ context.Context, _ schedule.Budget, publish func(beat.Event)) (schedule.Outcome, error) {
					publish(event(0))
					return 0, errors.New("receive failed")
				},
			}.run())
			require.EqualError(t, rep.Err, "receive failed")
			assert.Equal(t, Failed, rep.Result)
			assert.Zero(t, rep.Outcome)
			assert.EqualValues(t, 1, rep.Acked, "what the cycle published is still drained")
		})
	})

	t.Run("a cycle with no outcome and no error fails the job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: newFakePipeline(), Budget: budget}, testInput{
				cycle: func(context.Context, schedule.Budget, func(beat.Event)) (schedule.Outcome, error) {
					return 0, nil
				},
			}.run())
			require.EqualError(t, rep.Err, "the cycle ended with no outcome and no error")
		})
	})

	t.Run("an input that fails to start fails the job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: newFakePipeline(), Budget: budget}, func(context.Context, Env) error {
				return errors.New("bad config")
			})
			require.EqualError(t, rep.Err, "bad config")
			assert.Equal(t, Failed, rep.Result)
		})
	})

	t.Run("an input that returns without running a cycle fails the job", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: newFakePipeline(), Budget: budget}, func(context.Context, Env) error {
				return nil
			})
			require.EqualError(t, rep.Err, "the input returned without finishing a cycle")
		})
	})

	t.Run("a job runs one cycle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var cycles int
			cycle := func(context.Context, schedule.Budget) (schedule.Outcome, error) {
				cycles++
				return schedule.Exhausted, nil
			}
			var second error
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: newFakePipeline(), Budget: budget}, func(ctx context.Context, env Env) error {
				if err := env.Scheduler.Run(ctx, interval, cycle); err != nil {
					return err
				}
				second = env.Scheduler.Run(ctx, interval, cycle)
				return nil
			})
			require.NoError(t, rep.Err)
			assert.Equal(t, 1, cycles)
			require.EqualError(t, second, "schedule: Once runs one cycle")
		})
	})

	t.Run("the report carries the input's last status", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: newFakePipeline(), Budget: budget}, func(ctx context.Context, env Env) error {
				env.Status.UpdateStatus(status.Starting, "starting")
				return env.Scheduler.Run(ctx, interval, func(context.Context, schedule.Budget) (schedule.Outcome, error) {
					env.Status.UpdateStatus(status.Degraded, "401 Unauthorized")
					// Stopping and Stopped say nothing about its health.
					env.Status.UpdateStatus(status.Stopping, "stopping")
					env.Status.UpdateStatus(status.Stopped, "stopped")
					return schedule.Exhausted, nil
				})
			})
			require.NoError(t, rep.Err, "a job succeeds with its input degraded")
			assert.Equal(t, Health{Status: status.Degraded, Message: "401 Unauthorized"}, rep.Health)
		})
	})

	t.Run("a job logs every change of its input's status", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			log, logs := logptest.NewTestingLoggerWithObserver(t, "")
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: log, Pipeline: newFakePipeline(), Budget: budget}, func(ctx context.Context, env Env) error {
				assert.Equal(t, testID, env.ID)
				assert.Equal(t, testType, env.InputType)
				env.Logger.Info("built with the job's logger")
				env.Status.UpdateStatus(status.Running, "running")
				return env.Scheduler.Run(ctx, interval, func(context.Context, schedule.Budget) (schedule.Outcome, error) {
					env.Status.UpdateStatus(status.Running, "running") // no change
					env.Status.UpdateStatus(status.Degraded, "throttled")
					env.Status.UpdateStatus(status.Running, "running")
					env.Status.UpdateStatus(status.Stopped, "stopped")
					return schedule.Exhausted, nil
				})
			})
			require.NoError(t, rep.Err)
			var got []string
			for _, entry := range logs.All() {
				got = append(got, entry.Message)
				// As Filebeat logs for an input: the logger is named
				// after the input type and carries the input's id.
				assert.Equal(t, testType, entry.LoggerName, entry.Message)
				assert.Equal(t, testID, entry.ContextMap()["id"], entry.Message)
			}
			assert.Equal(t, []string{
				"built with the job's logger",
				"Status change to Running: running",
				"Status change to Degraded: throttled",
				"Status change to Running: running",
				"Status change to Stopped: stopped",
			}, got)
			assert.Equal(t, Health{Status: status.Running, Message: "running"}, rep.Health)
		})
	})

	t.Run("a job needs a logger", func(t *testing.T) {
		rep := Run(t.Context(), Job{Pipeline: newFakePipeline()}, func(context.Context, Env) error {
			t.Fatal("the input is not run")
			return nil
		})
		require.EqualError(t, rep.Err, "jobruntime: a job needs a logger")
	})

	t.Run("a job needs an ID and an input type", func(t *testing.T) {
		for _, job := range []Job{
			{InputType: testType, Logger: testLogger(t), Pipeline: newFakePipeline(), Budget: budget},
			{ID: testID, Logger: testLogger(t), Pipeline: newFakePipeline(), Budget: budget},
		} {
			rep := Run(t.Context(), job, func(context.Context, Env) error {
				t.Fatal("the input is not run")
				return nil
			})
			require.EqualError(t, rep.Err, "jobruntime: a job needs an ID and an input type")
		}
	})

	t.Run("a job needs a budget", func(t *testing.T) {
		rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: newFakePipeline()}, func(context.Context, Env) error {
			t.Fatal("the input is not run")
			return nil
		})
		require.EqualError(t, rep.Err, "jobruntime: a job needs a budget")
		assert.Equal(t, Failed, rep.Result)
	})

	t.Run("a client forwards PublishContext to the host's client", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			p.autoAck = true
			p.contextPublisher = true
			p.contextErr = errors.New("rejected by the host")
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget}, contextPublishInput(func(ctx context.Context, client beat.Client) {
				cp, ok := client.(beat.ContextPublisher)
				require.True(t, ok, "a job's client is a beat.ContextPublisher")
				assert.EqualError(t, cp.PublishContext(ctx, event(0)), "rejected by the host")
				require.NoError(t, client.Close())
				assert.ErrorIs(t, cp.PublishContext(ctx, event(1)), beat.ErrClientClosed)
			}))
			require.NoError(t, rep.Err)
			assert.EqualValues(t, 1, rep.Published)
		})
	})

	t.Run("PublishContext publishes like Publish when the host's client cannot", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newFakePipeline()
			p.autoAck = true
			rep := Run(t.Context(), Job{ID: testID, InputType: testType, Logger: testLogger(t), Pipeline: p, Budget: budget}, contextPublishInput(func(ctx context.Context, client beat.Client) {
				cp, ok := client.(beat.ContextPublisher)
				require.True(t, ok)
				assert.NoError(t, cp.PublishContext(ctx, event(0)))
			}))
			require.NoError(t, rep.Err)
			assert.EqualValues(t, 1, rep.Published)
		})
	})

	t.Run("a job needs a pipeline", func(t *testing.T) {
		rep := Run(t.Context(), Job{}, func(context.Context, Env) error {
			t.Fatal("the input is not run")
			return nil
		})
		require.EqualError(t, rep.Err, "jobruntime: a job needs a pipeline")
	})
}
