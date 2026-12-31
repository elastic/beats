// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// Package activedirectory provides Active Directory user and group query support.
package activedirectory

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"
)

var (
	ErrInvalidDistinguishedName = errors.New("invalid base distinguished name")
	ErrGroups                   = errors.New("failed to get group details")
	ErrUsers                    = errors.New("failed to get user details")
)

// parsedBaseDN holds the result of parsing a base DN for potential group components.
type parsedBaseDN struct {
	// containerBaseDN is the container portion of the DN (OU/DC components).
	containerBaseDN string
	// potentialGroupDNs are CN components that might be groups (need validation).
	potentialGroupDNs []string
	// originalBaseDN is the original base DN string.
	originalBaseDN string
}

// parseBaseDN analyzes a distinguished name and separates potential group (CN)
// components from container components (OU, DC). CN components that appear
// before container components are extracted as potential group references
// that need to be validated against LDAP.
//
// For example, given:
//
//	CN=Admin Users,OU=Groups,DC=example,DC=com
//
// This returns:
//   - containerBaseDN: "OU=Groups,DC=example,DC=com" (the container path)
//   - potentialGroupDNs: ["CN=Admin Users,OU=Groups,DC=example,DC=com"]
//
// The potential groups must be validated with validateGroupDNs() to confirm
// they are actually groups (objectClass=group) and not containers.
func parseBaseDN(base *ldap.DN) parsedBaseDN {
	result := parsedBaseDN{}
	if base == nil || len(base.RDNs) == 0 {
		return result
	}

	result.originalBaseDN = base.String()

	// Find where container components (OU, DC) start.
	// CN components before containers are treated as potential group references.
	containerStart := -1
	for i, rdn := range base.RDNs {
		if len(rdn.Attributes) == 0 {
			continue
		}
		attrType := strings.ToUpper(rdn.Attributes[0].Type)
		if attrType == "OU" || attrType == "DC" {
			containerStart = i
			break
		}
	}

	// If no container components found, or CN components don't precede them,
	// use the base DN as-is.
	if containerStart <= 0 {
		result.containerBaseDN = result.originalBaseDN
		return result
	}

	// Extract potential group DNs (CN components before container start).
	for i := 0; i < containerStart; i++ {
		rdn := base.RDNs[i]
		if len(rdn.Attributes) == 0 {
			continue
		}
		attrType := strings.ToUpper(rdn.Attributes[0].Type)
		if attrType == "CN" {
			// Build the full DN for this potential group by including it
			// and all RDNs after it (the container path).
			groupRDNs := base.RDNs[i:]
			groupDN := &ldap.DN{RDNs: groupRDNs}
			result.potentialGroupDNs = append(result.potentialGroupDNs, groupDN.String())
		}
	}

	// Build the container base DN (starting from first OU or DC).
	containerRDNs := base.RDNs[containerStart:]
	containerBase := &ldap.DN{RDNs: containerRDNs}
	result.containerBaseDN = containerBase.String()

	return result
}

// validateGroupDNs queries LDAP to verify which of the potential group DNs
// are actually groups (objectClass=group) vs containers or other object types.
// Returns only the DNs that are confirmed to be groups. A DN that does not
// exist is not a group. Any other search error is returned: treating it as
// "not a group" would search the wrong scope, and a full sync would then
// report the entities it missed as deleted.
func validateGroupDNs(conn *ldap.Conn, potentialGroupDNs []string) ([]string, error) {
	if len(potentialGroupDNs) == 0 {
		return nil, nil
	}

	var confirmedGroups []string
	for _, dn := range potentialGroupDNs {
		// Query LDAP to check if this DN is a group.
		srch := &ldap.SearchRequest{
			BaseDN:       dn,
			Scope:        ldap.ScopeBaseObject, // Only check this specific object
			DerefAliases: ldap.NeverDerefAliases,
			SizeLimit:    1,
			TimeLimit:    0,
			TypesOnly:    false,
			Filter:       "(objectClass=group)",
			Attributes:   []string{"objectClass"},
			Controls:     nil,
		}

		result, err := conn.Search(srch)
		if ldap.IsErrorWithCode(err, ldap.LDAPResultNoSuchObject) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("check whether %s is a group: %w", dn, err)
		}

		// If we got a result, this DN is a group.
		if len(result.Entries) > 0 {
			confirmedGroups = append(confirmedGroups, dn)
		}
	}

	return confirmedGroups, nil
}

// searchScope returns the base DN to search under base, and a filter that
// limits the search to members of the groups named in base, if there are
// any. When base names a group, the search is of the container holding
// the group, filtered to the group's members. Groups are leaf objects in
// LDAP, so they don't contain their members as children in the directory
// tree. Otherwise the search is of base itself, which handles containers
// like CN=Users, and the filter is empty.
func searchScope(conn *ldap.Conn, base *ldap.DN) (baseDN, memberOfFilter string, err error) {
	parsed := parseBaseDN(base)
	confirmedGroups, err := validateGroupDNs(conn, parsed.potentialGroupDNs)
	if err != nil {
		return "", "", err
	}
	if len(confirmedGroups) == 0 {
		return parsed.originalBaseDN, "", nil
	}
	return parsed.containerBaseDN, buildMemberOfFilter(confirmedGroups), nil
}

// buildMemberOfFilter creates an LDAP memberOf filter from a list of group DNs.
// Returns an empty string if no groups are provided.
//
// Use the LDAP_MATCHING_RULE_IN_CHAIN matching rule (OID 1.2.840.113556.1.4.1941)
// to resolve nested membership at query time.
//
// See:
//   - https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-adts/4e638665-f466-4597-93c4-12f2ebfabab5
//   - https://learn.microsoft.com/en-us/windows/win32/adsi/search-filter-syntax
//   - https://ldapwiki.com/wiki/Wiki.jsp?page=LDAP_MATCHING_RULE_IN_CHAIN
func buildMemberOfFilter(groupDNs []string) string {
	if len(groupDNs) == 0 {
		return ""
	}

	if len(groupDNs) == 1 {
		return "(memberOf:1.2.840.113556.1.4.1941:=" + ldap.EscapeFilter(groupDNs[0]) + ")"
	}

	// Multiple groups: use OR filter.
	var parts []string
	for _, dn := range groupDNs {
		parts = append(parts, "(memberOf:1.2.840.113556.1.4.1941:="+ldap.EscapeFilter(dn)+")")
	}
	return "(|" + strings.Join(parts, "") + ")"
}

// Entry is an Active Directory entry with associated group membership.
// For user entries, User holds the entity attributes. For device
// (computer) entries, Device holds the entity attributes. For
// empty-group entries, Group holds the group attributes. Groups holds
// resolved group memberships for user and device entries.
type Entry struct {
	ID          string         `json:"id"`
	User        map[string]any `json:"user,omitempty"`
	Device      map[string]any `json:"device,omitempty"`
	Group       map[string]any `json:"group,omitempty"`
	Groups      []any          `json:"groups,omitempty"`
	WhenChanged time.Time      `json:"whenChanged"`
}

// GetDetails returns all the users in the Active directory with the provided base
// on the host at the LDAP URL addr (ldap://, ldaps://, ldapi:// or cldap://).
// Group membership details are collected and added to the returned documents. If
// the group query fails, the user details query will still be attempted, but
// a non-nil error indicating the failure will be returned. If since is non-zero
// only records with whenChanged since that time will be returned. since is
// expected to be configured in a time zone the Active Directory server will
// understand, most likely UTC.
//
// query is a complete LDAP query used to identify users, which may include
// computers, for example (&(objectCategory=person)(objectClass=user)) for human
// users or (&(objectClass=computer)(objectClass=user)) for computers. When
// since is a non-zero time.Time, the query will be conjugated with
// (whenChanged>="<SINCETIME>") into a new query.
//
// If the base DN contains group (CN) components along with container (OU/DC)
// components, the search will automatically extract the group DNs and add
// memberOf filters to find users who are members of those groups. This is
// necessary because groups are leaf objects in LDAP and don't contain users
// as children in the directory tree hierarchy.
//
// entTyp controls which Entry field receives the entity attributes:
// "user" populates Entry.User, "device" populates Entry.Device.
//
// The connection is closed when ctx is done, and the returned error then
// wraps ctx.Err().
func GetDetails(ctx context.Context, query, addr, user, pass string, base *ldap.DN, since time.Time, userAttrs, grpAttrs []string, pagingSize uint32, dialer *net.Dialer, tlsconfig *tls.Config, entTyp string) (_ []Entry, err error) {
	defer func() { err = withContextErr(ctx, err) }()

	switch entTyp {
	case "user", "device":
	default:
		return nil, fmt.Errorf("invalid entity type: %q", entTyp)
	}
	if base == nil || len(base.RDNs) == 0 {
		return nil, fmt.Errorf("%w: no path", ErrInvalidDistinguishedName)
	}

	conn, release, err := connect(ctx, addr, user, pass, dialer, tlsconfig)
	if err != nil {
		return nil, err
	}
	defer release()

	var errs []error

	// Format update epoch moment.
	var sinceFmtd string
	if !since.IsZero() {
		const denseTimeLayout = "20060102150405.0Z" // Differs from the const below in resolution and behaviour.
		sinceFmtd = since.Format(denseTimeLayout)
	}

	baseDN, memberOfFilter, err := searchScope(conn, base)
	if err != nil {
		return nil, err
	}

	// Get groups in the directory. Get all groups independent of the
	// since parameter as they may not have changed for changed users.
	var groups directory
	grps, err := search(conn, baseDN, "(objectClass=group)", grpAttrs, pagingSize)
	if err != nil {
		// Allow continuation if groups query fails, but warn.
		errs = []error{fmt.Errorf("%w: %w", ErrGroups, err)}
		groups.Entries = entries{}
	} else {
		groups = collate(grps, nil, "")
	}

	// Get users in the directory...
	// Build the user filter by combining the base query with any group
	// membership filter (from CN components in base DN) and time filter.
	userFilter := query
	if memberOfFilter != "" {
		userFilter = "(&" + query + memberOfFilter + ")"
	}
	if sinceFmtd != "" {
		userFilter = "(&" + userFilter + "(whenChanged>=" + sinceFmtd + "))"
	}
	usrs, err := search(conn, baseDN, userFilter, userAttrs, pagingSize)
	if err != nil {
		errs = append(errs, fmt.Errorf("%w: %w", ErrUsers, err))
		return nil, errors.Join(errs...)
	}
	// ...and apply group membership.
	users := collate(usrs, groups.Entries, entTyp)

	// Also collect users that are members of groups that have changed.
	if sinceFmtd != "" {
		grps, err := search(conn, baseDN, "(&(objectClass=group)(whenChanged>="+sinceFmtd+"))", grpAttrs, pagingSize)
		if err != nil {
			// Allow continuation if groups query fails, but warn.
			errs = append(errs, fmt.Errorf("failed to collect changed groups: %w: %w", ErrGroups, err))
		} else {
			changedGroups := collate(grps, nil, "")

			// Get users of the changed groups
			var modGrps []string
			for _, e := range changedGroups.Entries {
				dn, ok := e["distinguishedName"].(string)
				if !ok {
					continue
				}
				modGrps = append(modGrps, dn)
			}
			if len(modGrps) != 0 {
				for i, u := range modGrps {
					// Use the LDAP_MATCHING_RULE_IN_CHAIN matching rule
					// (OID 1.2.840.113556.1.4.1941) to resolve nested
					// membership at query time.
					modGrps[i] = "(memberOf:1.2.840.113556.1.4.1941:=" + ldap.EscapeFilter(u) + ")"
				}
				changedGrpFilter := "(&" + query + "(|" + strings.Join(modGrps, "") + "))"
				// Also include the base DN membership filter if present.
				if memberOfFilter != "" {
					changedGrpFilter = "(&" + changedGrpFilter + memberOfFilter + ")"
				}
				usrs, err := search(conn, baseDN, changedGrpFilter, userAttrs, pagingSize)
				if err != nil {
					errs = append(errs, fmt.Errorf("failed to collect users of changed groups%w: %w", ErrUsers, err))
				} else {
					// ...and apply group membership, inserting into users
					// if not present. Members of changed groups are listed
					// with all their groups, not only the changed ones.
					for dn, u := range collate(usrs, groups.Entries, entTyp).Entries {
						_, ok := users.Entries[dn]
						if ok {
							continue
						}
						users.Entries[dn] = u
					}
				}
			}
		}
	}

	// Assemble into a set of documents.
	docs := make([]Entry, 0, len(users.Entries))
	for id, u := range users.Entries {
		attrs := u[entTyp].(map[string]any)
		var groups []any
		switch g := u["groups"].(type) {
		case nil:
		case []any:
			// Do not bother concretising these.
			groups = g
		}
		e := Entry{ID: id, Groups: groups, WhenChanged: whenChanged(attrs, groups)}
		switch entTyp {
		case "user":
			e.User = attrs
		case "device":
			e.Device = attrs
		default:
			panic("unreachable")
		}
		docs = append(docs, e)
	}
	return docs, errors.Join(errs...)
}

// GetEmptyGroups returns groups that have no direct members from the
// Active Directory at the LDAP URL addr. The search is scoped as in
// GetDetails: if base names a group, only groups that are nested members of
// it are returned. If since is non-zero, only groups with whenChanged since
// that time are returned. Each returned Entry has Group set to the group's
// attributes and User set to nil.
//
// The connection is closed when ctx is done, and the returned error then
// wraps ctx.Err().
func GetEmptyGroups(ctx context.Context, addr, user, pass string, base *ldap.DN, since time.Time, grpAttrs []string, pagingSize uint32, dialer *net.Dialer, tlsconfig *tls.Config) (_ []Entry, err error) {
	defer func() { err = withContextErr(ctx, err) }()

	if base == nil || len(base.RDNs) == 0 {
		return nil, fmt.Errorf("%w: no path", ErrInvalidDistinguishedName)
	}

	conn, release, err := connect(ctx, addr, user, pass, dialer, tlsconfig)
	if err != nil {
		return nil, err
	}
	defer release()

	baseDN, memberOfFilter, err := searchScope(conn, base)
	if err != nil {
		return nil, err
	}

	filter := "(objectClass=group)(!(member=*))" + memberOfFilter
	if !since.IsZero() {
		const denseTimeLayout = "20060102150405.0Z"
		filter += "(whenChanged>=" + since.Format(denseTimeLayout) + ")"
	}
	filter = "(&" + filter + ")"

	result, err := search(conn, baseDN, filter, grpAttrs, pagingSize)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrGroups, err)
	}

	groups := collate(result, nil, "")
	docs := make([]Entry, 0, len(groups.Entries))
	for _, g := range groups.Entries {
		dn, _ := g["distinguishedName"].(string)
		wc, _ := g["whenChanged"].(time.Time)
		docs = append(docs, Entry{ID: dn, Group: g, WhenChanged: wc})
	}
	return docs, nil
}

// withContextErr returns err wrapped with ctx.Err() if ctx is done, so
// callers can tell that a failure was caused by cancellation.
func withContextErr(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil || errors.Is(err, ctx.Err()) {
		return err
	}
	return fmt.Errorf("%w: %w", ctx.Err(), err)
}

// connect dials addr and binds as user. Each request on the returned
// connection times out after requestTimeout, and the connection is closed
// when ctx is done. The caller must call release when it has finished with
// the connection. The connection is closed if the bind fails, and no
// connection is made if ctx is already done.
func connect(ctx context.Context, addr, user, pass string, dialer *net.Dialer, tlsconfig *tls.Config) (conn *ldap.Conn, release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	conn, err = dial(ctx, addr, dialer, tlsconfig)
	if err != nil {
		return nil, nil, err
	}
	conn.SetTimeout(requestTimeout)
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })

	err = conn.Bind(user, pass)
	if err != nil {
		stop()
		_ = conn.Close()
		return nil, nil, err
	}
	// Close without an unbind request. go-ldap never completes an
	// unbind request, so with a request timeout set it would leave a
	// goroutine waiting for the timeout after every connection.
	return conn, func() {
		stop()
		_ = conn.Close()
	}, nil
}

// dial connects to the LDAP server at rawURL and starts the connection.
// It does what ldap.DialURL does, but the dial, and for ldaps the TLS
// handshake, is cancelled when ctx is done. The dial is also bounded by the
// dialer's timeout, which defaults to ldap.DefaultTimeout.
func dial(ctx context.Context, rawURL string, dialer *net.Dialer, tlsconfig *tls.Config) (*ldap.Conn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, ldap.NewError(ldap.ErrorNetwork, err)
	}
	if dialer == nil {
		dialer = &net.Dialer{Timeout: ldap.DefaultTimeout}
	}

	var c net.Conn
	switch u.Scheme {
	case "ldapi":
		path := u.Path
		if path == "" || path == "/" {
			path = "/var/run/slapd/ldapi"
		}
		c, err = dialer.DialContext(ctx, "unix", path)
	case "cldap":
		c, err = dialer.DialContext(ctx, "udp", hostPort(u, ldap.DefaultLdapPort))
	case "ldap":
		c, err = dialer.DialContext(ctx, "tcp", hostPort(u, ldap.DefaultLdapPort))
	case "ldaps":
		d := tls.Dialer{NetDialer: dialer, Config: tlsconfig}
		c, err = d.DialContext(ctx, "tcp", hostPort(u, ldap.DefaultLdapsPort))
	default:
		err = fmt.Errorf("unknown scheme %q", u.Scheme)
	}
	if err != nil {
		return nil, ldap.NewError(ldap.ErrorNetwork, err)
	}

	conn := ldap.NewConn(c, u.Scheme == "ldaps")
	conn.Start()
	return conn, nil
}

// hostPort returns the host and port of u, using port if u has none.
func hostPort(u *url.URL, port string) string {
	if p := u.Port(); p != "" {
		port = p
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// requestTimeout bounds each LDAP request, including each page of a paged
// search. It is longer than Active Directory's default MaxQueryDuration of
// 120s, so with the default policy a query the server gives up on returns
// the server's timeLimitExceeded error and not this timeout. It is a
// variable so tests can shorten it.
var requestTimeout = 3 * time.Minute

func whenChanged(user map[string]any, groups []any) time.Time {
	l, _ := user["whenChanged"].(time.Time)
	for _, g := range groups {
		g, ok := g.(map[string]any)
		if !ok {
			continue
		}
		gl, ok := g["whenChanged"].(time.Time)
		if !ok {
			continue
		}
		if gl.After(l) {
			l = gl
		}
	}
	return l
}

// search performs a paged LDAP filter search on conn at the LDAP base,
// with pagingSize entries in each page, or defaultPagingSize if pagingSize
// is zero. Active Directory rejects an unpaged search that matches more
// entries than its MaxPageSize, 1000 by default. See
// [ldap.Conn.SearchWithPaging] for details.
func search(conn *ldap.Conn, base, filter string, attrs []string, pagingSize uint32) (*ldap.SearchResult, error) {
	srch := &ldap.SearchRequest{
		BaseDN:       base,
		Scope:        ldap.ScopeWholeSubtree,
		DerefAliases: ldap.NeverDerefAliases,
		SizeLimit:    0,
		TimeLimit:    0,
		TypesOnly:    false,
		Filter:       filter,
		Attributes:   attrs,
		Controls:     nil,
	}
	if pagingSize == 0 {
		pagingSize = defaultPagingSize
	}
	return conn.SearchWithPaging(srch, pagingSize)
}

// defaultPagingSize is the page size used when none is configured.
const defaultPagingSize = 500

// entries is a set of LDAP entries keyed on the entities distinguished name
// and then the name of the attribute.
type entries map[string]map[string]any

type directory struct {
	Entries   entries  `json:"entries"`
	Referrals []string `json:"referrals"`
	Controls  []string `json:"controls"`
}

// collate renders an LDAP search result in to a map[string]any, annotating with
// group information if it is available. Fields with known types will be converted
// from strings to the known type.
// Also included in the returned map is the sets of referrals and controls.
// entTyp labels the entity attributes when group membership is being
// resolved (e.g. "user" or "device"); it is ignored when groups is nil.
func collate(resp *ldap.SearchResult, groups entries, entTyp string) directory {
	dir := directory{
		Entries: make(entries),
	}
	for _, e := range resp.Entries {
		u := make(map[string]any)
		m := u
		if groups != nil {
			m = map[string]any{entTyp: u}
		}
		for _, attr := range e.Attributes {
			val := entype(attr)
			u[attr.Name] = val
			if groups != nil && attr.Name == "memberOf" {
				switch val := val.(type) {
				case []string:
					if len(val) != 0 {
						grps := make([]any, 0, len(val))
						for _, n := range val {
							g, ok := groups[n]
							if !ok {
								continue
							}
							grps = append(grps, g)
						}
						if len(grps) != 0 {
							m["groups"] = grps
						}
					}

				case string:
					g, ok := groups[val]
					if ok {
						m["groups"] = []any{g}
					}
				}
			}
		}
		dir.Entries[e.DN] = m
	}

	// Do we want this information? If not, remove this stanza. If we
	// do, we should include the information in the Entries returned
	// by the exposed API.
	if len(resp.Referrals) != 0 {
		dir.Referrals = resp.Referrals
	}
	if len(resp.Controls) != 0 {
		dir.Controls = make([]string, 0, len(resp.Controls))
		for _, e := range resp.Controls {
			if e == nil {
				continue
			}
			dir.Controls = append(dir.Controls, e.String())
		}
	}

	return dir
}

// entype converts LDAP attributes with known types to their known type if
// possible, falling back to the string if not.
func entype(attr *ldap.EntryAttribute) any {
	if len(attr.Values) == 0 {
		return attr.Values
	}
	switch attr.Name {
	case "isCriticalSystemObject", "showInAdvancedViewOnly":
		if len(attr.Values) != 1 {
			return attr.Values
		}
		switch {
		case strings.EqualFold(attr.Values[0], "true"):
			return true
		case strings.EqualFold(attr.Values[0], "false"):
			return false
		default:
			return attr.Values[0]
		}
	case "whenCreated", "whenChanged", "dSCorePropagationData":
		var times []time.Time
		if len(attr.Values) > 1 {
			times = make([]time.Time, 0, len(attr.Values))
		}
		for _, v := range attr.Values {
			const denseTimeLayout = "20060102150405.999999999Z"
			t, err := time.Parse(denseTimeLayout, v)
			if err != nil {
				return attr.Values
			}
			if len(attr.Values) == 1 {
				return t
			}
			times = append(times, t)
		}
		return times
	case "accountExpires", "lastLogon", "lastLogonTimestamp", "pwdLastSet":
		var times []time.Time
		if len(attr.Values) > 1 {
			times = make([]time.Time, 0, len(attr.Values))
		}
		for _, v := range attr.Values {
			ts, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return attr.Values
			}
			// Check for special values of accountExpires.
			// See https://learn.microsoft.com/en-us/windows/win32/adschema/a-accountexpires.
			if attr.Name == "accountExpires" && (ts == 0 || ts == 0x7fff_ffff_ffff_ffff) {
				return v // Return the raw string instead of converting to time
			}
			if len(attr.Values) == 1 {
				return fromWindowsNT(ts)
			}
			times = append(times, fromWindowsNT(ts))
		}
		return times
	case "objectGUID", "objectSid":
		if len(attr.ByteValues) == 1 {
			return attr.ByteValues[0]
		}
		return attr.ByteValues
	}
	if len(attr.Values) == 1 {
		return attr.Values[0]
	}
	return attr.Values
}

// epochDelta is the unix epoch in ldap time.
const epochDelta = 116444736000000000

var unixEpoch = time.Date(1970, time.January, 1, 0, 0, 0, 0, time.UTC)

func fromWindowsNT(ts int64) time.Time {
	return unixEpoch.Add(time.Duration(ts-epochDelta) * 100)
}
