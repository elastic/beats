// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package httplog

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/elastic/beats/v7/x-pack/filebeat/input/internal/private"
	"github.com/elastic/beats/v7/x-pack/filebeat/otel"
)

const (
	// redacted replaces the value of a credential in a trace.
	redacted = "REDACTED"

	// unparsedBody is logged in place of a body that names a credential
	// field, but that cannot be parsed to mask the field's value.
	unparsedBody = "REDACTED: unparsed body containing credential field names"

	// unparsedQuery is logged in place of a query that cannot be parsed. It
	// contains no characters that need escaping, so the URL that holds it
	// stays well formed.
	unparsedQuery = "REDACTED-unparsed-query"
)

// masker masks the credentials in the headers that are logged. The zero value
// masks the known credential headers without any names from the caller.
type masker struct {
	// headers are the lower-case names of headers that the caller has
	// identified as carrying credentials.
	headers map[string]struct{}

	// secrets are secret values that are masked wherever they appear.
	// It is nil if there are none.
	secrets *secretSet
}

// newMasker returns a masker that also masks the values of the headers named
// in sensitive, ignoring case.
func newMasker(sensitive []string) masker {
	m := masker{headers: make(map[string]struct{}, len(sensitive))}
	for _, n := range sensitive {
		m.headers[strings.ToLower(n)] = struct{}{}
	}
	return m
}

// header returns a copy of h in which the values of sensitive headers are
// masked. The scheme of an Authorization or Proxy-Authorization value is kept
// if it is a well-known one. If no value is masked, h is returned.
func (m masker) header(h http.Header) http.Header {
	if len(h) == 0 {
		return h
	}
	got, changed, err := maskValues(h, m.withSecrets(m.headerValue))
	if err != nil {
		return http.Header{"Error": {"REDACTED: header redaction failed"}}
	}
	if !changed {
		return h
	}
	return got
}

func (m masker) headerValue(path []string, s string) (string, bool) {
	if len(path) == 0 {
		return "", false
	}
	if !m.sensitiveHeader(path[0]) {
		name := strings.ToLower(path[0])
		if name == "link" {
			return m.links(s)
		}
		if _, ok := urlHeaders[name]; ok {
			return m.urlValue(s)
		}
		return "", false
	}
	switch strings.ToLower(path[0]) {
	case "authorization", "proxy-authorization":
		scheme, _, ok := strings.Cut(s, " ")
		if _, known := authSchemes[strings.ToLower(scheme)]; ok && known {
			return scheme + " " + redacted, true
		}
	}
	return redacted, true
}

// authSchemes are the lower-case authentication schemes that remain visible
// in masked Authorization and Proxy-Authorization headers. Any other prefix
// is masked with the rest of the value, since it could be part of a secret.
var authSchemes = setOf(
	"apikey",
	"aws4-hmac-sha256",
	"basic",
	"bearer",
	"digest",
	"negotiate",
	"ntlm",
	"token",
)

func (m masker) sensitiveHeader(name string) bool {
	lower := strings.ToLower(name)
	if _, ok := m.headers[lower]; ok {
		return true
	}
	if _, ok := denyHeaders[lower]; ok {
		return true
	}
	if _, ok := safeHeaders[lower]; ok {
		return false
	}
	return otel.SensitiveName(name)
}

// safeHeaders are the lower-case names of headers that the otel classifier
// reports as sensitive, because their names contain the word code, but that
// carry error codes that are needed to diagnose a failure.
var safeHeaders = setOf(
	"x-error-code",
	"x-ms-error-code",
)

// urlHeaders are the lower-case names of headers whose value is a URL, which
// may carry credentials in its query or user info. Link is handled separately
// since it holds a list of URLs.
var urlHeaders = setOf(
	"content-location",
	"location",
	"referer",
)

// urlValue returns s with the credentials in its query parameters and user
// info masked, and reports whether it changed. A value that is not a URL is
// masked in full, since it cannot be checked.
func (m masker) urlValue(s string) (string, bool) {
	u, err := url.Parse(s)
	if err != nil {
		return redacted, true
	}
	query := m.query(u.RawQuery)
	if query == u.RawQuery && u.User == nil {
		return "", false
	}
	original, _ := m.url(u)
	return original, true
}

// links returns the value of a Link header with the credentials in the URLs
// between angle brackets masked, and reports whether it changed. A value with
// an unclosed bracket is masked in full.
func (m masker) links(s string) (string, bool) {
	var (
		out     strings.Builder
		changed bool
	)
	rest := s
	for {
		i := strings.IndexByte(rest, '<')
		if i < 0 {
			out.WriteString(rest)
			break
		}
		j := strings.IndexByte(rest[i:], '>')
		if j < 0 {
			return redacted, true
		}
		out.WriteString(rest[:i+1])
		inner := rest[i+1 : i+j]
		if masked, ok := m.urlValue(inner); ok {
			inner = masked
			changed = true
		}
		out.WriteString(inner)
		rest = rest[i+j:]
	}
	if !changed {
		return "", false
	}
	return out.String(), true
}

// denyHeaders are the lower-case names of headers whose values are always
// masked, in addition to those the caller names and those that the otel
// classifier reports as sensitive.
var denyHeaders = setOf(
	"authorization",
	"cookie",
	"proxy-authorization",
	"set-cookie",
	"x-api-key",
	"x-apikeys",
)

// url returns the string form of u and its query with credentials masked. The
// password and user name of any user info are masked.
func (m masker) url(u *url.URL) (original, query string) {
	c := *u
	c.RawQuery = m.query(u.RawQuery)
	if c.User != nil {
		if _, ok := c.User.Password(); ok {
			c.User = url.UserPassword(redacted, redacted)
		} else {
			c.User = url.User(redacted)
		}
	}
	return m.secrets.mask(c.String()), m.secrets.mask(c.RawQuery)
}

// query returns the raw query with the values of parameters named in
// queryNames masked. If no value is masked the query is returned as it was.
func (m masker) query(raw string) string {
	if raw == "" {
		return raw
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return unparsedQuery
	}
	got, changed, err := maskValues(q, m.withSecrets(func(path []string, _ string) (string, bool) {
		if len(path) == 0 {
			return "", false
		}
		_, ok := queryNames[normalised(path[0])]
		return redacted, ok
	}))
	if err != nil {
		return unparsedQuery
	}
	if !changed {
		return raw
	}
	return got.Encode()
}

// queryNames are the names of query parameters whose values are masked, in
// the form that normalised returns. The list is exact, so pagination cursors
// such as nextPageToken stay visible.
var queryNames = normalisedSetOf(
	"access_token",
	"api_key",
	"api_token",
	"assertion",
	"auth_token",
	"client_assertion",
	"client_key",
	"client_secret",
	"code_verifier",
	"id_token",
	"key",
	"passwd",
	"password",
	"private_key",
	"refresh_token",
	"secret",
	"secret_key",
	"session_token",
	"sig",
	"signature",
	"subscription_key",
	"token",
	"x-amz-security-token",
	"x-amz-signature",
	"x-goog-signature",
)

// body returns body with the values of the fields named in bodyNames masked
// at any depth, and the secrets that m holds masked wherever they appear.
// Form and JSON bodies, including newline-delimited and concatenated JSON, are
// parsed to do this, and are returned unchanged if no value is masked. A text
// body that is a form is masked as a form if it names a field. A form or JSON body that names a
// field, but that cannot be parsed, is replaced, unless it is plain text.
// Bodies of other types are returned as they are, apart from secrets.
func (m masker) body(contentType string, body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	named := namesField(body)
	if !named && m.secrets == nil {
		return body
	}
	// With secrets set, form and JSON bodies are always parsed, since a
	// secret may be escaped in the raw body but not in the parsed value.
	format := formatOf(contentType, body)
	switch format {
	case formBody:
		got, ok := maskForm(body, m.withSecrets(maskBodyValue))
		if ok {
			return m.text(got)
		}
	case plainFormBody:
		// Text that only looks like a form is written again as a form
		// only if a named field is masked, which maskForm does not do
		// for secrets, so prose that contains an equals sign stays
		// readable. Secrets are masked as text.
		got, ok := maskForm(body, maskBodyValue)
		if ok {
			return m.text(got)
		}
	case jsonBody:
		got, ok := maskJSON(body, m.withSecrets(maskBodyValue))
		if ok {
			return m.text(got)
		}
	}
	// Plain text that is not a form stays readable.
	if named && format != otherBody && format != plainFormBody {
		return []byte(unparsedBody)
	}
	return m.text(body)
}

// namesField reports whether body contains the name of any credential field,
// ignoring case, underscores and hyphens. The body is normalised once and
// searched for each name, which is acceptable because it is only done while
// tracing is enabled.
func namesField(body []byte) bool {
	plain := bytes.Map(normaliseRune, body)
	for n := range bodyNames {
		if bytes.Contains(plain, []byte(n)) {
			return true
		}
	}
	return false
}

type bodyFormat int

const (
	otherBody bodyFormat = iota
	formBody
	jsonBody

	// plainFormBody is a text/plain body that looks like a form. Some token
	// endpoints reply this way, and the oauth2 package reads such a reply as a
	// form.
	plainFormBody
)

// formatOf returns the format to parse a body as, from its declared content
// type and, if the type is missing or not a known one, from its content. A
// body that starts like a JSON document is treated as JSON even if it is
// declared as a form, and a plain text body that contains an equals sign is
// treated as a form.
func formatOf(contentType string, body []byte) bodyFormat {
	mt, _, _ := mime.ParseMediaType(contentType)
	t := bytes.TrimSpace(body)
	looksJSON := len(t) != 0 && (t[0] == '{' || t[0] == '[')
	switch {
	case mt == "application/x-www-form-urlencoded":
		if looksJSON {
			return jsonBody
		}
		return formBody
	case mt == "application/json", strings.HasSuffix(mt, "+json"),
		mt == "application/x-ndjson", mt == "application/ndjson", mt == "application/jsonl":
		return jsonBody
	case looksJSON:
		return jsonBody
	case mt == "" && bytes.Contains(t, []byte("=")):
		return formBody
	case mt == "text/plain" && bytes.Contains(t, []byte("=")):
		return plainFormBody
	}
	return otherBody
}

func maskForm(body []byte, fn valueMasker) ([]byte, bool) {
	q, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, false
	}
	got, changed, err := maskValues(q, fn)
	if err != nil {
		return nil, false
	}
	if !changed {
		return body, true
	}
	return []byte(got.Encode()), true
}

// A valueMasker decides whether to mask the string value at path, and returns
// the replacement if it does.
type valueMasker func(path []string, s string) (string, bool)

// withSecrets returns fn extended so that the secrets that m holds are masked
// within the value that fn returns, whether or not fn masked part of it.
func (m masker) withSecrets(fn valueMasker) valueMasker {
	if m.secrets == nil {
		return fn
	}
	return func(path []string, s string) (string, bool) {
		r, ok := fn(path, s)
		if !ok {
			r = s
		}
		masked := m.secrets.mask(r)
		return masked, ok || masked != r
	}
}

func maskJSON(body []byte, fn valueMasker) ([]byte, bool) {
	var (
		out     bytes.Buffer
		changed bool
	)
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	for {
		var v any
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false
		}
		got, ok, err := maskValues(v, fn)
		if err != nil {
			return nil, false
		}
		changed = changed || ok
		err = enc.Encode(got)
		if err != nil {
			return nil, false
		}
	}
	if !changed {
		return body, true
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), true
}

func maskBodyValue(path []string, _ string) (string, bool) {
	for _, p := range path {
		if _, ok := bodyNames[normalised(p)]; ok {
			return redacted, true
		}
	}
	return "", false
}

// bodyNames are the names of body fields whose values are masked, at any
// depth, in the form that normalised returns. The list is exact, so
// token_type and client_assertion_type stay visible.
var bodyNames = normalisedSetOf(
	"access_token",
	"api_key",
	"api_token",
	"assertion",
	"auth_token",
	"client_assertion",
	"client_key",
	"client_secret",
	"code_verifier",
	"id_token",
	"passwd",
	"password",
	"private_key",
	"refresh_token",
	"secret",
	"secret_key",
	"session_token",
	"token",
)

// text returns b with the secrets that m holds replaced as text. It covers
// what parsing does not reach: a secret that is a key, or the whole of a JSON
// string body.
func (m masker) text(b []byte) []byte {
	if m.secrets == nil {
		return b
	}
	return []byte(m.secrets.mask(string(b)))
}

// maskValues returns a copy of v in which fn has been applied to each string
// value, and reports whether fn replaced any of them.
func maskValues[T any](v T, fn valueMasker) (_ T, changed bool, err error) {
	got, err := private.RedactFunc(v, "", private.MaskStrings(func(path []string, s string) (string, bool) {
		r, ok := fn(path, s)
		changed = changed || ok
		return r, ok
	}))
	return got, changed, err
}

// normalised returns name in lower case without underscores and hyphens, so
// that access_token, access-token, accessToken and ACCESS_TOKEN match the same
// entry. It does not make unrelated names alike: token_type and nextPageToken
// do not become token.
func normalised(name string) string {
	return strings.Map(normaliseRune, name)
}

// normaliseRune returns r in lower case, or a negative value, which drops it,
// if it is an underscore or a hyphen.
func normaliseRune(r rune) rune {
	if r == '_' || r == '-' {
		return -1
	}
	return unicode.ToLower(r)
}

// normalisedSetOf returns the set of the normalised forms of names.
func normalisedSetOf(names ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(names))
	for _, n := range names {
		m[normalised(n)] = struct{}{}
	}
	return m
}

func setOf(names ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(names))
	for _, n := range names {
		m[n] = struct{}{}
	}
	return m
}

// secretSet masks secret values wherever they appear in text. A nil secretSet
// masks nothing.
//
// A masked secret takes the word that contains it and one word on each side
// with it. Replacing only the secret would leave the rest of the word and its
// neighbours, which lets a reader test guesses about the secret against the
// text around the mask.
type secretSet struct {
	// needles holds each secret and its escaped forms.
	needles []string
}

// newSecretSet returns a secretSet for values, or nil if no value is long
// enough to be masked. Each value is masked as it is and as it is escaped in a
// URL query and in a URL path.
func newSecretSet(values []string) *secretSet {
	seen := make(map[string]struct{}, 3*len(values))
	var needles []string
	for _, v := range values {
		if utf8.RuneCountInString(v) < minSecretLen {
			continue
		}
		for _, n := range []string{v, url.QueryEscape(v), url.PathEscape(v), (&url.URL{Path: v}).EscapedPath()} {
			if _, ok := seen[n]; ok {
				continue
			}
			seen[n] = struct{}{}
			needles = append(needles, n)
		}
	}
	if len(needles) == 0 {
		return nil
	}
	return &secretSet{needles: needles}
}

// minSecretLen is the length in characters below which a secret is not masked
// by value. Replacing a short value everywhere would mask unrelated text.
const minSecretLen = 8

// mask returns text with each secret in s replaced, together with the word
// that contains it and the word on each side, by a single redacted.
func (s *secretSet) mask(text string) string {
	if s == nil {
		return text
	}
	var found []span
	for _, n := range s.needles {
		for off := 0; ; {
			i := strings.Index(text[off:], n)
			if i < 0 {
				break
			}
			found = append(found, span{off + i, off + i + len(n)})
			off += i + len(n)
		}
	}
	if len(found) == 0 {
		return text
	}
	words := wordSpans(text)
	covers := make([]span, 0, len(found))
	for _, f := range found {
		// Words overlapping f are words[lo:hi].
		lo := sort.Search(len(words), func(i int) bool { return words[i].end > f.start })
		hi := sort.Search(len(words), func(i int) bool { return words[i].start >= f.end })
		c := f
		if lo > 0 {
			c.start = min(c.start, words[lo-1].start)
		}
		if lo < hi {
			c.start = min(c.start, words[lo].start)
			c.end = max(c.end, words[hi-1].end)
		}
		if hi < len(words) {
			c.end = max(c.end, words[hi].end)
		}
		covers = append(covers, c)
	}
	slices.SortFunc(covers, func(a, b span) int { return a.start - b.start })

	var b strings.Builder
	pos := 0
	for i := 0; i < len(covers); {
		c := covers[i]
		for i++; i < len(covers) && covers[i].start <= c.end; i++ {
			c.end = max(c.end, covers[i].end)
		}
		b.WriteString(text[pos:c.start])
		b.WriteString(redacted)
		pos = c.end
	}
	b.WriteString(text[pos:])
	return b.String()
}

// span is the byte range [start, end) of a text.
type span struct{ start, end int }

// wordSpans returns the byte ranges of the words in text. A word is a run of
// letters, digits and underscores.
func wordSpans(text string) []span {
	var words []span
	start := -1
	for i, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			words = append(words, span{start, i})
			start = -1
		}
	}
	if start >= 0 {
		words = append(words, span{start, len(text)})
	}
	return words
}
