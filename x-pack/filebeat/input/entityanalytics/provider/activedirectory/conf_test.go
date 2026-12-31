// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package activedirectory

import (
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/transport/tlscommon"
)

var validateTests = []struct {
	name    string
	cfg     conf
	wantErr error
}{
	{
		name:    "default",
		cfg:     defaultConfig(),
		wantErr: nil,
	},
	{
		name: "invalid_sync_interval",
		cfg: conf{
			SyncInterval:   0,
			UpdateInterval: time.Second * 2,
		},
		wantErr: errInvalidSyncInterval,
	},
	{
		name: "invalid_update_interval",
		cfg: conf{
			SyncInterval:   time.Second,
			UpdateInterval: 0,
		},
		wantErr: errInvalidUpdateInterval,
	},
	{
		name: "invalid_relative_intervals",
		cfg: conf{
			SyncInterval:   time.Second,
			UpdateInterval: time.Second * 2,
		},
		wantErr: errSyncBeforeUpdate,
	},
	{
		name: "ssl_with_ldap",
		cfg: func() conf {
			c := defaultConfig()
			c.URL = "ldap://dc.example.com"
			c.TLS = &tlscommon.Config{}
			return c
		}(),
		wantErr: errSSLNeedsLDAPS,
	},
	{
		name: "ssl_with_ldaps",
		cfg: func() conf {
			c := defaultConfig()
			c.URL = "ldaps://dc.example.com"
			c.TLS = &tlscommon.Config{}
			return c
		}(),
		wantErr: nil,
	},
	{
		name: "ssl_disabled_with_ldap",
		cfg: func() conf {
			c := defaultConfig()
			c.URL = "ldap://dc.example.com"
			c.TLS = &tlscommon.Config{Enabled: new(false)}
			return c
		}(),
		wantErr: nil,
	},
}

func TestConfValidate(t *testing.T) {
	for _, test := range validateTests {
		t.Run(test.name, func(t *testing.T) {
			err := test.cfg.Validate()
			if err != test.wantErr {
				t.Errorf("unexpected error: got:%v want:%v", err, test.wantErr)
			}
		})
	}
}

// TestConfSSLWithLDAP checks that unpacking a configuration with ssl
// settings and an ldap:// URL fails, as the legacy provider unpacks it, and
// that an ssl block that only holds comments, as the Fleet integration's
// default does, does not.
func TestConfSSLWithLDAP(t *testing.T) {
	for _, test := range []struct {
		name    string
		yaml    string
		wantErr error
	}{
		{name: "ssl", yaml: "ssl:\n  verification_mode: none\n", wantErr: errSSLNeedsLDAPS},
		{name: "empty_ssl", yaml: "ssl: {}\n", wantErr: errSSLNeedsLDAPS},
		{name: "fleet_default_ssl", yaml: "ssl:\n  #certificate_authorities:\n  #  - |\n", wantErr: nil},
		{name: "ssl_disabled", yaml: "ssl:\n  enabled: false\n", wantErr: nil},
		{name: "no_ssl", yaml: "", wantErr: nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg, err := config.NewConfigWithYAML([]byte(`ad_url: ldap://dc.example.com:389
ad_base_dn: DC=example,DC=com
ad_user: cn=admin,dc=example,dc=com
ad_password: secret
`+test.yaml), "")
			if err != nil {
				t.Fatalf("parse config: %v", err)
			}
			c := defaultConfig()
			err = cfg.Unpack(&c)
			if !errors.Is(err, test.wantErr) {
				t.Errorf("Unpack error = %v; want %v", err, test.wantErr)
			}
		})
	}
}

func TestWantEmptyGroups(t *testing.T) {
	t.Run("default_off", func(t *testing.T) {
		c := defaultConfig()
		if c.wantEmptyGroups() {
			t.Error("expected wantEmptyGroups to be false by default")
		}
	})
	t.Run("enabled", func(t *testing.T) {
		c := defaultConfig()
		c.IncludeEmptyGroups = true
		if !c.wantEmptyGroups() {
			t.Error("expected wantEmptyGroups to be true when IncludeEmptyGroups is set")
		}
	})
}

// TestConfPreserveGroupMemberList checks that preserve_group_member_list is
// unpacked, and is false by default.
func TestConfPreserveGroupMemberList(t *testing.T) {
	for _, test := range []struct {
		name string
		cfg  map[string]any
		want bool
	}{
		{name: "default", want: false},
		{name: "set", cfg: map[string]any{"preserve_group_member_list": true}, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings := map[string]any{
				"ad_url":      "ldaps://ad.example.com",
				"ad_base_dn":  "DC=example,DC=com",
				"ad_user":     "cn=admin,dc=example,dc=com",
				"ad_password": "pass",
			}
			maps.Copy(settings, test.cfg)
			c, err := config.NewConfigFrom(settings)
			if err != nil {
				t.Fatalf("make config: %v", err)
			}
			cfg := defaultConfig()
			if err := c.Unpack(&cfg); err != nil {
				t.Fatalf("unpack: %v", err)
			}
			if cfg.PreserveGroupMemberList != test.want {
				t.Errorf("PreserveGroupMemberList = %t; want %t", cfg.PreserveGroupMemberList, test.want)
			}
		})
	}
}
