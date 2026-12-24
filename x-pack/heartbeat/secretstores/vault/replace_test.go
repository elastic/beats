// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package vault

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"

	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"

	"github.com/elastic/beats/v7/heartbeat/monitors/secretstores"
	ucfg "github.com/elastic/go-ucfg"
)

// defaultScope is the scope of an entry named "main".
var defaultScope = secretstores.Scope{Name: "main", AllNames: []string{"main"}}

// newReplaceTestStore returns a store backed by a fake Vault serving
// app/creds.
func newReplaceTestStore(t *testing.T) (*store, *fakeVault) {
	t.Helper()
	fv := newFakeVault(t)
	fv.secrets["app/creds"] = map[string]any{"token": "s3cr3t", "user": "bob", "tricky": "a${b}c"}
	s, _, _ := newTestStore(t, tokenEntry(fv.address), nil)
	return s, fv
}

// newMonitorConfig builds a config with variable expansion, as the
// process-wide options do. PathSep("") keeps dotted keys, such as browser
// params, literal.
func newMonitorConfig(t *testing.T, m map[string]any) *conf.C {
	t.Helper()
	c, err := ucfg.NewFrom(m, ucfg.PathSep(""), ucfg.VarExp)
	require.NoError(t, err, "test config must be valid")
	return (*conf.C)(c)
}

func toBase64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func TestReplaceReferences(t *testing.T) {
	tests := []struct{ in, want string }{
		{in: "vault://main@app#token", want: "<app#token>"},
		{in: "Bearer vault://main@app/creds#token", want: "Bearer <app/creds#token>"},
		{in: "vault://main@a#b,vault://main@c#d", want: "<a#b>,<c#d>"},
		{in: "https://api/?key=vault://main@kv/app#key&debug=1", want: "https://api/?key=<kv/app#key>&debug=1"},
		{in: `{"token":"vault://main@kv/app#token"}`, want: `{"token":"<kv/app#token>"}`},
		{in: "${HOME}:vault://main@a#b", want: "${HOME}:<a#b>"},
		{in: "vault://main@my%20app#TLS%20Cert", want: "<my%20app#TLS%20Cert>"},
		{in: "myvault://a#b", want: "myvault://a#b"},
		{in: "x-vault://a#b", want: "x-vault://a#b"},
		{in: "other://a#b", want: "other://a#b"},
		{in: "https://example.com/path#frag", want: "https://example.com/path#frag"},
		{in: "${vault/a#b}", want: "${vault/a#b}"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			got, err := replaceReferences(tc.in, defaultScope, func(content string) (string, error) { return "<" + content + ">", nil })
			require.NoError(t, err, "replacement must not fail")
			assert.Equal(t, tc.want, got, "unexpected replacement of %q", tc.in)
		})
	}
}

// textSettings unpacks cfg keeping ${...} expressions as text.
func textSettings(t *testing.T, cfg *conf.C) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, (*ucfg.Config)(cfg).Unpack(&m, ucfg.PathSep("."), ucfg.ResolveNOOP), "the config must unpack")
	return m
}

func TestReplace(t *testing.T) {
	t.Setenv("VAULT_TEST_ENV", "from-env")
	t.Setenv("VAULT_TEST_REF", "vault://main@app/creds#user")
	s, _ := newReplaceTestStore(t)
	const user = "vault://main@app/creds#user"
	script := "step('login', () => page.fill('#pw', 'vault://main@app/creds#token'))"
	plainKerberos := toBase64("auth_type: password\nusername: alice\n")

	tests := []struct {
		name string
		cfg  map[string]any
		// want is the resolved config, unpacked with the process-wide options.
		want map[string]any
		// unchanged means cfg itself must be returned.
		unchanged bool
		wantErr   string
	}{
		{
			name: "embedded reference",
			cfg:  map[string]any{"headers": map[string]any{"Authorization": "Bearer vault://main@app/creds#token"}},
			want: map[string]any{"headers": map[string]any{"Authorization": "Bearer s3cr3t"}},
		},
		{
			name: "secret value is not expanded",
			cfg:  map[string]any{"v": "vault://main@app/creds#tricky"},
			want: map[string]any{"v": "a${b}c"},
		},
		{
			name: "env and secret references",
			cfg:  map[string]any{"v": "${VAULT_TEST_ENV}:" + user, "escaped": "$${not.a.ref}"},
			want: map[string]any{"v": "from-env:bob", "escaped": "${not.a.ref}"},
		},
		{
			name: "dotted and nested params",
			cfg:  map[string]any{"params": map[string]any{"site.url": "vault://main@app/creds#token", "list": []any{"x=" + user}}},
			want: map[string]any{"params": map[string]any{"site.url": "s3cr3t", "list": []any{"x=bob"}}},
		},
		{
			name: "base64 setting with references is decoded",
			cfg:  map[string]any{"ntlm": toBase64(`{"domain": "${VAULT_TEST_ENV}", "password": "vault://main@app/creds#token"}`)},
			want: map[string]any{"ntlm": map[string]any{"domain": "from-env", "password": "s3cr3t"}},
		},
		{
			name: "other base64 settings are kept",
			cfg:  map[string]any{"kerberos": plainKerberos, "ntlm": "not base64!", "v": user},
			want: map[string]any{"kerberos": plainKerberos, "ntlm": "not base64!", "v": "bob"},
		},
		{
			name: "inline script is kept",
			cfg:  map[string]any{"source": map[string]any{"inline": map[string]any{"script": script}}, "params": map[string]any{"account": user}},
			want: map[string]any{"source": map[string]any{"inline": map[string]any{"script": script}}, "params": map[string]any{"account": "bob"}},
		},
		{
			name: "reference in an environment variable",
			cfg:  map[string]any{"v": "${VAULT_TEST_REF}"},
			want: map[string]any{"v": "bob"},
		},
		{
			name:      "unresolved environment variable without references",
			cfg:       map[string]any{"v": "${VAULT_TEST_MISSING}"},
			unchanged: true,
		},
		{
			name:    "unresolved environment variable with references",
			cfg:     map[string]any{"v": "${VAULT_TEST_MISSING}", "w": user},
			wantErr: "could not read monitor config: missing field accessing 'v'",
		},
		{
			name:      "no references",
			cfg:       map[string]any{"urls": []any{"https://example.com/#frag"}},
			unchanged: true,
		},
		{
			name:      "reference only in inline script",
			cfg:       map[string]any{"source": map[string]any{"inline": map[string]any{"script": script}}},
			unchanged: true,
		},
		{
			name:    "missing field",
			cfg:     map[string]any{"v": "vault://main@app/creds#nope"},
			wantErr: `vault: field "nope" not found at secret/data/app/creds`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newMonitorConfig(t, tc.cfg)
			before := textSettings(t, cfg)

			got, err := s.Replace(context.Background(), cfg, defaultScope)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "replacement must fail")
				return
			}
			require.NoError(t, err, "references must resolve")
			assert.Equal(t, before, textSettings(t, cfg), "the original config must not be modified")

			if tc.unchanged {
				assert.Same(t, cfg, got, "a config without references must be returned as is")
				return
			}
			var resolved map[string]any
			require.NoError(t, got.Unpack(&resolved), "resolved config must unpack with the process-wide options")
			assert.Equal(t, tc.want, resolved, "unexpected resolved config")
		})
	}
}

func TestValidate(t *testing.T) {
	t.Setenv("VAULT_TEST_BAD_REF", "vault://main@bad")
	s, fv := newReplaceTestStore(t)

	tests := []struct {
		name    string
		cfg     map[string]any
		wantErr string
	}{
		{name: "valid", cfg: map[string]any{"target": "vault://main@app/creds#token"}},
		{name: "unresolved env", cfg: map[string]any{"target": "${missing.env}:vault://main@app/creds#token"}},
		{name: "inline script", cfg: map[string]any{"source": map[string]any{"inline": map[string]any{"script": "'vault://main@bad'"}}}},
		{name: "invalid", cfg: map[string]any{"target": "vault://main@app/creds"}, wantErr: `vault: invalid reference to connection "main": must have the form`},
		{name: "invalid in an environment variable", cfg: map[string]any{"target": "${VAULT_TEST_BAD_REF}"}, wantErr: `invalid reference to connection "main"`},
		{name: "invalid in base64 ntlm", cfg: map[string]any{"ntlm": toBase64("password: vault://main@bad\n")}, wantErr: `invalid reference to connection "main"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := s.Validate(newMonitorConfig(t, tc.cfg), defaultScope)
			if tc.wantErr == "" {
				assert.NoError(t, err, "config must be valid")
				return
			}
			assert.ErrorContains(t, err, tc.wantErr, "config must be rejected")
			assert.NotContains(t, err.Error(), "main@", "the error must not echo the reference, it may be a secret")
		})
	}
	logins, reads := fv.counts()
	assert.Zero(t, logins+reads, "validation must not contact Vault")
}

func TestReplaceNamedConnections(t *testing.T) {
	s, _ := newReplaceTestStore(t)
	scope := secretstores.Scope{Name: "prod", AllNames: []string{"prod", "stg"}}
	cfg := newMonitorConfig(t, map[string]any{"mine": "vault://prod@app/creds#user", "other": "vault://stg@app/creds#user"})

	got, err := s.Replace(context.Background(), cfg, scope)
	require.NoError(t, err, "references must resolve")
	var resolved map[string]any
	require.NoError(t, got.Unpack(&resolved), "resolved config must unpack")
	assert.Equal(t, map[string]any{"mine": "bob", "other": "vault://stg@app/creds#user"}, resolved,
		"only the references naming the entry must be replaced")

	// allowed_hosts only applies to the connections whose Replace changed the config.
	onlyOther := newMonitorConfig(t, map[string]any{"other": "vault://stg@app/creds#user"})
	got, err = s.Replace(context.Background(), onlyOther, scope)
	require.NoError(t, err, "references of other connections must be kept")
	assert.Same(t, onlyOther, got, "a config without references of the entry must be returned as is")

	_, err = s.Replace(context.Background(), newMonitorConfig(t, map[string]any{"v": "vault://dev@app/creds#user"}), scope)
	assert.ErrorContains(t, err, `no entry has the connection name of the reference, available names: "prod", "stg"`, "an unknown connection must fail")
	assert.NotContains(t, err.Error(), "dev", "the error must not echo the reference, it may be a secret")
	assert.NoError(t, s.Validate(cfg, scope), "named references must validate")
}

// TestReplaceBrowserParams checks that a browser monitor keeps running when a
// param can't be resolved, because the journey may not use it.
func TestReplaceBrowserParams(t *testing.T) {
	const good = "vault://main@app/creds#token"
	const missing = "vault://main@app/creds#nope"

	tests := []struct {
		name    string
		cfg     map[string]any
		want    map[string]any
		warned  []string
		wantErr string
	}{
		{
			name:   "unresolvable param is left out",
			cfg:    map[string]any{"type": "browser", "params": map[string]any{"ok": good, "bad": missing, "plain": "x"}},
			want:   map[string]any{"type": "browser", "params": map[string]any{"ok": "s3cr3t", "plain": "x"}},
			warned: []string{`"bad"`, `"main"`, `field "nope" not found`},
		},
		{
			name:   "nested value with an unresolvable reference is left out as a whole",
			cfg:    map[string]any{"type": "browser", "params": map[string]any{"creds": map[string]any{"a": good, "b": missing}, "ok": good}},
			want:   map[string]any{"type": "browser", "params": map[string]any{"ok": "s3cr3t"}},
			warned: []string{`"creds"`},
		},
		{
			name:   "all params unresolvable",
			cfg:    map[string]any{"type": "browser", "params": map[string]any{"bad": missing}},
			want:   map[string]any{"type": "browser"},
			warned: []string{`"bad"`},
		},
		{
			name:    "other settings of a browser monitor still fail",
			cfg:     map[string]any{"type": "browser", "playwright_options": map[string]any{"x": missing}, "params": map[string]any{"ok": good}},
			wantErr: `field "nope" not found`,
		},
		{
			name:    "params of other monitor types still fail",
			cfg:     map[string]any{"type": "http", "params": map[string]any{"bad": missing}},
			wantErr: `field "nope" not found`,
		},
		{
			name:   "browser alias (synthetics/synthetic) leaves out unresolvable param",
			cfg:    map[string]any{"type": "synthetics/synthetic", "params": map[string]any{"ok": good, "bad": missing}},
			want:   map[string]any{"type": "synthetics/synthetic", "params": map[string]any{"ok": "s3cr3t"}},
			warned: []string{`"bad"`, `"main"`, `field "nope" not found`},
		},
		{
			name:   "api synthetics monitor leaves out unresolvable param",
			cfg:    map[string]any{"type": "api", "params": map[string]any{"ok": good, "bad": missing}},
			want:   map[string]any{"type": "api", "params": map[string]any{"ok": "s3cr3t"}},
			warned: []string{`"bad"`, `"main"`, `field "nope" not found`},
		},
		{
			name:    "invalid reference in params still fails",
			cfg:     map[string]any{"type": "browser", "params": map[string]any{"bad": "vault://main@app#x#y", "ok": good}},
			wantErr: "vault: invalid reference",
		},
		{
			name:    "unknown connection reference in params still fails",
			cfg:     map[string]any{"type": "browser", "params": map[string]any{"bad": "vault://other@app#x#y", "ok": good}},
			wantErr: "vault: invalid reference",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fv := newFakeVault(t)
			fv.secrets["app/creds"] = map[string]any{"token": "s3cr3t"}
			logger, logs := logptest.NewTestingLoggerWithObserver(t, "")
			s, _, _ := newTestStore(t, tokenEntry(fv.address), logger)

			got, err := s.Replace(context.Background(), newMonitorConfig(t, tc.cfg), defaultScope)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr, "replacement must fail")
				return
			}
			require.NoError(t, err, "an unresolvable param must not fail the monitor")
			var resolved map[string]any
			require.NoError(t, got.Unpack(&resolved), "resolved config must unpack")
			assert.Equal(t, tc.want, resolved, "unexpected resolved config")

			warnings := logs.FilterLevelExact(zapcore.WarnLevel).All()
			require.Len(t, warnings, 1, "dropping params must log one warning")
			for _, w := range tc.warned {
				assert.Contains(t, warnings[0].Message, w, "the warning must name the param, connection and cause")
			}
			assert.NotContains(t, warnings[0].Message, "s3cr3t", "the warning must not have secret values")
		})
	}
}

// TestReplaceBrowserParamsUnreachable checks the case of the bug report: the
// Vault host is down, and a journey that uses no params keeps running.
func TestReplaceBrowserParamsUnreachable(t *testing.T) {
	s, _, _ := newTestStore(t, tokenEntry(unreachableAddress(t)), nil)
	cfg := newMonitorConfig(t, map[string]any{"type": "browser", "params": map[string]any{"a": "vault://main@app/creds#token", "b": "plain"}})

	got, err := s.Replace(context.Background(), cfg, defaultScope)
	require.NoError(t, err, "an unreachable Vault must not fail a browser monitor")
	var resolved map[string]any
	require.NoError(t, got.Unpack(&resolved), "resolved config must unpack")
	assert.Equal(t, map[string]any{"type": "browser", "params": map[string]any{"b": "plain"}}, resolved, "only the unresolvable param must be left out")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = s.Replace(ctx, cfg, defaultScope)
	assert.Error(t, err, "a stopped monitor must not look like a monitor with a missing param")
}
