// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package azuread

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/gofrs/uuid/v5"

	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/collections"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/kvstore"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/azuread/fetcher"
)

var (
	usersBucket         = []byte("users")
	groupsBucket        = []byte("groups")
	devicesBucket       = []byte("devices")
	relationshipsBucket = []byte("relationships")
	stateBucket         = []byte("state")

	lastSyncKey         = []byte("last_sync")
	lastUpdateKey       = []byte("last_update")
	usersLinkKey        = []byte("users_link")
	devicesLinkKey      = []byte("devices_link")
	groupsLinkKey       = []byte("groups_link")
	groupMembershipsKey = []byte("group_memberships")
)

// stateStore wraps a kvstore.Transaction and provides convenience methods for
// accessing and store relevant data within the kvstore database.
type stateStore struct {
	tx *kvstore.Transaction

	lastSync      time.Time
	lastUpdate    time.Time
	usersLink     string
	devicesLink   string
	groupsLink    string
	users         map[uuid.UUID]*fetcher.User
	devices       map[uuid.UUID]*fetcher.Device
	groups        map[uuid.UUID]*fetcher.Group
	relationships collections.UUIDTree

	// staleUsers, staleDevices and staleGroups hold the keys of
	// deleted entities to remove from the store on commit: those
	// that earlier versions kept after publishing them as deleted,
	// and those deleted in this sync.
	staleUsers, staleDevices, staleGroups collections.UUIDSet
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
		users:   map[uuid.UUID]*fetcher.User{},
		devices: map[uuid.UUID]*fetcher.Device{},
		groups:  map[uuid.UUID]*fetcher.Group{},
		tx:      tx,
	}

	if err = s.tx.Get(stateBucket, lastSyncKey, &s.lastSync); err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get last sync time from state: %w", err)
	}
	if err = s.tx.Get(stateBucket, lastUpdateKey, &s.lastUpdate); err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get last update time from state: %w", err)
	}
	if err = s.tx.Get(stateBucket, usersLinkKey, &s.usersLink); err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get users link from state: %w", err)
	}
	if err = s.tx.Get(stateBucket, devicesLinkKey, &s.devicesLink); err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get devices link from state: %w", err)
	}
	if err = s.tx.Get(stateBucket, groupsLinkKey, &s.groupsLink); err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get groups link from state: %w", err)
	}

	if err = s.tx.ForEach(usersBucket, func(key, value []byte) error {
		var u fetcher.User
		if err = json.Unmarshal(value, &u); err != nil {
			return fmt.Errorf("unable to unmarshal user from state: %w", err)
		}
		if u.Deleted {
			s.staleUsers.Add(u.ID)
			return nil
		}
		s.users[u.ID] = &u

		return nil
	}); err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get users from state: %w", err)
	}

	if err = s.tx.ForEach(devicesBucket, func(key, value []byte) error {
		var d fetcher.Device
		if err = json.Unmarshal(value, &d); err != nil {
			return fmt.Errorf("unable to unmarshal device from state: %w", err)
		}
		if d.Deleted {
			s.staleDevices.Add(d.ID)
			return nil
		}
		s.devices[d.ID] = &d

		return nil
	}); err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get devices from state: %w", err)
	}

	if err = s.tx.ForEach(groupsBucket, func(key, value []byte) error {
		var g fetcher.Group
		if err = json.Unmarshal(value, &g); err != nil {
			return fmt.Errorf("unable to unmarshal group from state: %w", err)
		}
		if g.Deleted {
			s.staleGroups.Add(g.ID)
			return nil
		}
		s.groups[g.ID] = &g

		return nil
	}); err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get users from state: %w", err)
	}

	if err = s.tx.Get(relationshipsBucket, groupMembershipsKey, &s.relationships); err != nil && !errIsItemNotFound(err) {
		return nil, fmt.Errorf("unable to get groups relationships from state: %w", err)
	}

	return &s, nil
}

// storeUser stores a user. If the user does not exist in the store, then the
// user will be marked as discovered. Otherwise, the user will be marked
// as modified.
func (s *stateStore) storeUser(u *fetcher.User) {
	if existing, ok := s.users[u.ID]; ok {
		u.Modified = true
		existing.Merge(u)
	} else if !u.Deleted {
		u.Discovered = true
		s.users[u.ID] = u
	}
}

// storeDevice stores a device. If the device does not exist in the store, then the
// device will be marked as discovered. Otherwise, the device will be marked
// as modified.
func (s *stateStore) storeDevice(d *fetcher.Device) {
	if existing, ok := s.devices[d.ID]; ok {
		d.Modified = true
		existing.Merge(d)
	} else if !d.Deleted {
		d.Discovered = true
		s.devices[d.ID] = d
	}
}

// storeGroup stores a group. If the group already exists, it will be overwritten.
func (s *stateStore) storeGroup(g *fetcher.Group) {
	s.groups[g.ID] = g
}

// replace replaces the stored groups and group relationships with groups,
// and the stored users, if replaceUsers is true, and devices, if
// replaceDevices is true, with users and devices, which must be a complete
// listing. A stored user or device that the listing does not have, or has
// as deleted, is kept, marked as deleted, so that it is published as deleted
// once before it is removed on commit. Stored groups that are not listed are
// removed on commit. A device whose registered owners and users could not
// be fetched keeps its stored ones. replace returns the IDs of the listed
// and deleted users and devices.
//
// A listing with no users, no devices or no groups, when more than one is
// stored, is more likely to be an unexpected empty response than a
// directory with every one of them removed, so the stored entities of that
// kind are kept, and replace returns an emptiedError after replacing the
// rest. When the groups are kept, so are the group relationships, and the
// users and devices that are replaced keep their stored direct groups,
// since group memberships come only from the group listing. A single
// stored entity may be listed as removed, so that every entity of a kind
// can be removed on purpose: remove all but one, let a full sync run, and
// then remove the last.
func (s *stateStore) replace(users []*fetcher.User, devices []*fetcher.Device, groups []*fetcher.Group, replaceUsers, replaceDevices bool) (updatedUsers, updatedDevices collections.UUIDSet, err error) {
	var emptied emptiedError
	if replaceUsers && len(s.users) > 1 && !slices.ContainsFunc(users, func(u *fetcher.User) bool { return !u.Deleted }) {
		emptied.users = len(s.users)
		replaceUsers = false
	}
	if replaceDevices && len(s.devices) > 1 && !slices.ContainsFunc(devices, func(d *fetcher.Device) bool { return !d.Deleted }) {
		emptied.devices = len(s.devices)
		replaceDevices = false
	}
	replaceGroups := true
	if len(s.groups) > 1 && !slices.ContainsFunc(groups, func(g *fetcher.Group) bool { return !g.Deleted }) {
		emptied.groups = len(s.groups)
		replaceGroups = false
	}
	if emptied != (emptiedError{}) {
		err = emptied
	}

	if replaceUsers {
		old := s.users
		s.users = make(map[uuid.UUID]*fetcher.User, len(users))
		for _, u := range users {
			if u.Deleted {
				continue
			}
			prev, known := old[u.ID]
			if known && !replaceGroups {
				u.MemberOf = collections.NewUUIDSet(prev.MemberOf.Values()...)
			}
			u.Discovered = !known
			u.Modified = known
			s.users[u.ID] = u
			updatedUsers.Add(u.ID)
		}
		for id, u := range old {
			if _, ok := s.users[id]; ok {
				continue
			}
			u.Deleted = true
			s.users[id] = u
			updatedUsers.Add(id)
		}
	}

	if replaceDevices {
		old := s.devices
		s.devices = make(map[uuid.UUID]*fetcher.Device, len(devices))
		for _, d := range devices {
			if d.Deleted {
				continue
			}
			prev, known := old[d.ID]
			if known && !d.RegisteredFetched {
				d.RegisteredOwners = prev.RegisteredOwners
				d.RegisteredUsers = prev.RegisteredUsers
			}
			if known && !replaceGroups {
				d.MemberOf = collections.NewUUIDSet(prev.MemberOf.Values()...)
			}
			d.Discovered = !known
			d.Modified = known
			s.devices[d.ID] = d
			updatedDevices.Add(d.ID)
		}
		for id, d := range old {
			if _, ok := s.devices[id]; ok {
				continue
			}
			d.Deleted = true
			s.devices[id] = d
			updatedDevices.Add(id)
		}
	}

	if replaceGroups {
		old := s.groups
		s.groups = make(map[uuid.UUID]*fetcher.Group, len(groups))
		for _, g := range groups {
			s.groups[g.ID] = g
		}
		for id, g := range old {
			if _, ok := s.groups[id]; !ok {
				g.Deleted = true
				s.groups[id] = g
			}
		}
		s.relationships = collections.UUIDTree{}
	}

	return updatedUsers, updatedDevices, err
}

// emptiedError reports the kinds of entity that a full listing had none of,
// although more than one was stored, with the numbers stored. Their stored
// state was kept.
type emptiedError struct {
	users, devices, groups int
}

func (e emptiedError) Error() string {
	var kinds []string
	if e.users != 0 {
		kinds = append(kinds, fmt.Sprintf("no users, but %d are stored", e.users))
	}
	if e.devices != 0 {
		kinds = append(kinds, fmt.Sprintf("no devices, but %d are stored", e.devices))
	}
	if e.groups != 0 {
		kinds = append(kinds, fmt.Sprintf("no groups, but %d are stored", e.groups))
	}
	return "full listing has " + strings.Join(kinds, ", and ") + ": not reporting them all as deleted"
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
		rollbackErr := s.tx.Rollback()
		if rollbackErr == nil {
			return
		}

		if err != nil {
			err = fmt.Errorf("multiple errors during statestore close: %w", errors.Join(err, rollbackErr))
		} else {
			err = rollbackErr
		}
	}()

	if !s.lastSync.IsZero() {
		if err = s.tx.Set(stateBucket, lastSyncKey, &s.lastSync); err != nil {
			return fmt.Errorf("unable to save last sync time to state: %w", err)
		}
	}
	if !s.lastUpdate.IsZero() {
		if err = s.tx.Set(stateBucket, lastUpdateKey, &s.lastUpdate); err != nil {
			return fmt.Errorf("unable to save last update time to state: %w", err)
		}
	}
	if s.usersLink != "" {
		if err = s.tx.Set(stateBucket, usersLinkKey, &s.usersLink); err != nil {
			return fmt.Errorf("unable to save users link to state: %w", err)
		}
	}
	if s.devicesLink != "" {
		if err = s.tx.Set(stateBucket, devicesLinkKey, &s.devicesLink); err != nil {
			return fmt.Errorf("unable to save devices link to state: %w", err)
		}
	}
	if s.groupsLink != "" {
		if err = s.tx.Set(stateBucket, groupsLinkKey, &s.groupsLink); err != nil {
			return fmt.Errorf("unable to save groups link to state: %w", err)
		}
	}

	// Deleted entities have been published, so they are removed.
	for key, value := range s.users {
		if value.Deleted {
			s.staleUsers.Add(key)
			continue
		}
		if err = s.tx.Set(usersBucket, key[:], value); err != nil {
			return fmt.Errorf("unable to save user %q to state: %w", key, err)
		}
	}
	for key, value := range s.devices {
		if value.Deleted {
			s.staleDevices.Add(key)
			continue
		}
		if err = s.tx.Set(devicesBucket, key[:], value); err != nil {
			return fmt.Errorf("unable to save device %q to state: %w", key, err)
		}
	}
	for key, value := range s.groups {
		if value.Deleted {
			s.staleGroups.Add(key)
			continue
		}
		if err = s.tx.Set(groupsBucket, key[:], value); err != nil {
			return fmt.Errorf("unable to save group %q to state: %w", key, err)
		}
	}
	for _, stale := range []struct {
		bucket []byte
		keys   collections.UUIDSet
	}{
		{bucket: usersBucket, keys: s.staleUsers},
		{bucket: devicesBucket, keys: s.staleDevices},
		{bucket: groupsBucket, keys: s.staleGroups},
	} {
		for _, key := range stale.keys.Values() {
			if err = s.tx.Delete(stale.bucket, key[:]); err != nil {
				return fmt.Errorf("unable to remove %q from state: %w", key, err)
			}
		}
	}

	if err = s.tx.Set(relationshipsBucket, groupMembershipsKey, &s.relationships); err != nil {
		return fmt.Errorf("unable to save group memberships to state: %w", err)
	}

	return s.tx.Commit()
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
