// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package jamf

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/transport/tlscommon"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/internal/kvstore"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/jamf/internal/jamf"
)

// TestStoreComputerManaged checks the state of a known computer by its
// managed flag. No flag counts as unmanaged.
func TestStoreComputerManaged(t *testing.T) {
	managed, unmanaged := true, false
	for _, test := range []struct {
		name      string
		isManaged *bool
		want      State
	}{
		{name: "managed", isManaged: &managed, want: Modified},
		{name: "unmanaged", isManaged: &unmanaged, want: Deleted},
		{name: "no_flag", isManaged: nil, want: Deleted},
	} {
		t.Run(test.name, func(t *testing.T) {
			udid := "udid-1"
			name := "laptop"
			state := &stateStore{computers: map[string]*Computer{
				udid: {Computer: jamf.Computer{Udid: &udid, IsManaged: &managed}, State: Discovered},
			}}
			// A change of name, so the computer is modified.
			got, _ := state.storeComputer(jamf.Computer{Udid: &udid, Name: &name, IsManaged: test.isManaged})
			if got.State != test.want {
				t.Errorf("storeComputer state = %v; want %v", got.State, test.want)
			}
		})
	}
}

// TestStoreComputerUpgraded checks that an unchanged managed computer stored
// as deleted, as earlier versions did for every managed computer seen again,
// is changed to modified once and then stays modified.
func TestStoreComputerUpgraded(t *testing.T) {
	udid := "udid-1"
	managed := true
	c := jamf.Computer{Udid: &udid, IsManaged: &managed}
	state := &stateStore{computers: map[string]*Computer{
		udid: {Computer: c, State: Deleted},
	}}

	got, changed := state.storeComputer(c)
	if got.State != Modified || !changed {
		t.Errorf("first storeComputer = (%v, %t); want (%v, true)", got.State, changed, Modified)
	}
	got, changed = state.storeComputer(c)
	if got.State != Modified || changed {
		t.Errorf("second storeComputer = (%v, %t); want (%v, false)", got.State, changed, Modified)
	}
}

// TestDoFetchComputersPages checks that all pages are fetched when no page
// size is configured.
func TestDoFetchComputersPages(t *testing.T) {
	const (
		total    = 250
		pageSize = 100 // Jamf's default.
	)
	var (
		mu    sync.Mutex
		pages []string
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/auth/token" {
			_ = json.NewEncoder(w).Encode(jamf.Token{Token: "token", Expires: time.Now().Add(time.Hour)})
			return
		}
		mu.Lock()
		pages = append(pages, r.URL.Query().Get("page"))
		mu.Unlock()
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		var results []map[string]any
		for i := page * pageSize; i < min((page+1)*pageSize, total); i++ {
			results = append(results, map[string]any{"udid": fmt.Sprintf("udid-%d", i), "isManaged": true})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"totalCount": total, "results": results})
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	p := &jamfInput{
		cfg:    conf{JamfTenant: u.Host, JamfUsername: "user", JamfPassword: "pass"},
		client: srv.Client(),
		logger: logptest.NewTestingLogger(t, ""),
	}
	store, err := kvstore.NewStore(t.Context(), logptest.NewTestingLogger(t, ""), filepath.Join(t.TempDir(), "store.db"), 0o600)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer store.Close()
	state, err := newStateStore(store)
	if err != nil {
		t.Fatalf("new state store: %v", err)
	}
	defer func() { _ = state.close(false) }()

	got, err := p.doFetchComputers(t.Context(), state, false)
	if err != nil {
		t.Fatalf("doFetchComputers: %v", err)
	}
	if len(got) != total {
		t.Errorf("doFetchComputers found %d computers; want %d", len(got), total)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"0", "1", "2"}; !slices.Equal(pages, want) {
		t.Errorf("pages requested = %q; want %q", pages, want)
	}
}

// TestDoFetchComputersRenewsToken checks that a token that expires within
// the grace period is renewed before computers are requested.
func TestDoFetchComputersRenewsToken(t *testing.T) {
	var (
		mu        sync.Mutex
		tokenReqs int
		auth      []string
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/v1/auth/token" {
			tokenReqs++
			_ = json.NewEncoder(w).Encode(jamf.Token{Token: "fresh", Expires: time.Now().Add(time.Hour)})
			return
		}
		auth = append(auth, r.Header.Get("Authorization"))
		results := []map[string]any{{"udid": "udid-1", "isManaged": true}}
		_ = json.NewEncoder(w).Encode(map[string]any{"totalCount": 1, "results": results})
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	p := &jamfInput{
		cfg: conf{
			JamfTenant: u.Host, JamfUsername: "user", JamfPassword: "pass",
			TokenGrace: time.Minute,
		},
		client: srv.Client(),
		logger: logptest.NewTestingLogger(t, ""),
		// Valid now, but not for the grace period.
		token: jamf.Token{Token: "stale", Expires: time.Now().Add(30 * time.Second)},
	}
	store, err := kvstore.NewStore(t.Context(), logptest.NewTestingLogger(t, ""), filepath.Join(t.TempDir(), "store.db"), 0o600)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	defer store.Close()
	state, err := newStateStore(store)
	if err != nil {
		t.Fatalf("new state store: %v", err)
	}
	defer func() { _ = state.close(false) }()

	_, err = p.doFetchComputers(t.Context(), state, true)
	if err != nil {
		t.Fatalf("doFetchComputers: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if tokenReqs != 1 {
		t.Errorf("token requests = %d; want 1", tokenReqs)
	}
	if want := []string{"Bearer fresh"}; !slices.Equal(auth, want) {
		t.Errorf("computers request authorization = %q; want %q", auth, want)
	}
}

// TestNewClientReportsStatus checks that a server error that is still
// failing when the retries run out is reported with its HTTP status.
func TestNewClientReportsStatus(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs int
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs++
		mu.Unlock()
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}

	cfg := defaultConfig()
	maxAttempts, wait := 2, time.Millisecond
	cfg.Request.Retry = retryConfig{MaxAttempts: &maxAttempts, WaitMin: &wait, WaitMax: &wait}
	cfg.Request.Transport.TLS = &tlscommon.Config{VerificationMode: tlscommon.VerifyNone}
	client, err := newClient(t.Context(), cfg, logptest.NewTestingLogger(t, ""))
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}

	tok := jamf.Token{Token: "token", Expires: time.Now().Add(time.Hour)}
	_, err = jamf.GetComputers(t.Context(), client, u.Host, tok, nil)
	if err == nil || !strings.Contains(err.Error(), "503 Service Unavailable") {
		t.Errorf("GetComputers error = %v; want one with the 503 status", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := maxAttempts + 1; reqs != want {
		t.Errorf("requests = %d; want %d", reqs, want)
	}
}
