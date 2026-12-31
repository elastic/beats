// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package activedirectory

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/kvstore"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/activedirectory/testactivedirectory"
)

// TestDoFetch_CursorPerKind checks that an entity changed before the
// latest change to another kind is still fetched by an incremental update.
func TestDoFetch_CursorPerKind(t *testing.T) {
	type fetcher func(*adInput) fetchFunc
	users := func(p *adInput) fetchFunc { return p.doFetchUsers }
	devices := func(p *adInput) fetchFunc { return p.doFetchDevices }
	groups := func(p *adInput) fetchFunc { return p.doFetchEmptyGroups }

	for _, test := range []struct {
		name  string
		kind  string
		fetch fetcher // Fetches the entities of kind.
		other fetcher // Fetches the entities with the latest change.
		add   func(*testactivedirectory.Fixture, testactivedirectory.Entry)
	}{
		{
			name:  "users",
			kind:  kindUser,
			fetch: users,
			other: devices,
			add:   func(f *testactivedirectory.Fixture, e testactivedirectory.Entry) { f.Users = append(f.Users, e) },
		},
		{
			name:  "devices",
			kind:  kindDevice,
			fetch: devices,
			other: users,
			add:   func(f *testactivedirectory.Fixture, e testactivedirectory.Entry) { f.Devices = append(f.Devices, e) },
		},
		{
			name:  "empty_groups",
			kind:  kindGroup,
			fetch: groups,
			other: devices,
			add:   func(f *testactivedirectory.Fixture, e testactivedirectory.Entry) { f.Groups = append(f.Groups, e) },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var fix testactivedirectory.Fixture
			test.add(&fix, testactivedirectory.NewEntry("first", "20260101120000.0Z"))
			latest := testactivedirectory.NewEntry("latest", "20260601120000.0Z")
			if test.kind == kindDevice {
				fix.Users = append(fix.Users, latest)
			} else {
				fix.Devices = append(fix.Devices, latest)
			}
			srv := testactivedirectory.StartServer(t, fix)
			p := newTestInput(t, srv.URL, nil)
			store := newTestStore(t)
			runFetches(t, store, true, test.fetch(p), test.other(p))

			// The new entity changes after the last change of its kind,
			// but before the last change of the other kind.
			srv.Update(func(f *testactivedirectory.Fixture) {
				test.add(f, testactivedirectory.NewEntry("second", "20260301120000.0Z"))
			})
			got := runFetches(t, store, false, test.fetch(p))
			if !slices.ContainsFunc(got, func(u *User) bool { return u.ID == "cn=second,dc=example,dc=com" }) {
				t.Errorf("incremental update found %v; want it to include second", ids(got))
			}
		})
	}
}

// TestDoFetch_SharedCursorFallback checks that a kind with no cursor of
// its own uses the cursor shared by all kinds in earlier versions.
func TestDoFetch_SharedCursorFallback(t *testing.T) {
	srv := testactivedirectory.StartServer(t, testactivedirectory.Fixture{
		Users: []testactivedirectory.Entry{testactivedirectory.NewEntry("alice", "20260101120000.0Z")},
	})
	p := newTestInput(t, srv.URL, nil)
	store := newTestStore(t)
	shared := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
	err := store.RunTransaction(true, func(tx *kvstore.Transaction) error {
		return tx.Set(stateBucket, whenChangedKey, &shared)
	})
	if err != nil {
		t.Fatalf("set shared cursor: %v", err)
	}

	runFetches(t, store, false, p.doFetchUsers)
	const want = "(whenChanged>=20251201000000.0Z)"
	if !slices.ContainsFunc(srv.Searches(), func(s testactivedirectory.Search) bool {
		return strings.Contains(s.Filter, "objectCategory=person") && strings.Contains(s.Filter, want)
	}) {
		t.Errorf("no user search with %s; searches: %v", want, srv.Searches())
	}
}

// TestDoFetch_GroupMember checks that the member attribute is left out of
// the groups embedded in users and devices unless group_attributes asks for
// it or preserve_group_member_list is set.
func TestDoFetch_GroupMember(t *testing.T) {
	for _, test := range []struct {
		name       string
		device     bool   // Whether the group member is a device, not a user.
		attr       string // The name the server gives the member attribute.
		cfg        map[string]any
		wantMember bool
	}{
		{name: "default", attr: "member", wantMember: false},
		{name: "ranged", attr: "member;range=0-1499", wantMember: false},
		{name: "requested", attr: "member", cfg: map[string]any{"group_attributes": []string{"cn", "member"}}, wantMember: true},
		{name: "preserved", attr: "member", cfg: map[string]any{"preserve_group_member_list": true}, wantMember: true},
		{name: "device_default", device: true, attr: "member", wantMember: false},
		{name: "device_preserved", device: true, attr: "member", cfg: map[string]any{"preserve_group_member_list": true}, wantMember: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			member := testactivedirectory.NewEntry("member", "20260101120000.0Z")
			member.Attrs["memberOf"] = []string{"cn=one,dc=example,dc=com"}
			grp := testactivedirectory.NewEntry("one", "20260101120000.0Z")
			grp.Attrs[test.attr] = []string{member.DN, "cn=bob,dc=example,dc=com"}
			fix := testactivedirectory.Fixture{Groups: []testactivedirectory.Entry{grp}}
			fetch := (*adInput).doFetchUsers
			if test.device {
				fix.Devices = []testactivedirectory.Entry{member}
				fetch = (*adInput).doFetchDevices
			} else {
				fix.Users = []testactivedirectory.Entry{member}
			}
			srv := testactivedirectory.StartServer(t, fix)
			p := newTestInput(t, srv.URL, test.cfg)
			store := newTestStore(t)

			got := runFetches(t, store, true, func(ctx context.Context, state *stateStore, full bool) ([]*User, error) {
				return fetch(p, ctx, state, full)
			})
			if len(got) != 1 {
				t.Fatalf("got %d entities; want 1", len(got))
			}
			if len(got[0].Groups) != 1 {
				t.Fatalf("got %d groups; want 1", len(got[0].Groups))
			}
			embedded, ok := got[0].Groups[0].(map[string]any)
			if !ok {
				t.Fatalf("embedded group is a %T; want map[string]any", got[0].Groups[0])
			}
			_, gotMember := embedded[test.attr]
			if gotMember != test.wantMember {
				t.Errorf("embedded group has member = %t; want %t", gotMember, test.wantMember)
			}
		})
	}
}

// TestIncrementalUpdate_CursorPerKind checks, through a full sync and an
// incremental update as the input runs them, that a device changed before
// the latest user change is sent by the incremental update. A single cursor
// shared by all kinds would start the device search from the user change
// and miss the device.
func TestIncrementalUpdate_CursorPerKind(t *testing.T) {
	srv := testactivedirectory.StartServer(t, testactivedirectory.Fixture{
		Users:   []testactivedirectory.Entry{testactivedirectory.NewEntry("u1", "20260101120000.0Z")},
		Devices: []testactivedirectory.Entry{testactivedirectory.NewEntry("d1", "20260101120000.0Z")},
	})
	p := newTestInput(t, srv.URL, nil)
	store := newTestStore(t)
	inputCtx := v2.Context{ID: "test", Cancelation: t.Context()}
	var client capturingClient
	last, err := p.runFullSync(inputCtx, store, &client)
	if err != nil {
		t.Fatalf("full sync: %v", err)
	}

	srv.Update(func(f *testactivedirectory.Fixture) {
		f.Devices = append(f.Devices, testactivedirectory.NewEntry("d2", "20260201120000.0Z"))
		f.Users = append(f.Users, testactivedirectory.NewEntry("u2", "20260301120000.0Z"))
	})
	client.events = nil
	_, err = p.runIncrementalUpdate(inputCtx, store, last, &client)
	if err != nil {
		t.Fatalf("incremental update: %v", err)
	}
	var devices []string
	for _, e := range client.events {
		id, err := e.Fields.GetValue("device.id")
		if err != nil {
			continue
		}
		if id, ok := id.(string); ok {
			devices = append(devices, id)
		}
	}
	if !slices.Contains(devices, "cn=d2,dc=example,dc=com") {
		t.Errorf("incremental update sent devices %q; want it to include d2", devices)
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

// newTestInput returns an input for the LDAP server at url, configured as
// it is when Filebeat starts it, with the settings in cfg added.
func newTestInput(t *testing.T, url string, cfg map[string]any) *adInput {
	t.Helper()
	settings := map[string]any{
		"ad_url":      url,
		"ad_base_dn":  "DC=example,DC=com",
		"ad_user":     "cn=admin,dc=example,dc=com",
		"ad_password": "pass",
	}
	maps.Copy(settings, cfg)
	c, err := config.NewConfigFrom(settings)
	if err != nil {
		t.Fatalf("make config: %v", err)
	}
	p := &adInput{cfg: defaultConfig(), logger: logptest.NewTestingLogger(t, "")}
	if _, err := p.configure(c); err != nil {
		t.Fatalf("configure: %v", err)
	}
	return p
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

// fetchFunc fetches one kind of entity into a state store, as
// adInput.doFetchUsers does.
type fetchFunc func(ctx context.Context, state *stateStore, fullSync bool) ([]*User, error)

// runFetches runs the fetches in one transaction on store, commits it, and
// returns the entities they found.
func runFetches(t *testing.T, store *kvstore.Store, full bool, fetches ...fetchFunc) []*User {
	t.Helper()
	ss, err := newStateStore(store)
	if err != nil {
		t.Fatalf("new state store: %v", err)
	}
	var found []*User
	for _, fetch := range fetches {
		got, err := fetch(t.Context(), ss, full)
		if err != nil {
			_ = ss.close(false)
			t.Fatalf("fetch: %v", err)
		}
		found = append(found, got...)
	}
	if err := ss.close(true); err != nil {
		t.Fatalf("commit state: %v", err)
	}
	return found
}

func ids(users []*User) []string {
	s := make([]string, len(users))
	for i, u := range users {
		s[i] = u.ID
	}
	return s
}
