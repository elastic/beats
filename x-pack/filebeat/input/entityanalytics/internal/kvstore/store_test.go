// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kvstore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.etcd.io/bbolt"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
)

var (
	testBucket = []byte("test-bucket")
	testKey    = []byte("test-key")
	testValue  = []byte("test-value")
)

func testSetupStore(t *testing.T, filename string) *Store {
	store, err := NewStore(t.Context(), logptest.NewTestingLogger(t, "test"), filename, 0644)
	require.NoError(t, err)

	return store
}

func testCleanupStore(store *Store) {
	filename := store.db.Path()
	_ = store.Close()
	_ = os.Remove(filename)
}

func testAssertValueEquals(t *testing.T, store *Store, bucket, key, value []byte) {
	var gotValue []byte

	err := store.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucket)
		if b == nil {
			return ErrBucketNotFound
		}

		gotValue = b.Get(key)
		if gotValue == nil {
			return ErrKeyNotFound
		}

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, value, gotValue)
}

func testAssertJSONValueEquals(t *testing.T, store *Store, bucket, key []byte, value any) {
	valueData, err := json.Marshal(&value)
	require.NoError(t, err)

	testAssertValueEquals(t, store, bucket, key, valueData)
}

func testAssertValueNil(t *testing.T, store *Store, bucket, key []byte) {
	var gotValue []byte

	err := store.db.View(func(tx *bbolt.Tx) error {
		b := tx.Bucket(bucket)
		if b == nil {
			return nil
		}

		gotValue = b.Get(key)

		return nil
	})

	require.NoError(t, err)
	require.Nil(t, gotValue)
}

func testStoreSetBucket(t *testing.T, store *Store, bucket []byte) {
	err := store.db.Update(func(tx *bbolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(bucket)
		return err
	})

	require.NoError(t, err)
}

func testStoreSetValue(t *testing.T, store *Store, bucket, key, value []byte) {
	err := store.db.Update(func(tx *bbolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucket)
		if err != nil {
			return err
		}

		return b.Put(key, value)
	})

	require.NoError(t, err)
}

func testStoreSetJSONValue(t *testing.T, store *Store, bucket, key []byte, value any) {
	valueData, err := json.Marshal(&value)
	require.NoError(t, err)

	testStoreSetValue(t, store, bucket, key, valueData)
}

func TestStore_RunTransaction(t *testing.T) {
	t.Run("run-ok", func(t *testing.T) {
		t.Parallel()

		store := testSetupStore(t, "TestStore_RunTransaction_run-ok.db")
		t.Cleanup(func() {
			testCleanupStore(store)
		})

		err := store.RunTransaction(true, func(tx *Transaction) error {
			return tx.SetBytes(testBucket, testKey, testValue)
		})
		require.NoError(t, err)

		testAssertValueEquals(t, store, testBucket, testKey, testValue)
	})

	t.Run("run-err", func(t *testing.T) {
		t.Parallel()

		store := testSetupStore(t, "TestStore_RunTransaction_run-err.db")
		t.Cleanup(func() {
			testCleanupStore(store)
		})

		err := store.RunTransaction(true, func(tx *Transaction) error {
			err := tx.SetBytes(testBucket, testKey, testValue)
			require.NoError(t, err)

			return errors.New("test error")
		})

		require.ErrorContains(t, err, "test error")
		testAssertValueNil(t, store, testBucket, testKey)
	})

	t.Run("run-panic", func(t *testing.T) {
		t.Parallel()

		store := testSetupStore(t, "TestStore_RunTransaction_run-panic.db")
		t.Cleanup(func() {
			testCleanupStore(store)
		})

		require.Panics(t, func() {
			_ = store.RunTransaction(true, func(tx *Transaction) error {
				err := tx.SetBytes(testBucket, testKey, testValue)
				require.NoError(t, err)

				panic("test panic")
			})
		})
	})

	t.Run("run-panic-err", func(t *testing.T) {
		t.Parallel()

		store := testSetupStore(t, "TestStore_RunTransaction_run-panic-err.db")
		t.Cleanup(func() {
			testCleanupStore(store)
		})

		require.Panics(t, func() {
			_ = store.RunTransaction(true, func(tx *Transaction) error {
				err := tx.SetBytes(testBucket, testKey, testValue)
				require.NoError(t, err)

				panic(errors.New("test panic-err"))
			})
		})
	})
}

func TestStore_BeginTx(t *testing.T) {
	t.Run("begin-writable", func(t *testing.T) {
		t.Parallel()

		store := testSetupStore(t, "TestStore_BeginTx_begin-writable.db")
		t.Cleanup(func() {
			testCleanupStore(store)
		})

		tx, err := store.BeginTx(true)
		require.NoError(t, err)

		err = tx.SetBytes(testBucket, testKey, testValue)
		require.NoError(t, err)

		err = tx.Commit()
		require.NoError(t, err)

		testAssertValueEquals(t, store, testBucket, testKey, testValue)
	})

	t.Run("begin-readonly", func(t *testing.T) {
		t.Parallel()

		store := testSetupStore(t, "TestStore_BeginTx_begin-readonly.db")
		t.Cleanup(func() {
			testCleanupStore(store)
		})

		tx, err := store.BeginTx(false)
		require.NoError(t, err)

		err = tx.SetBytes(testBucket, testKey, testValue)
		require.ErrorIs(t, err, bbolt.ErrTxNotWritable)

		err = tx.Rollback()
		require.NoError(t, err)

		testAssertValueNil(t, store, testBucket, testKey)
	})
}

func TestNewStore_Locked(t *testing.T) {
	setLockWait(t, 300*time.Millisecond, 100*time.Millisecond)

	t.Run("timeout", func(t *testing.T) {
		filename := filepath.Join(t.TempDir(), "locked.db")
		holder := testSetupStore(t, filename)
		defer holder.Close()

		var (
			store *Store
			err   error
		)
		start := time.Now()
		returnsWithin(t, 5*time.Second, func() {
			store, err = NewStore(t.Context(), logptest.NewTestingLogger(t, "test"), filename, 0o600)
		})
		elapsed := time.Since(start)
		if store != nil {
			store.Close()
		}
		require.ErrorIs(t, err, ErrLocked, "opening a locked store should time out")
		require.ErrorContains(t, err, filename, "the error should name the file")
		require.GreaterOrEqual(t, elapsed, lockWait, "NewStore gave up before lockWait")
	})

	t.Run("released", func(t *testing.T) {
		filename := filepath.Join(t.TempDir(), "locked.db")
		holder := testSetupStore(t, filename)
		time.AfterFunc(100*time.Millisecond, func() { holder.Close() })

		var (
			store *Store
			err   error
		)
		returnsWithin(t, 5*time.Second, func() {
			store, err = NewStore(t.Context(), logptest.NewTestingLogger(t, "test"), filename, 0o600)
		})
		require.NoError(t, err, "the store should open once the lock is released")
		store.Close()
	})

	t.Run("canceled", func(t *testing.T) {
		setLockWait(t, time.Minute, 100*time.Millisecond)
		filename := filepath.Join(t.TempDir(), "locked.db")
		holder := testSetupStore(t, filename)
		defer holder.Close()

		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(100*time.Millisecond, cancel)
		var (
			store *Store
			err   error
		)
		returnsWithin(t, 5*time.Second, func() {
			store, err = NewStore(ctx, logptest.NewTestingLogger(t, "test"), filename, 0o600)
		})
		if store != nil {
			store.Close()
		}
		require.ErrorIs(t, err, context.Canceled, "cancellation should end the wait")
	})
}

// returnsWithin calls f, and fails the test if f does not return within d,
// so that a lock wait that never ends fails the test instead of hanging it.
func returnsWithin(t *testing.T, d time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("did not return within %v", d)
	}
}

// setLockWait sets lockWait and lockStep for the test, and restores them
// after it. It changes package variables, so it must not be used from
// parallel tests.
func setLockWait(t *testing.T, wait, step time.Duration) {
	oldWait, oldStep := lockWait, lockStep
	lockWait, lockStep = wait, step
	t.Cleanup(func() { lockWait, lockStep = oldWait, oldStep })
}
