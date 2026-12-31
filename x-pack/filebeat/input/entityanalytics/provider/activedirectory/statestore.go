// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package activedirectory

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/kvstore"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/activedirectory/internal/activedirectory"
)

var (
	usersBucket   = []byte("users")
	devicesBucket = []byte("devices")
	groupsBucket  = []byte("groups")
	stateBucket   = []byte("state")

	whenChangedKey = []byte("when_changed")
	lastSyncKey    = []byte("last_sync")
	lastUpdateKey  = []byte("last_update")
)

// Kinds of entity, each with its own whenChanged cursor.
const (
	kindUser   = "user"
	kindDevice = "device"
	kindGroup  = "group"
)

//go:generate stringer -type State
//go:generate go-licenser -license Elastic
type State int

const (
	Discovered State = iota + 1
	Modified
	Deleted
)

// User is an Active Directory entity. It may be a person or a computer.
type User struct {
	activedirectory.Entry `json:"activedirectory"`
	State                 State `json:"state"`
}

// stateStore wraps a kvstore.Transaction and provides convenience methods for
// accessing and store relevant data within the kvstore database.
type stateStore struct {
	tx *kvstore.Transaction

	// whenChanged is the last whenChanged time in the set of
	// users, devices and empty groups and their associated groups.
	whenChanged time.Time
	// cursors holds the last whenChanged time for each kind of entity,
	// keyed by kind. Each kind has its own, so that an incremental
	// update does not skip changes to one kind made after the update
	// fetched another.
	cursors map[string]time.Time

	// lastSync and lastUpdate are the times of the first update
	// or sync operation of users/groups.
	lastSync   time.Time
	lastUpdate time.Time
	users      map[string]*User
	devices    map[string]*User
	groups     map[string]*User
}

// newStateStore creates a new instance of stateStore. It will open a new write
// transaction on the kvstore and load values from the database. Since this
// opens a write transaction, only one instance of stateStore may be created
// at a time. The close function must be called to release the transaction lock
// on the kvstore database.
func newStateStore(store *kvstore.Store) (*stateStore, error) {
	tx, err := store.BeginTx(true)
	if err != nil {
		return nil, fmt.Errorf("unable to open state store transaction: %w", err)
	}

	s := stateStore{
		cursors: make(map[string]time.Time),
		users:   make(map[string]*User),
		devices: make(map[string]*User),
		groups:  make(map[string]*User),
		tx:      tx,
	}

	err = s.tx.Get(stateBucket, lastSyncKey, &s.lastSync)
	if err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get last sync time from state: %w", err)
	}
	err = s.tx.Get(stateBucket, lastUpdateKey, &s.lastUpdate)
	if err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get last update time from state: %w", err)
	}
	err = s.tx.Get(stateBucket, whenChangedKey, &s.whenChanged)
	if err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get last change time from state: %w", err)
	}
	for _, kind := range []string{kindUser, kindDevice, kindGroup} {
		var t time.Time
		err = s.tx.Get(stateBucket, cursorKey(kind), &t)
		switch {
		case err == nil:
			s.cursors[kind] = t
		case errIsItemNotFound(err):
			// State from before cursors were kept for each kind.
			s.cursors[kind] = s.whenChanged
		default:
			return nil, fmt.Errorf("unable to get last %s change time from state: %w", kind, err)
		}
	}

	err = s.tx.ForEach(usersBucket, func(key, value []byte) error {
		var u User
		err = json.Unmarshal(value, &u)
		if err != nil {
			return fmt.Errorf("unable to unmarshal user from state: %w", err)
		}
		s.users[u.ID] = &u

		return nil
	})
	if err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get users from state: %w", err)
	}
	err = s.tx.ForEach(devicesBucket, func(key, value []byte) error {
		var d User
		err = json.Unmarshal(value, &d)
		if err != nil {
			return fmt.Errorf("unable to unmarshal device from state: %w", err)
		}
		s.devices[d.ID] = &d

		return nil
	})
	if err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get devices from state: %w", err)
	}
	err = s.tx.ForEach(groupsBucket, func(key, value []byte) error {
		var g User
		err = json.Unmarshal(value, &g)
		if err != nil {
			return fmt.Errorf("unable to unmarshal group from state: %w", err)
		}
		s.groups[g.ID] = &g

		return nil
	})
	if err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get groups from state: %w", err)
	}

	return &s, nil
}

// advance moves the whenChanged cursor for kind, and the whenChanged time of
// s, forward to t if t is later.
func (s *stateStore) advance(kind string, t time.Time) {
	if t.After(s.cursors[kind]) {
		s.cursors[kind] = t
	}
	if t.After(s.whenChanged) {
		s.whenChanged = t
	}
}

// storeUser stores a user. If the user does not exist in the store, then the
// user will be marked as discovered. Otherwise, the user will be marked
// as modified.
func (s *stateStore) storeUser(u activedirectory.Entry) *User {
	su := User{Entry: u}
	if existing, ok := s.users[u.ID]; ok {
		su.State = Modified
		*existing = su
	} else {
		su.State = Discovered
		s.users[u.ID] = &su
	}
	return &su
}

// storeUser stores a user. If the user does not exist in the store, then the
// user will be marked as discovered. Otherwise, the user will be marked
// as modified.
func (s *stateStore) storeDevice(d activedirectory.Entry) *User {
	sd := User{Entry: d}
	if existing, ok := s.devices[d.ID]; ok {
		sd.State = Modified
		*existing = sd
	} else {
		sd.State = Discovered
		s.devices[d.ID] = &sd
	}
	return &sd
}

// storeGroup stores an empty group. If the group does not exist in the store,
// then it will be marked as discovered. Otherwise, it will be marked as modified.
func (s *stateStore) storeGroup(g activedirectory.Entry) *User {
	sg := User{Entry: g}
	if existing, ok := s.groups[g.ID]; ok {
		sg.State = Modified
		*existing = sg
	} else {
		sg.State = Discovered
		s.groups[g.ID] = &sg
	}
	return &sg
}

// close will close out the stateStore. If commit is true, the staged values on the
// stateStore will be set in the kvstore database, and the transaction will be
// committed. Otherwise, all changes will be discarded and the transaction will
// be rolled back. The stateStore must NOT be used after close is called, rather,
// a new stateStore should be created.
func (s *stateStore) close(commit bool) (err error) {
	if !commit {
		return s.tx.Rollback()
	}

	// Fallback in case one of the statements below fails. If everything is
	// successful and Commit is called, then this call to Rollback will be a no-op.
	defer func() {
		if err == nil {
			return
		}
		rollbackErr := s.tx.Rollback()
		if rollbackErr == nil {
			err = fmt.Errorf("multiple errors during statestore close: %w", errors.Join(err, rollbackErr))
		}
	}()

	if !s.lastSync.IsZero() {
		err = s.tx.Set(stateBucket, lastSyncKey, &s.lastSync)
		if err != nil {
			return fmt.Errorf("unable to save last sync time to state: %w", err)
		}
	}
	if !s.lastUpdate.IsZero() {
		err = s.tx.Set(stateBucket, lastUpdateKey, &s.lastUpdate)
		if err != nil {
			return fmt.Errorf("unable to save last update time to state: %w", err)
		}
	}
	if !s.whenChanged.IsZero() {
		err = s.tx.Set(stateBucket, whenChangedKey, &s.whenChanged)
		if err != nil {
			return fmt.Errorf("unable to save last change time to state: %w", err)
		}
	}
	for kind, t := range s.cursors {
		if t.IsZero() {
			continue
		}
		err = s.tx.Set(stateBucket, cursorKey(kind), &t)
		if err != nil {
			return fmt.Errorf("unable to save last %s change time to state: %w", kind, err)
		}
	}

	for key, value := range s.users {
		if value.State == Deleted {
			err = s.tx.Delete(usersBucket, []byte(key))
			if err != nil {
				return fmt.Errorf("unable to delete user %q from state: %w", key, err)
			}
			continue
		}
		err = s.tx.Set(usersBucket, []byte(key), value)
		if err != nil {
			return fmt.Errorf("unable to save user %q to state: %w", key, err)
		}
	}
	for key, value := range s.devices {
		if value.State == Deleted {
			err = s.tx.Delete(devicesBucket, []byte(key))
			if err != nil {
				return fmt.Errorf("unable to delete device %q from state: %w", key, err)
			}
			continue
		}
		err = s.tx.Set(devicesBucket, []byte(key), value)
		if err != nil {
			return fmt.Errorf("unable to save device %q to state: %w", key, err)
		}
	}
	for key, value := range s.groups {
		if value.State == Deleted {
			err = s.tx.Delete(groupsBucket, []byte(key))
			if err != nil {
				return fmt.Errorf("unable to delete group %q from state: %w", key, err)
			}
			continue
		}
		err = s.tx.Set(groupsBucket, []byte(key), value)
		if err != nil {
			return fmt.Errorf("unable to save group %q to state: %w", key, err)
		}
	}

	return s.tx.Commit()
}

// cursorKey returns the key of the whenChanged cursor for kind.
func cursorKey(kind string) []byte {
	return []byte("when_changed." + kind)
}

// getLastSync retrieves the last full synchronization time from the kvstore
// database. If the value doesn't exist, a zero time.Time is returned.
func getLastSync(store *kvstore.Store) (time.Time, error) {
	var t time.Time
	err := store.RunTransaction(false, func(tx *kvstore.Transaction) error {
		return tx.Get(stateBucket, lastSyncKey, &t)
	})

	return t, err
}

// getLastUpdate retrieves the last incremental update time from the kvstore
// database. If the value doesn't exist, a zero time.Time is returned.
func getLastUpdate(store *kvstore.Store) (time.Time, error) {
	var t time.Time
	err := store.RunTransaction(false, func(tx *kvstore.Transaction) error {
		return tx.Get(stateBucket, lastUpdateKey, &t)
	})

	return t, err
}

// errIsItemNotFound returns true if the error represents an item not found
// error (bucket not found or key not found).
func errIsItemNotFound(err error) bool {
	return errors.Is(err, kvstore.ErrBucketNotFound) || errors.Is(err, kvstore.ErrKeyNotFound)
}
