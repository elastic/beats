// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kvstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/paths"
)

var _ Input = &testInput{}

type testInput struct {
	name   string
	testFn func(testCtx v2.TestContext) error
	runFn  func(runCtx v2.Context, store *Store, client beat.Client) error
}

func (n *testInput) Name() string {
	return n.name
}

func (n *testInput) Test(testCtx v2.TestContext) error {
	if n.testFn != nil {
		return n.testFn(testCtx)
	}

	return nil
}

func (n *testInput) Run(runCtx v2.Context, store *Store, client beat.Client) error {
	if n.runFn != nil {
		return n.runFn(runCtx, store, client)
	}

	return nil
}

var _ beat.Pipeline = &testPipeline{}

type testPipeline struct {
}

func (t testPipeline) ConnectWith(_ beat.ClientConfig) (beat.Client, error) {
	return &testClient{}, nil
}

func (t testPipeline) Connect() (beat.Client, error) {
	return &testClient{}, nil
}

func (t testPipeline) Disconnect(ctx context.Context) error {
	return nil
}

var _ beat.Client = &testClient{}

type testClient struct {
}

func (c *testClient) Publish(_ beat.Event) {

}

func (c *testClient) PublishAll(_ []beat.Event) {

}

func (c *testClient) Close() error {
	return nil
}

func TestInput_Name(t *testing.T) {
	name := "testInput"
	inp := input{
		managedInput: &testInput{
			name: name,
		},
	}

	require.Equal(t, name, inp.Name())
}

func TestInput_Test(t *testing.T) {
	t.Run("test-ok", func(t *testing.T) {
		t.Parallel()

		called := false
		inp := input{
			managedInput: &testInput{
				testFn: func(testCtx v2.TestContext) error {
					called = true
					return nil
				},
			},
		}

		err := inp.Test(v2.TestContext{Logger: logp.L()})
		require.NoError(t, err)
		require.True(t, called)
	})

	t.Run("test-err", func(t *testing.T) {
		t.Parallel()

		called := false
		inp := input{
			managedInput: &testInput{
				testFn: func(testCtx v2.TestContext) error {
					called = true

					return errors.New("test error")
				},
			},
		}

		err := inp.Test(v2.TestContext{Logger: logp.L()})
		require.ErrorContains(t, err, "test error")
		require.True(t, called)
	})

	t.Run("test-panic", func(t *testing.T) {
		t.Parallel()

		called := false
		inp := input{
			managedInput: &testInput{
				testFn: func(testCtx v2.TestContext) error {
					called = true

					panic("test panic")
				},
			},
		}

		err := inp.Test(v2.TestContext{Logger: logp.L()})
		require.ErrorContains(t, err, "test panic")
		require.True(t, called)
	})
}

func TestInput_Run(t *testing.T) {
	tmpDataDir := t.TempDir()

	tempPath := paths.New()
	tempPath.Data = tmpDataDir

	t.Run("run-ok", func(t *testing.T) {
		called := false
		inp := input{
			manager: &Manager{
				Path: tempPath,
			},
			managedInput: &testInput{
				runFn: func(inputCtx v2.Context, store *Store, client beat.Client) error {
					called = true
					return nil
				},
			},
		}

		err := inp.Run(
			v2.Context{
				Logger:      logp.L(),
				ID:          "testInput",
				Cancelation: context.Background(),
			},
			&testPipeline{})

		require.NoError(t, err)
		require.True(t, called)
	})

	t.Run("run-err", func(t *testing.T) {
		called := false
		inp := input{
			manager: &Manager{
				Path: tempPath,
			},
			managedInput: &testInput{
				runFn: func(inputCtx v2.Context, store *Store, client beat.Client) error {
					called = true
					return errors.New("test error")
				},
			},
		}

		err := inp.Run(
			v2.Context{
				Logger:      logp.L(),
				ID:          "testInput",
				Cancelation: context.Background(),
			},
			&testPipeline{})

		require.ErrorContains(t, err, "test error")
		require.True(t, called)
	})

	t.Run("run-panic", func(t *testing.T) {
		called := false
		inp := input{
			manager: &Manager{
				Path: tempPath,
			},
			managedInput: &testInput{
				runFn: func(inputCtx v2.Context, store *Store, client beat.Client) error {
					called = true
					panic("test panic")
				},
			},
		}

		err := inp.Run(
			v2.Context{
				Logger:      logp.L(),
				ID:          "testInput",
				Cancelation: context.Background(),
			},
			&testPipeline{})

		require.ErrorContains(t, err, "test panic")
		require.True(t, called)
	})

	t.Run("run-locked", func(t *testing.T) {
		setLockWait(t, 300*time.Millisecond, 100*time.Millisecond)
		runCtx := v2.Context{
			Logger:      logptest.NewTestingLogger(t, "test"),
			ID:          "lockedInput",
			Cancelation: t.Context(),
		}
		// Another input with the same ID holds the store.
		holder, err := OpenInputStore(runCtx, tempPath, logptest.NewTestingLogger(t, "test"))
		require.NoError(t, err)
		defer holder.Close()

		called := false
		inp := input{
			manager: &Manager{
				Path: tempPath,
			},
			managedInput: &testInput{
				runFn: func(inputCtx v2.Context, store *Store, client beat.Client) error {
					called = true
					return nil
				},
			},
		}

		returnsWithin(t, 5*time.Second, func() {
			err = inp.Run(runCtx, &testPipeline{})
		})

		require.ErrorIs(t, err, ErrLocked, "Run should fail when the store is locked")
		require.ErrorContains(t, err, `"lockedInput"`, "the error should name the input ID")
		require.False(t, called, "the managed input should not run without its store")
	})

	t.Run("run-locked-canceled", func(t *testing.T) {
		setLockWait(t, time.Minute, 100*time.Millisecond)
		ctx, cancel := context.WithCancel(t.Context())
		runCtx := v2.Context{
			Logger:      logptest.NewTestingLogger(t, "test"),
			ID:          "lockedInput",
			Cancelation: ctx,
		}
		holder, err := OpenInputStore(runCtx, tempPath, logptest.NewTestingLogger(t, "test"))
		require.NoError(t, err)
		defer holder.Close()

		called := false
		inp := input{
			manager: &Manager{
				Path: tempPath,
			},
			managedInput: &testInput{
				runFn: func(inputCtx v2.Context, store *Store, client beat.Client) error {
					called = true
					return nil
				},
			},
		}

		time.AfterFunc(100*time.Millisecond, cancel)
		returnsWithin(t, 5*time.Second, func() {
			err = inp.Run(runCtx, &testPipeline{})
		})

		require.NoError(t, err, "Run should stop cleanly when cancelled while waiting for the store")
		require.False(t, called, "the managed input should not run without its store")
	})
}
