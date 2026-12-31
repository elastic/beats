// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package activedirectory

import (
	"context"
	"errors"
	"net"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
	"github.com/jimlambrt/gldap"

	"github.com/elastic/beats/v7/x-pack/filebeat/input/entityanalytics/provider/activedirectory/testactivedirectory"
)

func TestConnectBindTimeoutClosesConnection(t *testing.T) {
	setRequestTimeout(t, 100*time.Millisecond)
	srv := startSilentServer(t)

	done := make(chan error, 1)
	go func() {
		_, release, err := connect(t.Context(), "ldap://"+srv.addr, "cn=admin", "pass", nil, nil)
		if err == nil {
			release()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("connect to a server that never answers succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("bind did not time out")
	}
	select {
	case <-srv.closed:
	case <-time.After(5 * time.Second):
		t.Error("connection was not closed after the bind failed")
	}
}

// setRequestTimeout sets requestTimeout to d for the duration of the test.
func setRequestTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := requestTimeout
	requestTimeout = d
	t.Cleanup(func() { requestTimeout = old })
}

// queries are the exported LDAP queries. term is a part of the filter of
// the query's search for its entities that the query's other searches do
// not have.
var queries = []struct {
	name string
	term string
	call func(ctx context.Context, url string, base *ldap.DN) error
}{
	{
		name: "GetDetails",
		term: "objectCategory=person",
		call: func(ctx context.Context, url string, base *ldap.DN) error {
			_, err := GetDetails(ctx, "(&(objectCategory=person)(objectClass=user))", url, "cn=admin", "pass", base, time.Time{}, nil, nil, 0, nil, nil, "user")
			return err
		},
	},
	{
		name: "GetEmptyGroups",
		term: "!(member=*)",
		call: func(ctx context.Context, url string, base *ldap.DN) error {
			_, err := GetEmptyGroups(ctx, url, "cn=admin", "pass", base, time.Time{}, nil, 0, nil, nil)
			return err
		},
	},
}

var testBase = mustParseDN("DC=example,DC=com")

func mustParseDN(dn string) *ldap.DN {
	base, err := ldap.ParseDN(dn)
	if err != nil {
		panic(err)
	}
	return base
}

func TestCancelled(t *testing.T) {
	for _, q := range queries {
		// With ldap://, the bind is in flight when ctx is cancelled. With
		// ldaps://, the TLS handshake is: the server never answers the
		// client hello.
		for _, scheme := range []string{"ldap", "ldaps"} {
			t.Run(q.name+"_"+scheme, func(t *testing.T) {
				srv := startSilentServer(t)
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				go func() { done <- q.call(ctx, scheme+"://"+srv.addr, testBase) }()
				// Cancel once the first request has reached the server.
				select {
				case <-srv.read:
				case <-time.After(5 * time.Second):
					t.Fatal("server received no request")
				}
				cancel()
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Errorf("%s error = %v; want it to wrap context.Canceled", q.name, err)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("%s did not return after cancellation", q.name)
				}
				select {
				case <-srv.closed:
				case <-time.After(5 * time.Second):
					t.Error("connection was not closed after cancellation")
				}
			})
		}
	}
}

func TestAlreadyCancelled(t *testing.T) {
	for _, q := range queries {
		t.Run(q.name, func(t *testing.T) {
			srv := startSilentServer(t)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			err := q.call(ctx, "ldap://"+srv.addr, testBase)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("%s error = %v; want it to wrap context.Canceled", q.name, err)
			}

			// Connections are accepted in order, so any connection the
			// query made is accepted before our probe connection.
			var d net.Dialer
			c, err := d.DialContext(t.Context(), "tcp", srv.addr)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer func() { _ = c.Close() }()
			probe := c.LocalAddr().String()
			var made int
			for {
				select {
				case addr := <-srv.accepted:
					if addr == probe {
						if made != 0 {
							t.Errorf("%s with a cancelled context made %d connections; want 0", q.name, made)
						}
						return
					}
					made++
				case <-time.After(5 * time.Second):
					t.Fatal("server did not accept the probe connection")
				}
			}
		})
	}
}

// silentServer is a TCP server that accepts connections and reads from
// them without ever answering.
type silentServer struct {
	addr string

	read     chan struct{} // closed when the server first reads data
	accepted chan string   // receives each accepted client's address
	closed   chan struct{} // receives a value each time a client closes
}

// silentServerBuffer is the capacity of the accepted and closed channels.
// The server blocks once a channel is full, so a test may make at most
// this many connections without draining them.
const silentServerBuffer = 16

func startSilentServer(t *testing.T) *silentServer {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv := &silentServer{
		addr:     ln.Addr().String(),
		read:     make(chan struct{}),
		accepted: make(chan string, silentServerBuffer),
		closed:   make(chan struct{}, silentServerBuffer),
	}
	var once sync.Once
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.accepted <- conn.RemoteAddr().String()
			go func() {
				defer func() { _ = conn.Close() }()
				buf := make([]byte, 512)
				for {
					_, err := conn.Read(buf)
					if err != nil {
						srv.closed <- struct{}{}
						return
					}
					once.Do(func() { close(srv.read) })
				}
			}()
		}
	}()
	return srv
}

func TestSearchPagesByDefault(t *testing.T) {
	var (
		mu    sync.Mutex
		sizes []uint32
	)
	// Answer the first page with one group and a cookie, and the second
	// with another group and no cookie. An unpaged search fails, as it
	// does in Active Directory for more than MaxPageSize entries.
	url := startGLDAP(t, func(w *gldap.ResponseWriter, r *gldap.Request) {
		done := r.NewSearchDoneResponse()
		defer func() { _ = w.Write(done) }()
		msg, err := r.GetSearchMessage()
		if err != nil {
			done.SetResultCode(gldap.ResultOperationsError)
			return
		}
		var paging *gldap.ControlPaging
		for _, c := range msg.Controls {
			if p, ok := c.(*gldap.ControlPaging); ok {
				paging = p
			}
		}
		if paging == nil {
			done.SetResultCode(gldap.ResultSizeLimitExceeded)
			return
		}
		mu.Lock()
		sizes = append(sizes, paging.PagingSize)
		mu.Unlock()

		cn := "first"
		resp := &gldap.ControlPaging{Cookie: []byte("next")}
		if string(paging.Cookie) == "next" {
			cn = "second"
			resp.Cookie = nil
		}
		dn := "CN=" + cn + ",DC=example,DC=com"
		_ = w.Write(r.NewSearchResponseEntry(dn, gldap.WithAttributes(map[string][]string{
			"distinguishedName": {dn},
		})))
		done.SetControls(resp)
		done.SetResultCode(gldap.ResultSuccess)
	})

	got, err := GetEmptyGroups(t.Context(), url, "cn=admin", "pass", testBase, time.Time{}, nil, 0, nil, nil)
	if err != nil {
		t.Fatalf("GetEmptyGroups: %v", err)
	}
	var ids []string
	for _, e := range got {
		ids = append(ids, e.ID)
	}
	slices.Sort(ids)
	want := []string{"CN=first,DC=example,DC=com", "CN=second,DC=example,DC=com"}
	if !slices.Equal(ids, want) {
		t.Errorf("GetEmptyGroups IDs = %q; want %q", ids, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sizes) != 2 {
		t.Errorf("server received %d pages; want 2", len(sizes))
	}
	for i, size := range sizes {
		if size != defaultPagingSize {
			t.Errorf("page %d paging size = %d; want %d", i, size, defaultPagingSize)
		}
	}
}

// TestConnectionReleased checks that a completed query leaves no client
// goroutines running.
func TestConnectionReleased(t *testing.T) {
	url := startGLDAP(t, nil)
	before := runtime.NumGoroutine()
	for range 3 {
		_, err := GetEmptyGroups(t.Context(), url, "cn=admin", "pass", testBase, time.Time{}, nil, 0, nil, nil)
		if err != nil {
			t.Fatalf("GetEmptyGroups: %v", err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		buf := make([]byte, 1<<16)
		t.Errorf("%d goroutines after three queries; want at most %d as before\n%s", n, before, buf[:runtime.Stack(buf, true)])
	}
}

// startGLDAP runs an LDAP server on a free port and returns its ldap://
// URL. The server accepts any bind and handles searches with search, or
// answers them with no entries if search is nil.
func startGLDAP(t *testing.T, search gldap.HandlerFunc) string {
	t.Helper()
	if search == nil {
		search = func(w *gldap.ResponseWriter, r *gldap.Request) {
			done := r.NewSearchDoneResponse()
			done.SetResultCode(gldap.ResultSuccess)
			_ = w.Write(done)
		}
	}
	return testactivedirectory.StartHandlerServer(t, search)
}

// TestSearchScope checks that the entity and empty group searches stay
// within a base DN that names a container, and are limited to members of
// a base DN that names a group.
func TestSearchScope(t *testing.T) {
	admins := testactivedirectory.NewEntry("Admins", "20260101120000.0Z")
	admins.DN = "CN=Admins,CN=Users,DC=example,DC=com"
	for _, test := range []struct {
		name       string
		base       *ldap.DN
		wantBase   string
		wantFilter string // The memberOf term, if any.
	}{
		{
			name:     "container",
			base:     mustParseDN("CN=Users,DC=example,DC=com"),
			wantBase: "cn=Users,dc=example,dc=com",
		},
		{
			name:       "group",
			base:       mustParseDN("CN=Admins,CN=Users,DC=example,DC=com"),
			wantBase:   "dc=example,dc=com",
			wantFilter: "(memberOf:1.2.840.113556.1.4.1941:=cn=Admins,cn=Users,dc=example,dc=com)",
		},
	} {
		for _, q := range queries {
			t.Run(test.name+"_"+q.name, func(t *testing.T) {
				srv := testactivedirectory.StartServer(t, testactivedirectory.Fixture{Groups: []testactivedirectory.Entry{admins}})
				err := q.call(t.Context(), srv.URL, test.base)
				if err != nil {
					t.Fatalf("%s: %v", q.name, err)
				}

				searches := srv.Searches()
				i := slices.IndexFunc(searches, func(s testactivedirectory.Search) bool { return strings.Contains(s.Filter, q.term) })
				if i < 0 {
					t.Fatalf("no entity search; searches: %v", searches)
				}
				got := searches[i]
				if got.Base != test.wantBase {
					t.Errorf("search base = %q; want %q", got.Base, test.wantBase)
				}
				switch {
				case test.wantFilter == "" && strings.Contains(got.Filter, "memberOf"):
					t.Errorf("search filter = %q; want no memberOf term", got.Filter)
				case test.wantFilter != "" && !strings.Contains(got.Filter, test.wantFilter):
					t.Errorf("search filter = %q; want memberOf term %q", got.Filter, test.wantFilter)
				}
			})
		}
	}
}

// TestGroupCheckError checks that an error checking whether the base DN
// names a group fails the query, unless the DN does not exist.
func TestGroupCheckError(t *testing.T) {
	const dn = "CN=Admins,DC=example,DC=com"
	base := mustParseDN(dn)
	for _, test := range []struct {
		name    string
		code    int
		wantErr bool
	}{
		{name: "busy", code: gldap.ResultBusy, wantErr: true},
		{name: "no_such_object", code: gldap.ResultNoSuchObject, wantErr: false},
	} {
		for _, q := range queries {
			t.Run(test.name+"_"+q.name, func(t *testing.T) {
				srv := testactivedirectory.StartServer(t, testactivedirectory.Fixture{
					Users:           []testactivedirectory.Entry{testactivedirectory.NewEntry("alice", "20260101120000.0Z")},
					BaseObjectCodes: map[string]int{dn: test.code},
				})
				err := q.call(t.Context(), srv.URL, base)
				if (err != nil) != test.wantErr {
					t.Fatalf("%s error = %v; want error %t", q.name, err, test.wantErr)
				}
				if test.wantErr {
					return
				}
				// A DN that does not exist is not a group, so the base DN
				// is searched as it is.
				if !slices.ContainsFunc(srv.Searches(), func(s testactivedirectory.Search) bool {
					return strings.Contains(s.Filter, q.term) && strings.EqualFold(s.Base, dn)
				}) {
					t.Errorf("no entity search of %q; searches: %v", dn, srv.Searches())
				}
			})
		}
	}
}

func TestHostPort(t *testing.T) {
	for _, test := range []struct {
		url  string
		port string
		want string
	}{
		{url: "ldap://example.com", port: "389", want: "example.com:389"},
		{url: "ldaps://example.com:1636", port: "636", want: "example.com:1636"},
		{url: "ldap://[::1]", port: "389", want: "[::1]:389"},
		{url: "ldap://[::1]:1389", port: "389", want: "[::1]:1389"},
	} {
		u, err := url.Parse(test.url)
		if err != nil {
			t.Errorf("parse %q: %v", test.url, err)
			continue
		}
		if got := hostPort(u, test.port); got != test.want {
			t.Errorf("hostPort(%q, %q) = %q; want %q", test.url, test.port, got, test.want)
		}
	}
}

// TestDialSchemes checks that dial uses each scheme's transport and default
// port, as ldap.DialURL does.
func TestDialSchemes(t *testing.T) {
	ldapSrv := startSilentServer(t)
	_, port, err := net.SplitHostPort(ldapSrv.addr)
	if err != nil {
		t.Fatalf("split %q: %v", ldapSrv.addr, err)
	}
	conn, err := dial(t.Context(), "ldap://127.0.0.1:"+port, nil, nil)
	if err != nil {
		t.Fatalf("dial ldap: %v", err)
	}
	_ = conn.Close()

	// ldapi takes the socket path from the URL path, which cannot hold a
	// Windows path with a drive letter. Active Directory does not serve
	// ldapi, so only check it elsewhere.
	if runtime.GOOS != "windows" {
		sock := filepath.Join(t.TempDir(), "ldapi.sock")
		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "unix", sock)
		if err != nil {
			t.Fatalf("listen on %s: %v", sock, err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		conn, err := dial(t.Context(), (&url.URL{Scheme: "ldapi", Path: sock}).String(), nil, nil)
		if err != nil {
			t.Errorf("dial ldapi: %v", err)
		} else {
			_ = conn.Close()
		}
	}

	_, err = dial(t.Context(), "bogus://127.0.0.1", nil, nil)
	if err == nil || !strings.Contains(err.Error(), `unknown scheme "bogus"`) {
		t.Errorf("dial bogus scheme error = %v; want unknown scheme", err)
	}
}

// TestGetDetailsChangedGroupMembersHaveAllGroups checks that a user found
// because one of its groups changed lists all its groups.
func TestGetDetailsChangedGroupMembersHaveAllGroups(t *testing.T) {
	// Alice changed before since, so only the search for members of
	// changed groups finds her, and only group two has changed.
	alice := testactivedirectory.NewEntry("alice", "20260101100000.0Z")
	alice.Attrs["memberOf"] = []string{"cn=one,dc=example,dc=com", "cn=two,dc=example,dc=com"}
	srv := testactivedirectory.StartServer(t, testactivedirectory.Fixture{
		Users: []testactivedirectory.Entry{alice},
		Groups: []testactivedirectory.Entry{
			testactivedirectory.NewEntry("one", "20260101110000.0Z"),
			testactivedirectory.NewEntry("two", "20260601120000.0Z"),
		},
	})
	since := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	got, err := GetDetails(t.Context(), "(&(objectCategory=person)(objectClass=user))", srv.URL, "cn=admin", "pass", testBase, since, nil, nil, 0, nil, nil, "user")
	if err != nil {
		t.Fatalf("GetDetails: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d users; want alice only: %v", len(got), got)
	}
	if len(got[0].Groups) != 2 {
		t.Errorf("alice has %d groups after a group change; want 2: %v", len(got[0].Groups), got[0].Groups)
	}
}
