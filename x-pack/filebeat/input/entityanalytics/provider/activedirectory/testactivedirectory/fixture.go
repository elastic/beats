// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package testactivedirectory

import (
	"errors"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jimlambrt/gldap"
)

// Fixture describes the entries a Server returns.
type Fixture struct {
	Users   []Entry
	Devices []Entry
	Groups  []Entry

	// BaseObjectCodes holds the result code for a base-object search of
	// a DN, such as the search that checks whether a DN is a group.
	// Other base-object searches succeed.
	BaseObjectCodes map[string]int
}

// Entry is an LDAP entry.
type Entry struct {
	DN    string
	Attrs map[string][]string
}

// NewEntry returns an entry for cn under dc=example,dc=com, changed at
// whenChanged, an LDAP generalized time such as "20260101120000.0Z".
func NewEntry(cn, whenChanged string) Entry {
	dn := "cn=" + cn + ",dc=example,dc=com"
	return Entry{DN: dn, Attrs: map[string][]string{
		"cn":                {cn},
		"distinguishedName": {dn},
		"whenChanged":       {whenChanged},
	}}
}

// Search is a search a Server received.
type Search struct {
	Base   string
	Scope  gldap.Scope
	Filter string
}

// Server is an LDAP server that answers searches from a Fixture. It
// accepts any bind.
//
// Group searches return Fixture.Groups, searches for computers return
// Fixture.Devices, and searches for persons return Fixture.Users. A
// whenChanged>= term in the filter is applied; other terms are ignored.
type Server struct {
	// URL is the server's ldap:// URL.
	URL string

	mu       sync.Mutex
	fix      Fixture
	searches []Search
}

// StartServer starts a Server for fix on a free port. It is stopped when
// the test ends.
func StartServer(t *testing.T, fix Fixture) *Server {
	t.Helper()
	srv := &Server{fix: fix}
	srv.URL = StartHandlerServer(t, srv.search(t))
	return srv
}

// StartHandlerServer starts an LDAP server on a free port that accepts any
// bind and answers searches with search, and returns its ldap:// URL. It
// is stopped when the test ends.
func StartHandlerServer(t *testing.T, search gldap.HandlerFunc) string {
	t.Helper()

	mux, err := gldap.NewMux()
	if err != nil {
		t.Fatalf("gldap new mux: %v", err)
	}
	err = mux.Bind(func(w *gldap.ResponseWriter, r *gldap.Request) {
		resp := r.NewBindResponse()
		resp.SetResultCode(gldap.ResultSuccess)
		_ = w.Write(resp)
	})
	if err != nil {
		t.Fatalf("mux bind: %v", err)
	}
	err = mux.Search(search)
	if err != nil {
		t.Fatalf("mux search: %v", err)
	}
	err = mux.Unbind(func(*gldap.ResponseWriter, *gldap.Request) {})
	if err != nil {
		t.Fatalf("mux unbind: %v", err)
	}

	// The free port is released before the server listens on it, so
	// another process can take it first. Try again on another port.
	const attempts = 5
	for range attempts {
		url, err := runServer(t, mux)
		if err == nil {
			return url
		}
		t.Logf("start LDAP server: %v", err)
	}
	t.Fatalf("LDAP server did not start after %d attempts", attempts)
	return ""
}

// runServer runs a gldap server for mux on a free port, and returns its
// ldap:// URL once it is ready, or the error if it fails to start.
func runServer(t *testing.T, mux *gldap.Mux) (string, error) {
	s, err := gldap.NewServer()
	if err != nil {
		return "", err
	}
	t.Cleanup(func() { _ = s.Stop() })
	err = s.Router(mux)
	if err != nil {
		return "", err
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run(addr) }()
	for range 100 {
		select {
		case err := <-runErr:
			return "", err
		default:
		}
		if s.Ready() {
			return "ldap://" + addr, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return "", errors.New("gldap server not ready")
}

// Update changes the server's fixture with fn.
func (s *Server) Update(fn func(*Fixture)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.fix)
}

// Searches returns the searches the server has received.
func (s *Server) Searches() []Search {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.searches)
}

func (s *Server) search(t *testing.T) gldap.HandlerFunc {
	return func(w *gldap.ResponseWriter, r *gldap.Request) {
		done := r.NewSearchDoneResponse()
		defer func() { _ = w.Write(done) }()

		msg, err := r.GetSearchMessage()
		if err != nil {
			t.Errorf("get search message: %v", err)
			done.SetResultCode(gldap.ResultOperationsError)
			return
		}

		s.mu.Lock()
		defer s.mu.Unlock()
		s.searches = append(s.searches, Search{Base: msg.BaseDN, Scope: msg.Scope, Filter: msg.Filter})

		if msg.Scope == gldap.BaseObject {
			// A search of one entry. DNs compare without regard to
			// case, as in Active Directory.
			code := gldap.ResultSuccess
			for dn, c := range s.fix.BaseObjectCodes {
				if strings.EqualFold(dn, msg.BaseDN) {
					code = c
				}
			}
			if code == gldap.ResultSuccess && strings.Contains(msg.Filter, "objectClass=group") {
				for _, g := range s.fix.Groups {
					if strings.EqualFold(g.DN, msg.BaseDN) {
						_ = w.Write(r.NewSearchResponseEntry(g.DN))
					}
				}
			}
			done.SetResultCode(code)
			return
		}

		var results []Entry
		switch {
		case strings.Contains(msg.Filter, "objectClass=group"):
			results = s.fix.Groups
		case strings.Contains(msg.Filter, "objectClass=computer"):
			results = s.fix.Devices
		case strings.Contains(msg.Filter, "objectCategory=person"):
			results = s.fix.Users
		default:
			t.Logf("unhandled filter: %s", msg.Filter)
		}
		for _, e := range changedSince(results, msg.Filter) {
			resp := r.NewSearchResponseEntry(e.DN)
			for name, vals := range e.Attrs {
				resp.AddAttribute(name, vals)
			}
			_ = w.Write(resp)
		}
		done.SetResultCode(gldap.ResultSuccess)
	}
}

// changedSince returns the entries that match the whenChanged>= term of
// filter, or all of them if filter has none. Entries without whenChanged
// always match.
func changedSince(entries []Entry, filter string) []Entry {
	m := whenChangedTerm.FindStringSubmatch(filter)
	if m == nil {
		return entries
	}
	var matched []Entry
	for _, e := range entries {
		wc := e.Attrs["whenChanged"]
		// The timestamps have the same fixed layout, so they compare
		// as strings.
		if len(wc) == 0 || wc[0] >= m[1] {
			matched = append(matched, e)
		}
	}
	return matched
}

var whenChangedTerm = regexp.MustCompile(`\(whenChanged>=([0-9]{14}\.0Z)\)`)
