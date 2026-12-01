// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build jwtlive

// These tests run the auth.jwt client against real Snowflake and DocuSign
// endpoints. They are skipped unless the environment variables below are set.
// They are not part of CI: run them locally with
//
//	go test -tags jwtlive -run 'TestLive' -v ./x-pack/filebeat/input/cel/
//
// Snowflake:
//
//	SNOWFLAKE_ACCOUNT          account identifier as it must appear in the
//	                           claims: upper case, "." replaced with "-", no
//	                           region for an account locator
//	SNOWFLAKE_USER             user name, upper case
//	SNOWFLAKE_PRIVATE_KEY_FILE path of the PEM private key
//	SNOWFLAKE_PASSPHRASE       passphrase, if the key is encrypted
//	SNOWFLAKE_EXPECTED_FP      RSA_PUBLIC_KEY_FP from DESCRIBE USER, with or
//	                           without the SHA256: prefix (optional)
//	SNOWFLAKE_HOST             host name, default <account>.snowflakecomputing.com
//	                           in lower case (optional)
//	SNOWFLAKE_PROBE_ACCOUNT_FORMS  set to 1 to also try several spellings of
//	                           the account identifier and report which one
//	                           Snowflake accepts (makes several requests)
//	SNOWFLAKE_ACCOUNT_CANDIDATES  comma-separated extra account identifiers for
//	                           the probe, such as the account locator from
//	                           SELECT CURRENT_ACCOUNT() (optional)
//	SNOWFLAKE_USER_CANDIDATES  comma-separated extra user names for the probe,
//	                           such as the LOGIN_NAME from DESCRIBE USER
//	                           (optional)
//
// DocuSign:
//
//	DOCUSIGN_INTEGRATION_KEY   integration key (iss claim)
//	DOCUSIGN_USER_ID           GUID of the user to impersonate (sub claim)
//	DOCUSIGN_PRIVATE_KEY_FILE  path of the PEM private key
//	DOCUSIGN_PASSPHRASE        passphrase, if the key is encrypted
//	DOCUSIGN_AUTH_HOST         default account-d.docusign.com (developer);
//	                           use account.docusign.com for production
//	DOCUSIGN_MONITOR_URL       a Monitor API URL to request, such as the
//	                           data set stream endpoint (optional)

package cel

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elastic/beats/v7/x-pack/filebeat/input/internal/jwtauth"
)

func TestLiveSnowflake(t *testing.T) {
	account := os.Getenv("SNOWFLAKE_ACCOUNT")
	user := os.Getenv("SNOWFLAKE_USER")
	keyFile := os.Getenv("SNOWFLAKE_PRIVATE_KEY_FILE")
	if account == "" || user == "" || keyFile == "" {
		t.Skip("SNOWFLAKE_ACCOUNT, SNOWFLAKE_USER and SNOWFLAKE_PRIVATE_KEY_FILE are not all set")
	}
	pass := os.Getenv("SNOWFLAKE_PASSPHRASE")
	key := readLiveKey(t, keyFile)
	host := os.Getenv("SNOWFLAKE_HOST")
	if host == "" {
		host = strings.ToLower(account) + ".snowflakecomputing.com"
	}
	const path = "/api/v2/databases"

	cfgFor := func(account, user, alg string, lifetime time.Duration) *jwtAuthConfig {
		return &jwtAuthConfig{
			Mode:       jwtModeDirect,
			PrivateKey: key,
			Passphrase: pass,
			Algorithm:  alg,
			Lifetime:   lifetime,
			Claims: map[string]any{
				"iss": account + "." + user + ".%{public_key_sha256}",
				"sub": account + "." + user,
			},
		}
	}
	cfg := func(alg string, lifetime time.Duration) *jwtAuthConfig {
		return cfgFor(account, user, alg, lifetime)
	}

	t.Run("claims", func(t *testing.T) {
		// Show what is sent, without a request. The claims are not secret.
		// The signature is not logged.
		t.Logf("host: %s", host)
		if account != strings.ToUpper(account) || strings.Contains(account, ".") {
			t.Logf("warning: Snowflake requires the account identifier in iss and sub to be upper case with no periods; SNOWFLAKE_ACCOUNT is %q", account)
		}
		if user != strings.ToUpper(user) {
			t.Logf("warning: Snowflake requires the user in iss and sub to be upper case; SNOWFLAKE_USER is %q", user)
		}
		s, err := cfg("RS256", 0).signer()
		if err != nil {
			t.Fatal(err)
		}
		signed, err := s.Sign(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		logJWT(t, "token for RS256", signed)
	})

	t.Run("fingerprint", func(t *testing.T) {
		want := os.Getenv("SNOWFLAKE_EXPECTED_FP")
		if want == "" {
			t.Skip("SNOWFLAKE_EXPECTED_FP is not set")
		}
		signer, err := jwtauth.ParsePrivateKey([]byte(key), pass)
		if err != nil {
			t.Fatal(err)
		}
		got, err := jwtauth.PublicKeySHA256(signer.Public())
		if err != nil {
			t.Fatal(err)
		}
		if got != "SHA256:"+strings.TrimPrefix(want, "SHA256:") {
			t.Errorf("PublicKeySHA256() = %q; want %q", got, want)
		}
	})

	// RS256 is the documented algorithm and must work. The others are
	// reported but do not fail the test, since the SQL API docs only show
	// RS256.
	for _, alg := range []string{"RS256", "RS384", "RS512"} {
		t.Run("request_"+alg, func(t *testing.T) {
			rec := &recordAuth{base: http.DefaultTransport}
			c, err := cfg(alg, 0).client(context.Background(), &http.Client{Transport: rec, Timeout: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			status, body := liveGet(t, c, "https://"+host+path)
			t.Logf("%s: status %d: %.200s", alg, status, body)
			if sent := rec.seen(); len(sent) != 0 {
				if tok, ok := strings.CutPrefix(sent[0], "Bearer "); ok {
					logJWT(t, "token sent for "+alg, tok)
				}
			}
			if status != http.StatusOK && alg == "RS256" {
				t.Errorf("status = %d; want 200: %s", status, body)
			}
		})
	}

	t.Run("account_forms", func(t *testing.T) {
		if os.Getenv("SNOWFLAKE_PROBE_ACCOUNT_FORMS") != "1" {
			t.Skip("SNOWFLAKE_PROBE_ACCOUNT_FORMS is not set to 1")
		}
		accounts := accountForms(account)
		for _, extra := range splitList(os.Getenv("SNOWFLAKE_ACCOUNT_CANDIDATES")) {
			accounts = uniqueStrings(append(accounts, extra, strings.ToUpper(extra))...)
		}
		users := uniqueStrings(user, strings.ToUpper(user))
		for _, extra := range splitList(os.Getenv("SNOWFLAKE_USER_CANDIDATES")) {
			users = uniqueStrings(append(users, extra, strings.ToUpper(extra))...)
		}
		var worked []string
		for _, acct := range accounts {
			for _, usr := range users {
				c, err := cfgFor(acct, usr, "RS256", 0).client(context.Background(), &http.Client{Timeout: time.Minute})
				if err != nil {
					t.Fatal(err)
				}
				status, body := liveGet(t, c, "https://"+host+path)
				t.Logf("account=%q user=%q: status %d: %s", acct, usr, status, oneLine(body, 120))
				if status == http.StatusOK {
					worked = append(worked, fmt.Sprintf("account=%q user=%q", acct, usr))
				}
			}
		}
		if len(worked) == 0 {
			t.Log("no spelling of the account identifier was accepted")
			return
		}
		t.Logf("accepted: %s", strings.Join(worked, "; "))
	})

	t.Run("refresh", func(t *testing.T) {
		// With a 15s lifetime the token expires 1.5s early, and the oauth2
		// package also treats it as expired 10s early, so it is replaced
		// after about 3.5s.
		rec := &recordAuth{base: http.DefaultTransport}
		c, err := cfg("RS256", 15*time.Second).client(context.Background(), &http.Client{Transport: rec, Timeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			status, body := liveGet(t, c, "https://"+host+path)
			if status != http.StatusOK {
				t.Fatalf("status = %d; want 200: %s", status, body)
			}
			time.Sleep(5 * time.Second)
		}
		auth := rec.seen()
		if len(auth) != 2 || auth[0] == auth[1] {
			t.Errorf("want two different JWTs; got %d requests, same=%t", len(auth), len(auth) == 2 && auth[0] == auth[1])
		}
	})
}

func TestLiveDocuSign(t *testing.T) {
	iss := os.Getenv("DOCUSIGN_INTEGRATION_KEY")
	sub := os.Getenv("DOCUSIGN_USER_ID")
	keyFile := os.Getenv("DOCUSIGN_PRIVATE_KEY_FILE")
	if iss == "" || sub == "" || keyFile == "" {
		t.Skip("DOCUSIGN_INTEGRATION_KEY, DOCUSIGN_USER_ID and DOCUSIGN_PRIVATE_KEY_FILE are not all set")
	}
	key := readLiveKey(t, keyFile)
	host := os.Getenv("DOCUSIGN_AUTH_HOST")
	if host == "" {
		host = "account-d.docusign.com"
	}
	// The host is used to build the token URL and is the aud claim, so it
	// must be a bare host name. A path or scheme makes DocuSign redirect to an
	// HTML error page, which shows up as a JSON parse error.
	if strings.ContainsAny(host, "/:") {
		t.Fatalf("DOCUSIGN_AUTH_HOST = %q; want a bare host name such as account-d.docusign.com", host)
	}

	cfg := func(clientID string) *jwtAuthConfig {
		return &jwtAuthConfig{
			Mode:       jwtModeGrant,
			PrivateKey: key,
			Passphrase: os.Getenv("DOCUSIGN_PASSPHRASE"),
			TokenURL:   "https://" + host + "/oauth/token",
			ClientID:   clientID,
			Claims: map[string]any{
				"iss":   iss,
				"sub":   sub,
				"aud":   host,
				"scope": "signature impersonation",
			},
		}
	}

	// The exchange is tested without a client secret, as the DocuSign docs
	// show, and with the integration key as the client ID.
	for _, test := range []struct{ name, clientID string }{
		{"no_client_id", ""},
		{"client_id", iss},
	} {
		t.Run("userinfo_"+test.name, func(t *testing.T) {
			c, err := cfg(test.clientID).client(context.Background(), &http.Client{Timeout: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			status, body := liveGet(t, c, "https://"+host+"/oauth/userinfo")
			t.Logf("status %d: %.300s", status, body)
			if status != http.StatusOK {
				t.Errorf("status = %d; want 200: %s", status, body)
			}
		})
	}

	t.Run("monitor", func(t *testing.T) {
		u := os.Getenv("DOCUSIGN_MONITOR_URL")
		if u == "" {
			t.Skip("DOCUSIGN_MONITOR_URL is not set")
		}
		c, err := cfg("").client(context.Background(), &http.Client{Timeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		status, body := liveGet(t, c, u)
		t.Logf("status %d: %.300s", status, body)
		if status != http.StatusOK {
			t.Errorf("status = %d; want 200: %s", status, body)
		}
	})
}

func readLiveKey(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path is given by the person running the test.
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func liveGet(t *testing.T, c *http.Client, url string) (status int, body string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil) //nolint:gosec // G704: the URL is given by the person running the test.
	if err != nil {
		t.Fatal(err)
	}
	// Snowflake's REST API rejects a request with no Accept header, with
	// error 391902 "Unsupported Accept header null is specified".
	req.Header.Set("Accept", "application/json")
	// Snowflake accepts this header and infers the type without it.
	req.Header.Set("X-Snowflake-Authorization-Token-Type", "KEYPAIR_JWT")
	resp, err := c.Do(req) //nolint:gosec // G704: the URL is given by the person running the test.
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

// recordAuth records the Authorization header of each request.
type recordAuth struct {
	base http.RoundTripper

	mu   sync.Mutex
	auth []string
}

func (r *recordAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.auth = append(r.auth, req.Header.Get("Authorization"))
	r.mu.Unlock()
	return r.base.RoundTrip(req)
}

func (r *recordAuth) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.auth...)
}

// logJWT logs the header and the claims of a JWT, and the times in iat and
// exp. It does not log the signature.
func logJWT(t *testing.T, what, token string) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Logf("%s: not a JWT (%d parts)", what, len(parts))
		return
	}
	decode := func(seg string) map[string]any {
		b, err := base64.RawURLEncoding.DecodeString(seg)
		if err != nil {
			return map[string]any{"error": err.Error()}
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			return map[string]any{"error": err.Error()}
		}
		return m
	}
	header, claims := decode(parts[0]), decode(parts[1])
	t.Logf("%s: header %v", what, header)
	t.Logf("%s: iss=%v sub=%v", what, claims["iss"], claims["sub"])
	iat, _ := claims["iat"].(float64)
	exp, _ := claims["exp"].(float64)
	t.Logf("%s: iat=%s exp=%s (lifetime %s)", what,
		time.Unix(int64(iat), 0).UTC().Format(time.RFC3339),
		time.Unix(int64(exp), 0).UTC().Format(time.RFC3339),
		time.Duration(exp-iat)*time.Second)
}

// accountForms returns plausible spellings of a Snowflake account identifier
// for the iss and sub claims, with the one given first. Snowflake's
// documentation is inconsistent about how an account identifier is written
// there, so the forms include the upper-case identifier, one with periods
// replaced by hyphens, and ones cut at the first period or hyphen.
func accountForms(account string) []string {
	up := strings.ToUpper(account)
	forms := []string{
		account,
		up,
		strings.ReplaceAll(up, ".", "-"),
		strings.ReplaceAll(up, "-", "_"),
		strings.ReplaceAll(up, "_", "-"),
	}
	if i := strings.Index(up, "."); i > 0 {
		forms = append(forms, up[:i])
	}
	if i := strings.Index(up, "-"); i > 0 {
		forms = append(forms, up[:i])
	}
	return uniqueStrings(forms...)
}

// uniqueStrings returns its arguments without duplicates, in order.
func uniqueStrings(s ...string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, v := range s {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// splitList splits a comma-separated list, dropping empty items and white
// space around items.
func splitList(s string) []string {
	var out []string
	for v := range strings.SplitSeq(s, ",") {
		v = strings.TrimSpace(v)
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// oneLine returns s with runs of white space replaced by single spaces, cut
// to at most n bytes.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = s[:n]
	}
	return s
}
