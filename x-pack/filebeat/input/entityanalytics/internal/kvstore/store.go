// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"

	"github.com/elastic/beats/v7/pkg/logp"
)

type TxDoneFunc func(tx *Transaction, err error) error

// Store is a key/value store with transaction capabilities.
type Store struct {
	db     *bbolt.DB
	logger *logp.Logger
}

// RunTransaction runs a transaction. Multiple read-only transactions may be
// started, but only one write transaction is allowed at any given time.
//
// To close out a transaction, either commit the changes or rollback. For
// read-only transactions, no changes can be committed, so calling commit or
// rollback results in the transaction being "rolled back".
func (s *Store) RunTransaction(writable bool, fn func(tx *Transaction) error) (err error) {
	var t Transaction

	t.writeable = writable
	t.tx, err = s.db.Begin(writable)
	if err != nil {
		return fmt.Errorf("unable to begin transaction: %w", err)
	}

	defer func() {
		if err != nil {
			if txErr := t.Rollback(); txErr != nil {
				s.logger.Errorw("Transaction rollback error", "error", txErr)
			}
		} else {
			if txErr := t.Commit(); txErr != nil {
				s.logger.Errorw("Transaction commit error", "error", txErr)
			}
		}
	}()

	return fn(&t)
}

// BeginTx begins a database transaction. If writable is true, then a read/write
// transaction is started, otherwise the transaction will be read-only. Only one
// writable transaction is allowed to be inflight at one time. The caller is
// responsible for closing out the transaction by either calling Commit or Rollback.
func (s *Store) BeginTx(writable bool) (*Transaction, error) {
	var t Transaction
	var err error

	t.writeable = writable
	t.tx, err = s.db.Begin(writable)
	if err != nil {
		return nil, fmt.Errorf("unable to begin transaction: %w", err)
	}

	return &t, nil
}

// Close closes the key/value store.
func (s *Store) Close() error {
	return s.db.Close()
}

// NewStore creates a new Store, backed by a file at filename with mode perm.
// If another Store holds the file, NewStore waits for it to be released
// until ctx is done or the wait times out. A timeout returns an error that
// wraps ErrLocked.
func NewStore(ctx context.Context, logger *logp.Logger, filename string, perm os.FileMode) (*Store, error) {
	s := Store{
		logger: logger.Named("kvstore"),
	}
	start := time.Now()
	for {
		// bbolt can't be cancelled while it waits for the lock, so wait in
		// steps and check ctx between them.
		db, err := bbolt.Open(filename, perm, &bbolt.Options{Timeout: lockStep})
		if err == nil {
			s.db = db
			break
		}
		if !errors.Is(err, bolterrors.ErrTimeout) {
			return nil, fmt.Errorf("kvstore: unable to open database: %w", err)
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("kvstore: waiting for lock on %s: %w", filename, ctx.Err())
		}
		if time.Since(start) >= lockWait {
			return nil, fmt.Errorf("%w: %s", ErrLocked, filename)
		}
	}

	s.logger.Debugf("Created new kvstore at %q", filename)

	return &s, nil
}

// lockWait is how long NewStore waits for a locked file. lockStep is how
// long each attempt to take the lock waits, so cancellation is seen within
// about lockStep. bbolt retries the lock every 50ms within an attempt, so
// lockStep must be well above 50ms, or an attempt gives up without waiting.
var (
	lockWait = 10 * time.Second
	lockStep = time.Second
)
