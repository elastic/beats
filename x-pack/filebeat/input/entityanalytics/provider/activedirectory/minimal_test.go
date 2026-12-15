// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package activedirectory

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	ecad "github.com/elastic/entcollect/provider/ad"
)

// TestMinimalConfigRoundTrip verifies that every exported field of
// ecad.Config is represented in the localConf mirror inside
// minimalProvider. It does this in two ways:
//
//  1. Field-count assertion — if ecad.Config gains a field, the count
//     check fails, forcing the developer to update localConf and this test.
//     The TLS field is excluded from the count because it is built by
//     buildTLS, not unpacked directly.
//  2. Functional round-trip — all fields are set to non-default sentinel
//     values; the returned sync intervals must match, confirming that at
//     least the duration fields are wired through end-to-end.
func TestMinimalConfigRoundTrip(t *testing.T) {
<<<<<<< HEAD
	const wantFields = 15 // includes TLS which is json:"-" but still a struct field
	if got := reflect.TypeOf(ecad.Config{}).NumField(); got != wantFields {
=======
	const wantFields = 16 // includes TLS which is json:"-" but still a struct field
	if got := reflect.TypeFor[ecad.Config]().NumField(); got != wantFields {
>>>>>>> ca4b531 (x-pack/filebeat/input/entityanalytics: bump entcollect for deletion guards, retries and AD fixes (#55147))
		t.Fatalf("ecad.Config has %d exported fields, want %d; "+
			"update localConf inside minimalProvider and this test", got, wantFields)
	}

	wantSync := 48 * time.Hour
	wantUpdate := 30 * time.Minute

	cfg := config.MustNewConfigFrom(map[string]any{
		"ad_url":                     "ldap://dc.example.com",
		"ad_base_dn":                 "DC=example,DC=com",
		"ad_user":                    "cn=admin,dc=example,dc=com",
		"ad_password":                "secret",
		"dataset":                    "users",
		"user_query":                 "(&(objectCategory=person))",
		"device_query":               "(&(objectClass=computer))",
		"include_empty_groups":       true,
		"user_attributes":            []string{"cn", "mail"},
		"group_attributes":           []string{"cn"},
		"preserve_group_member_list": true,
		"ad_paging_size":             500,
		"idset_shards":               32,
		"sync_interval":              wantSync.String(),
		"update_interval":            wantUpdate.String(),
	})

	ms, err := minimalProvider(cfg, nil)
	if err != nil {
		t.Fatalf("minimalProvider returned unexpected error: %v", err)
	}
	if ms.FullSync != wantSync {
		t.Errorf("sync_interval: got %v, want %v", ms.FullSync, wantSync)
	}
	if ms.IncrementalSync != wantUpdate {
		t.Errorf("update_interval: got %v, want %v", ms.IncrementalSync, wantUpdate)
	}
}

// TestMinimalConfigSSLWithLDAP checks that ssl settings with an ldap:// URL,
// which would be ignored, are rejected, and that an ssl block that only
// holds comments, as the Fleet integration's default does, is not.
func TestMinimalConfigSSLWithLDAP(t *testing.T) {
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
			_, err = minimalProvider(cfg, logptest.NewTestingLogger(t, "test"))
			if !errors.Is(err, test.wantErr) {
				t.Errorf("minimalProvider error = %v; want %v", err, test.wantErr)
			}
		})
	}
}

func TestMinimalConfigTLS(t *testing.T) {
	cfg := config.MustNewConfigFrom(map[string]any{
		"ad_url":      "ldaps://dc.example.com:636",
		"ad_base_dn":  "DC=example,DC=com",
		"ad_user":     "cn=admin,dc=example,dc=com",
		"ad_password": "secret",
		"ssl": map[string]any{
			"verification_mode": "none",
		},
	})

	log := logptest.NewTestingLogger(t, "test")
	ms, err := minimalProvider(cfg, log)
	if err != nil {
		t.Fatalf("minimalProvider returned unexpected error: %v", err)
	}
	if ms.Provider == nil {
		t.Fatal("provider is nil")
	}
}
