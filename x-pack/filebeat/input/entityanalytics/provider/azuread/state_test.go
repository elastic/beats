// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package azuread

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gofrs/uuid/v5"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/collections"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/kvstore"
	mockauth "github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/azuread/authenticator/mock"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/azuread/fetcher"
)

var (
	user1   = uuid.Must(uuid.FromString("00000000-0000-4000-8000-000000000001"))
	user2   = uuid.Must(uuid.FromString("00000000-0000-4000-8000-000000000002"))
	device1 = uuid.Must(uuid.FromString("00000000-0000-4000-8000-0000000000d1"))
	device2 = uuid.Must(uuid.FromString("00000000-0000-4000-8000-0000000000d2"))
	group1  = uuid.Must(uuid.FromString("00000000-0000-4000-8000-0000000000a1"))
	group2  = uuid.Must(uuid.FromString("00000000-0000-4000-8000-0000000000a2"))
)

// TestDoFetch_TransitiveNotDirect checks that groups a user belongs to
// through a nested group are not stored as its direct groups.
func TestDoFetch_TransitiveNotDirect(t *testing.T) {
	f := &fakeFetcher{
		users: []*fetcher.User{newUser(user1)},
		groups: []*fetcher.Group{
			newGroup(group1, member(user1, fetcher.MemberUser)),
			newGroup(group2, member(group1, fetcher.MemberGroup)),
		},
	}
	store := newTestStore(t)
	state := runFetch(t, newTestAzure(t, f, ""), store, true)

	u := state.users[user1]
	if got, want := u.MemberOf.Values(), []uuid.UUID{group1}; !slices.Equal(got, want) {
		t.Errorf("user MemberOf = %v; want %v", got, want)
	}
	if got, want := u.TransitiveMemberOf.Values(), []uuid.UUID{group1, group2}; !slices.Equal(got, want) {
		t.Errorf("user TransitiveMemberOf = %v; want %v", got, want)
	}
}

// TestDoFetch_NestedGroupsForDevices checks that a device's transitive
// groups include nested groups when only devices are collected, and are not
// stored as its direct groups.
func TestDoFetch_NestedGroupsForDevices(t *testing.T) {
	f := &fakeFetcher{
		devices: []*fetcher.Device{newDevice(device1)},
		groups: []*fetcher.Group{
			newGroup(group1, member(device1, fetcher.MemberDevice)),
			newGroup(group2, member(group1, fetcher.MemberGroup)),
		},
	}
	store := newTestStore(t)
	a := newTestAzure(t, f, "devices")
	state := runFetch(t, a, store, true)

	d := state.devices[device1]
	if got, want := d.MemberOf.Values(), []uuid.UUID{group1}; !slices.Equal(got, want) {
		t.Errorf("device MemberOf = %v; want %v", got, want)
	}
	if got, want := d.TransitiveMemberOf.Values(), []uuid.UUID{group1, group2}; !slices.Equal(got, want) {
		t.Errorf("device TransitiveMemberOf = %v; want %v", got, want)
	}

	// An incremental update in which group1 joins another group updates
	// the device.
	group3 := uuid.Must(uuid.FromString("00000000-0000-4000-8000-0000000000a3"))
	f.devices = nil
	f.groups = []*fetcher.Group{newGroup(group3, member(group1, fetcher.MemberGroup))}
	_, updated := fetchUpdated(t, a, store, false)
	if !updated.Contains(device1) {
		t.Errorf("updated devices = %v; want the device", updated.Values())
	}
	state = loadState(t, store)
	if got, want := state.devices[device1].TransitiveMemberOf.Values(), []uuid.UUID{group1, group2, group3}; !slices.Equal(got, want) {
		t.Errorf("device TransitiveMemberOf after update = %v; want %v", got, want)
	}
}

// TestDoFetch_FullSyncReplaces checks that a full sync removes memberships
// and entities that no longer exist, publishing removed entities as
// deleted once.
func TestDoFetch_FullSyncReplaces(t *testing.T) {
	f := &fakeFetcher{
		users:  []*fetcher.User{newUser(user1), newUser(user2)},
		groups: []*fetcher.Group{newGroup(group1, member(user1, fetcher.MemberUser))},
	}
	store := newTestStore(t)
	a := newTestAzure(t, f, "")
	runFetch(t, a, store, true)

	// user2 is deleted and user1 leaves group1.
	f.users = []*fetcher.User{newUser(user1)}
	f.groups = []*fetcher.Group{newGroup(group1)}
	state := runFetch(t, a, store, true)

	u1 := state.users[user1]
	if u1.MemberOf.Len() != 0 || u1.TransitiveMemberOf.Len() != 0 {
		t.Errorf("user1 groups = %v, %v; want none", u1.MemberOf.Values(), u1.TransitiveMemberOf.Values())
	}
	if !u1.Modified || u1.Deleted || u1.Discovered {
		t.Errorf("user1 modified, deleted, discovered = %t, %t, %t; want modified", u1.Modified, u1.Deleted, u1.Discovered)
	}
	u2, ok := state.users[user2]
	if !ok || !u2.Deleted {
		t.Errorf("user2 in state = %t, deleted = %t; want it kept as deleted for publishing", ok, ok && u2.Deleted)
	}

	// The deleted user was removed when the state was committed.
	state = runFetch(t, a, store, true)
	if _, ok := state.users[user2]; ok {
		t.Error("user2 is still in state after a second full sync")
	}
	if stored(t, store, usersBucket, user2) {
		t.Error("user2 is still stored after it was published as deleted")
	}
}

// TestDoFetch_EmptyListing checks that a full sync whose listing has none
// of a kind, where more than one is stored, keeps that kind's stored state
// and delta link, replaces the other kind, and reports the emptied kind;
// and that a single stored entity may be listed as removed.
func TestDoFetch_EmptyListing(t *testing.T) {
	type entity struct {
		bucket []byte
		id     uuid.UUID
		want   bool // Whether it is stored after the second full sync.
	}
	for _, test := range []struct {
		name            string
		users           []uuid.UUID // Listed by the first full sync.
		devices         []uuid.UUID
		empty           func(*fakeFetcher) // Changes the listing for the second.
		wantErr         emptiedError
		wantStored      []entity
		wantUsersLink   string
		wantDevicesLink string
	}{
		{
			name:  "users",
			users: []uuid.UUID{user1, user2}, devices: []uuid.UUID{device1},
			empty: func(f *fakeFetcher) {
				f.users = nil
				f.devices = []*fetcher.Device{newDevice(device2)}
			},
			wantErr: emptiedError{users: 2},
			wantStored: []entity{
				{usersBucket, user1, true}, {usersBucket, user2, true},
				{devicesBucket, device1, false}, {devicesBucket, device2, true},
			},
			wantUsersLink:   "users-link-1",
			wantDevicesLink: "devices-link-2",
		},
		{
			name:  "devices",
			users: []uuid.UUID{user1}, devices: []uuid.UUID{device1, device2},
			empty: func(f *fakeFetcher) {
				f.users = []*fetcher.User{newUser(user2)}
				f.devices = nil
			},
			wantErr: emptiedError{devices: 2},
			wantStored: []entity{
				{usersBucket, user1, false}, {usersBucket, user2, true},
				{devicesBucket, device1, true}, {devicesBucket, device2, true},
			},
			wantUsersLink:   "users-link-2",
			wantDevicesLink: "devices-link-1",
		},
		{
			name:  "single_user",
			users: []uuid.UUID{user1}, devices: []uuid.UUID{device1},
			empty: func(f *fakeFetcher) { f.users = nil },
			wantStored: []entity{
				{usersBucket, user1, false}, {devicesBucket, device1, true},
			},
			wantUsersLink:   "users-link-2",
			wantDevicesLink: "devices-link-2",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := &fakeFetcher{userLink: "users-link-1", deviceLink: "devices-link-1"}
			for _, id := range test.users {
				f.users = append(f.users, newUser(id))
			}
			for _, id := range test.devices {
				f.devices = append(f.devices, newDevice(id))
			}
			store := newTestStore(t)
			a := newTestAzure(t, f, "")
			runFetch(t, a, store, true)

			test.empty(f)
			f.userLink, f.deviceLink = "users-link-2", "devices-link-2"
			state, err := newStateStore(store)
			if err != nil {
				t.Fatalf("new state store: %v", err)
			}
			_, _, err = a.doFetch(t.Context(), state, true)
			got, isEmptied := errors.AsType[emptiedError](err)
			if (err != nil && !isEmptied) || got != test.wantErr {
				t.Errorf("doFetch error = %v; want %v", err, test.wantErr)
			}
			if err := state.close(true); err != nil {
				t.Fatalf("commit state: %v", err)
			}

			for _, e := range test.wantStored {
				if got := stored(t, store, e.bucket, e.id); got != e.want {
					t.Errorf("%s stored = %t; want %t", e.id, got, e.want)
				}
			}
			loaded := loadState(t, store)
			if loaded.usersLink != test.wantUsersLink || loaded.devicesLink != test.wantDevicesLink {
				t.Errorf("stored delta links = %q, %q; want %q, %q", loaded.usersLink, loaded.devicesLink, test.wantUsersLink, test.wantDevicesLink)
			}
		})
	}
}

// TestDoFetch_EmptyGroupListing checks that a full sync whose group listing
// is empty, when more than one group is stored, keeps the stored groups,
// their relationships and delta link, and the users' and devices' groups,
// while the users are still replaced. A single stored group may be removed.
func TestDoFetch_EmptyGroupListing(t *testing.T) {
	for _, test := range []struct {
		name       string
		groups     []*fetcher.Group // Listed by the first full sync.
		wantErr    emptiedError
		wantGroups []uuid.UUID // The groups of user1 and device1 after the second.
		wantLink   string
	}{
		{
			name: "groups",
			groups: []*fetcher.Group{
				newGroup(group1, member(user1, fetcher.MemberUser), member(device1, fetcher.MemberDevice)),
				newGroup(group2, member(group1, fetcher.MemberGroup)),
			},
			wantErr:    emptiedError{groups: 2},
			wantGroups: []uuid.UUID{group1, group2},
			wantLink:   "groups-link-1",
		},
		{
			name: "single_group",
			groups: []*fetcher.Group{
				newGroup(group1, member(user1, fetcher.MemberUser), member(device1, fetcher.MemberDevice)),
			},
			wantLink: "groups-link-2",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := &fakeFetcher{
				users:     []*fetcher.User{newUser(user1), newUser(user2)},
				devices:   []*fetcher.Device{newDevice(device1)},
				groups:    test.groups,
				groupLink: "groups-link-1",
			}
			store := newTestStore(t)
			a := newTestAzure(t, f, "")
			runFetch(t, a, store, true)

			f.users = []*fetcher.User{newUser(user1)}
			f.groups = nil
			f.groupLink = "groups-link-2"
			state, err := newStateStore(store)
			if err != nil {
				t.Fatalf("new state store: %v", err)
			}
			_, _, err = a.doFetch(t.Context(), state, true)
			got, isEmptied := errors.AsType[emptiedError](err)
			if (err != nil && !isEmptied) || got != test.wantErr {
				t.Errorf("doFetch error = %v; want %v", err, test.wantErr)
			}
			// The users are replaced whatever happened to the groups.
			if u, ok := state.users[user2]; !ok || !u.Deleted {
				t.Errorf("user2 stored = %t, deleted = %t; want stored as deleted", ok, ok && u.Deleted)
			}
			if err := state.close(true); err != nil {
				t.Fatalf("commit state: %v", err)
			}

			loaded := loadState(t, store)
			if got := loaded.users[user1].TransitiveMemberOf.Values(); !slices.Equal(got, test.wantGroups) {
				t.Errorf("user1 groups = %v; want %v", got, test.wantGroups)
			}
			if got := loaded.devices[device1].TransitiveMemberOf.Values(); !slices.Equal(got, test.wantGroups) {
				t.Errorf("device1 groups = %v; want %v", got, test.wantGroups)
			}
			if got, want := stored(t, store, groupsBucket, group1), test.wantErr.groups != 0; got != want {
				t.Errorf("group1 stored = %t; want %t", got, want)
			}
			if loaded.groupsLink != test.wantLink {
				t.Errorf("stored group delta link = %q; want %q", loaded.groupsLink, test.wantLink)
			}
		})
	}
}

// TestRunFullSync_EmptyListing checks that a full sync whose listing has
// emptied a kind still publishes and commits the other kind, and then
// reports the emptied kind without recording the sync as the last.
func TestRunFullSync_EmptyListing(t *testing.T) {
	f := &fakeFetcher{users: []*fetcher.User{newUser(user1), newUser(user2)}, devices: []*fetcher.Device{newDevice(device1)}}
	store := newTestStore(t)
	a := newTestAzure(t, f, "")
	runFetch(t, a, store, true)

	f.users = nil
	f.devices = []*fetcher.Device{newDevice(device2)}
	var client capturingClient
	err := a.runFullSync(v2.Context{ID: "test", Cancelation: t.Context()}, store, &client)
	if !errors.As(err, new(emptiedError)) {
		t.Errorf("runFullSync error = %v; want an emptied listing error", err)
	}

	actions := map[string]any{}
	for _, e := range client.events {
		id, err := e.Fields.GetValue("device.id")
		if err != nil {
			continue
		}
		actions[fmt.Sprint(id)], _ = e.Fields.GetValue("event.action")
	}
	want := map[string]any{device1.String(): "device-deleted", device2.String(): "device-discovered"}
	if !maps.Equal(actions, want) {
		t.Errorf("published device actions = %v; want %v", actions, want)
	}
	if !stored(t, store, devicesBucket, device2) {
		t.Error("listed device not stored")
	}
	if !stored(t, store, usersBucket, user1) || !stored(t, store, usersBucket, user2) {
		t.Error("users removed after an empty listing")
	}
	if last, _ := getLastSync(store); !last.IsZero() {
		t.Errorf("last sync = %v after a failed full sync; want none recorded", last)
	}
}

// TestDoFetch_DeletedGroup checks that a group deleted in an incremental
// update is removed from its members, and from the store.
func TestDoFetch_DeletedGroup(t *testing.T) {
	f := &fakeFetcher{
		users:   []*fetcher.User{newUser(user1)},
		devices: []*fetcher.Device{newDevice(device1)},
		groups:  []*fetcher.Group{newGroup(group1, member(user1, fetcher.MemberUser), member(device1, fetcher.MemberDevice))},
	}
	store := newTestStore(t)
	a := newTestAzure(t, f, "")
	runFetch(t, a, store, true)

	f.users, f.devices = nil, nil
	deleted := newGroup(group1)
	deleted.Deleted = true
	f.groups = []*fetcher.Group{deleted}
	state := runFetch(t, a, store, false)

	if u := state.users[user1]; u.MemberOf.Contains(group1) || u.TransitiveMemberOf.Contains(group1) {
		t.Errorf("user groups = %v, %v; want no deleted group", u.MemberOf.Values(), u.TransitiveMemberOf.Values())
	}
	if d := state.devices[device1]; d.MemberOf.Contains(group1) || d.TransitiveMemberOf.Contains(group1) {
		t.Errorf("device groups = %v, %v; want no deleted group", d.MemberOf.Values(), d.TransitiveMemberOf.Values())
	}
	if stored(t, store, groupsBucket, group1) {
		t.Error("deleted group is still stored")
	}
}

// TestDoFetch_DeletedUserPruned checks that a user deleted in an
// incremental update is published as deleted once, and then removed.
func TestDoFetch_DeletedUserPruned(t *testing.T) {
	f := &fakeFetcher{users: []*fetcher.User{newUser(user1)}}
	store := newTestStore(t)
	a := newTestAzure(t, f, "users")
	runFetch(t, a, store, true)

	deleted := newUser(user1)
	deleted.Deleted = true
	f.users = []*fetcher.User{deleted}
	state := runFetch(t, a, store, false)
	if u := state.users[user1]; u == nil || !u.Deleted {
		t.Fatal("deleted user not kept for publishing")
	}

	if stored(t, store, usersBucket, user1) {
		t.Error("user is still stored after it was published as deleted")
	}
	f.users = nil
	updated, _ := fetchUpdated(t, a, store, true)
	if updated.Contains(user1) {
		t.Error("a full sync published the deleted user again")
	}
}

// TestDoFetch_DeletedDevicePruned checks that a device deleted in an
// incremental update is published as deleted once, and then removed.
func TestDoFetch_DeletedDevicePruned(t *testing.T) {
	f := &fakeFetcher{devices: []*fetcher.Device{newDevice(device1)}}
	store := newTestStore(t)
	a := newTestAzure(t, f, "devices")
	runFetch(t, a, store, true)

	deleted := newDevice(device1)
	deleted.Deleted = true
	f.devices = []*fetcher.Device{deleted}
	state := runFetch(t, a, store, false)
	if d := state.devices[device1]; d == nil || !d.Deleted {
		t.Fatal("deleted device not kept for publishing")
	}

	if stored(t, store, devicesBucket, device1) {
		t.Error("device is still stored after it was published as deleted")
	}
	f.devices = nil
	_, updated := fetchUpdated(t, a, store, true)
	if updated.Contains(device1) {
		t.Error("a full sync published the deleted device again")
	}
}

// TestDoFetch_UnknownDeletion checks that an incremental update does not
// publish a deletion of an entity that is not stored, as when a deletion
// is reported again after the entity was removed.
func TestDoFetch_UnknownDeletion(t *testing.T) {
	f := &fakeFetcher{users: []*fetcher.User{newUser(user1)}, devices: []*fetcher.Device{newDevice(device1)}}
	store := newTestStore(t)
	a := newTestAzure(t, f, "")
	runFetch(t, a, store, true)

	deletedUser := newUser(user2)
	deletedUser.Deleted = true
	deletedDevice := newDevice(device2)
	deletedDevice.Deleted = true
	f.users = []*fetcher.User{deletedUser}
	f.devices = []*fetcher.Device{deletedDevice}
	users, devices := fetchUpdated(t, a, store, false)
	if users.Contains(user2) || devices.Contains(device2) {
		t.Errorf("updated users = %v, devices = %v; want no deletions of entities not stored", users.Values(), devices.Values())
	}
}

// TestStateStore_StaleDeleted checks that entities stored as deleted by
// earlier versions are removed.
func TestStateStore_StaleDeleted(t *testing.T) {
	store := newTestStore(t)
	err := store.RunTransaction(true, func(tx *kvstore.Transaction) error {
		err := tx.Set(usersBucket, user1[:], &fetcher.User{ID: user1, Deleted: true})
		if err != nil {
			return err
		}
		err = tx.Set(devicesBucket, device1[:], &fetcher.Device{ID: device1, Deleted: true})
		if err != nil {
			return err
		}
		return tx.Set(groupsBucket, group1[:], &fetcher.Group{ID: group1, Deleted: true})
	})
	if err != nil {
		t.Fatalf("store deleted entities: %v", err)
	}
	state, err := newStateStore(store)
	if err != nil {
		t.Fatalf("new state store: %v", err)
	}
	if _, ok := state.users[user1]; ok {
		t.Error("stale deleted user was loaded")
	}
	if _, ok := state.devices[device1]; ok {
		t.Error("stale deleted device was loaded")
	}
	if _, ok := state.groups[group1]; ok {
		t.Error("stale deleted group was loaded")
	}
	if err := state.close(true); err != nil {
		t.Fatalf("commit: %v", err)
	}
	for _, e := range []struct {
		bucket []byte
		id     uuid.UUID
	}{{usersBucket, user1}, {devicesBucket, device1}, {groupsBucket, group1}} {
		if stored(t, store, e.bucket, e.id) {
			t.Errorf("stale deleted %s is still stored", e.id)
		}
	}
}

// TestDoFetch_ExpiredDeltaLink checks that an incremental update lists all
// entities again when the API no longer accepts a stored delta link.
func TestDoFetch_ExpiredDeltaLink(t *testing.T) {
	f := &fakeFetcher{users: []*fetcher.User{newUser(user1)}}
	store := newTestStore(t)
	a := newTestAzure(t, f, "users")
	runFetch(t, a, store, true)

	f.users = []*fetcher.User{newUser(user1), newUser(user2)}
	f.expired = true
	f.links = nil
	updated, _ := fetchUpdated(t, a, store, false)
	if !updated.Contains(user2) {
		t.Errorf("updated users = %v; want user2", updated.Values())
	}
	if want := []string{"users-link", ""}; !slices.Equal(f.links, want) {
		t.Errorf("user delta links requested = %q; want %q", f.links, want)
	}
}

// TestDoFetch_KeepsRegistered checks that a full sync keeps a device's
// stored registered owners and users when they could not be fetched.
func TestDoFetch_KeepsRegistered(t *testing.T) {
	d := newDevice(device1)
	d.RegisteredOwners = collections.NewUUIDSet(user1)
	d.RegisteredFetched = true
	f := &fakeFetcher{devices: []*fetcher.Device{d}}
	store := newTestStore(t)
	a := newTestAzure(t, f, "devices")
	runFetch(t, a, store, true)

	f.devices = []*fetcher.Device{newDevice(device1)} // Not fetched.
	state := runFetch(t, a, store, true)
	if got := state.devices[device1].RegisteredOwners.Values(); !slices.Equal(got, []uuid.UUID{user1}) {
		t.Errorf("registered owners = %v; want %v", got, []uuid.UUID{user1})
	}
}

// TestPublishUser_Enrichment checks that MFA and sign-in activity are
// published from the latest enrichment, and not stored with the user.
func TestPublishUser_Enrichment(t *testing.T) {
	a := newTestAzure(t, &fakeFetcher{}, "")
	a.conf.EnrichWith = []string{"mfa", "sign_in_activity"}
	u := newUser(user1)
	// Values left in the stored fields by earlier versions.
	u.Fields["mfa"] = "stale"
	u.Fields["signInActivity"] = "stale"
	u.MFA = &fetcher.MFARegistrationDetails{IsMFARegistered: true}
	state := &stateStore{users: map[uuid.UUID]*fetcher.User{user1: u}}

	var client capturingClient
	a.publishUser(u, state, "test", &client, kvstore.NewTxTracker(t.Context()))

	if len(client.events) != 1 {
		t.Fatalf("published %d events; want 1", len(client.events))
	}
	azureAD, err := client.events[0].Fields.GetValue("azure_ad")
	if err != nil {
		t.Fatalf("published event has no azure_ad: %v", err)
	}
	fields, ok := azureAD.(mapstr.M)
	if !ok {
		t.Fatalf("azure_ad is a %T; want mapstr.M", azureAD)
	}
	if got, ok := fields["mfa"].(*fetcher.MFARegistrationDetails); !ok || !got.IsMFARegistered {
		t.Errorf("published mfa = %v; want the latest MFA details", fields["mfa"])
	}
	if _, ok := fields["signInActivity"]; ok {
		t.Errorf("published signInActivity = %v; want none, as none was fetched", fields["signInActivity"])
	}
	if u.Fields["mfa"] != "stale" || u.Fields["signInActivity"] != "stale" {
		t.Errorf("stored fields changed to %v; want them unchanged", u.Fields)
	}
}

// capturingClient is a beat.Client that keeps the events published to it.
type capturingClient struct {
	events []beat.Event
}

func (c *capturingClient) Publish(e beat.Event) {
	c.events = append(c.events, e)
	if tracker, ok := e.Private.(*kvstore.TxTracker); ok {
		tracker.Ack()
	}
}

func (c *capturingClient) PublishAll(events []beat.Event) {
	for _, e := range events {
		c.Publish(e)
	}
}

func (c *capturingClient) Close() error { return nil }

// fakeFetcher is a fetcher.Fetcher that returns its fields. If expired is
// true, it reports a non-empty delta link for users as expired.
type fakeFetcher struct {
	users   []*fetcher.User
	devices []*fetcher.Device
	groups  []*fetcher.Group
	expired bool
	links   []string // The user delta links requested.

	userLink   string // The user delta link to return; "users-link" if empty.
	deviceLink string // The device delta link to return; "devices-link" if empty.
	groupLink  string // The group delta link to return; "groups-link" if empty.
}

func (f *fakeFetcher) Users(_ context.Context, link string) ([]*fetcher.User, string, error) {
	f.links = append(f.links, link)
	if f.expired && link != "" {
		return nil, "", fmt.Errorf("unable to fetch users: %w", fetcher.ErrDeltaExpired)
	}
	return cloneAll(f.users, cloneUser), cmp.Or(f.userLink, "users-link"), nil
}

func (f *fakeFetcher) Devices(context.Context, string) ([]*fetcher.Device, string, error) {
	return cloneAll(f.devices, cloneDevice), cmp.Or(f.deviceLink, "devices-link"), nil
}

func (f *fakeFetcher) Groups(context.Context, string) ([]*fetcher.Group, string, error) {
	return cloneAll(f.groups, func(g *fetcher.Group) *fetcher.Group { c := *g; return &c }), cmp.Or(f.groupLink, "groups-link"), nil
}

func (f *fakeFetcher) UserMFADetails(context.Context) (map[uuid.UUID]*fetcher.MFARegistrationDetails, error) {
	return nil, nil
}

func (f *fakeFetcher) UserSignInActivity(context.Context) (map[uuid.UUID]*fetcher.SignInActivityDetails, error) {
	return nil, nil
}

func (f *fakeFetcher) SetLogger(*logp.Logger) {}

// cloneAll returns copies of entities, as each API response gives new
// values.
func cloneAll[E any](entities []*E, clone func(*E) *E) []*E {
	c := make([]*E, len(entities))
	for i, e := range entities {
		c[i] = clone(e)
	}
	return c
}

func cloneUser(u *fetcher.User) *fetcher.User {
	return &fetcher.User{ID: u.ID, Fields: u.Fields.Clone(), MemberOf: collections.NewUUIDSet(u.MemberOf.Values()...), Deleted: u.Deleted}
}

func cloneDevice(d *fetcher.Device) *fetcher.Device {
	return &fetcher.Device{
		ID:                d.ID,
		Fields:            d.Fields.Clone(),
		RegisteredOwners:  collections.NewUUIDSet(d.RegisteredOwners.Values()...),
		RegisteredUsers:   collections.NewUUIDSet(d.RegisteredUsers.Values()...),
		RegisteredFetched: d.RegisteredFetched,
		Deleted:           d.Deleted,
	}
}

func newUser(id uuid.UUID) *fetcher.User {
	return &fetcher.User{ID: id, Fields: mapstr.M{"displayName": id.String()}}
}

func newDevice(id uuid.UUID) *fetcher.Device {
	return &fetcher.Device{ID: id, Fields: mapstr.M{"displayName": id.String()}}
}

func newGroup(id uuid.UUID, members ...fetcher.Member) *fetcher.Group {
	return &fetcher.Group{ID: id, Name: id.String(), Members: members}
}

func member(id uuid.UUID, typ fetcher.MemberType) fetcher.Member {
	return fetcher.Member{ID: id, Type: typ}
}

func newTestAzure(t *testing.T, f fetcher.Fetcher, dataset string) *azure {
	t.Helper()
	return &azure{
		conf:    conf{Dataset: dataset},
		logger:  logptest.NewTestingLogger(t, ""),
		auth:    mockauth.New(""),
		fetcher: f,
	}
}

func newTestStore(t *testing.T) *kvstore.Store {
	t.Helper()
	store, err := kvstore.NewStore(t.Context(), logptest.NewTestingLogger(t, ""), filepath.Join(t.TempDir(), "store.db"), 0o600)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// runFetch runs doFetch on the state in store, commits it, and returns the
// state as doFetch left it.
func runFetch(t *testing.T, a *azure, store *kvstore.Store, full bool) *stateStore {
	t.Helper()
	state, _, _ := fetch(t, a, store, full)
	return state
}

// fetchUpdated runs doFetch on the state in store, commits it, and returns
// the updated users and devices.
func fetchUpdated(t *testing.T, a *azure, store *kvstore.Store, full bool) (users, devices collections.UUIDSet) {
	t.Helper()
	_, users, devices = fetch(t, a, store, full)
	return users, devices
}

// fetch runs doFetch on the state in store and commits it. It returns the
// state as doFetch left it, and the updated users and devices.
func fetch(t *testing.T, a *azure, store *kvstore.Store, full bool) (_ *stateStore, users, devices collections.UUIDSet) {
	t.Helper()
	state, err := newStateStore(store)
	if err != nil {
		t.Fatalf("new state store: %v", err)
	}
	users, devices, err = a.doFetch(t.Context(), state, full)
	if err != nil {
		_ = state.close(false)
		t.Fatalf("doFetch: %v", err)
	}
	if err := state.close(true); err != nil {
		t.Fatalf("commit state: %v", err)
	}
	return state, users, devices
}

// stored returns whether store holds the entity with key id in bucket.
func stored(t *testing.T, store *kvstore.Store, bucket []byte, id uuid.UUID) bool {
	t.Helper()
	err := store.RunTransaction(false, func(tx *kvstore.Transaction) error {
		_, err := tx.GetBytes(bucket, id[:])
		return err
	})
	switch {
	case err == nil:
		return true
	case errIsItemNotFound(err):
		return false
	default:
		t.Fatalf("get %s from state: %v", id, err)
		return false
	}
}

// loadState returns the state stored in store.
func loadState(t *testing.T, store *kvstore.Store) *stateStore {
	t.Helper()
	state, err := newStateStore(store)
	if err != nil {
		t.Fatalf("new state store: %v", err)
	}
	if err := state.close(false); err != nil {
		t.Fatalf("roll back: %v", err)
	}
	return state
}
