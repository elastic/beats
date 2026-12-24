// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package activedirectory

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/go-ldap/ldap/v3"

	"github.com/elastic/beats/v7/pkg/transport/tlscommon"
)

// defaultConfig returns a default configuration.
func defaultConfig() conf {
	return conf{
		SyncInterval:   24 * time.Hour,
		UpdateInterval: 15 * time.Minute,
	}
}

// conf contains parameters needed to configure the input.
type conf struct {
	BaseDN string `config:"ad_base_dn" validate:"required"`

	URL      string `config:"ad_url" validate:"required"`
	User     string `config:"ad_user" validate:"required"`
	Password string `config:"ad_password" validate:"required"`

	// Dataset specifies the datasets to collect from
	// the API. It can be ""/"all", "users", or
	// "devices".
	Dataset string `config:"dataset"`
	// UserQuery and DeviceQuery are the LDAP queries
	// to obtain users and devices if set.
	// These are not currently intended to be used
	// but are included for future behavior expansion.
	UserQuery   string `config:"user_query"`
	DeviceQuery string `config:"device_query"`

	// IncludeEmptyGroups controls whether groups with
	// no direct members are reported as individual
	// documents.
	IncludeEmptyGroups bool `config:"include_empty_groups"`

	UserAttrs []string `config:"user_attributes"`
	GrpAttrs  []string `config:"group_attributes"`
	// PreserveGroupMemberList keeps the member attribute of groups
	// embedded in user and device documents. By default member is
	// removed, because it lists every member of the group, unless
	// GrpAttrs lists it. Active Directory returns at most MaxValRange
	// values of an attribute, 1500 by default, and later ranges are not
	// fetched, so a larger group keeps only the first range of its
	// members, in an attribute named member;range=0-1499, for example.
	PreserveGroupMemberList bool `config:"preserve_group_member_list"`

	// PagingSize is the LDAP search page size. Zero uses 500.
	PagingSize uint32 `config:"ad_paging_size"`

	// SyncInterval is the time between full
	// synchronisation operations.
	SyncInterval time.Duration `config:"sync_interval"`
	// UpdateInterval is the time between
	// incremental updated.
	UpdateInterval time.Duration `config:"update_interval"`

	// TLS provides ssl/tls setup settings
	TLS *tlscommon.Config `config:"ssl" yaml:"ssl,omitempty" json:"ssl,omitempty"`
}

var (
	errInvalidSyncInterval   = errors.New("zero or negative sync_interval")
	errInvalidUpdateInterval = errors.New("zero or negative update_interval")
	errSyncBeforeUpdate      = errors.New("sync_interval not longer than update_interval")
	errSSLNeedsLDAPS         = errors.New("ssl is set, but ad_url does not use ldaps://; use an ldaps:// URL or remove ssl")
)

// Validate runs validation against the config.
func (c *conf) Validate() error {
	switch {
	case c.SyncInterval <= 0:
		return errInvalidSyncInterval
	case c.UpdateInterval <= 0:
		return errInvalidUpdateInterval
	case c.SyncInterval <= c.UpdateInterval:
		return errSyncBeforeUpdate
	}
	switch strings.ToLower(c.Dataset) {
	case "", "all", "users", "devices":
	default:
		return errors.New("dataset must be 'all', 'users', 'devices' or empty")
	}
	_, err := ldap.ParseDN(c.BaseDN)
	if err != nil {
		return err
	}
	_, err = tlsURL(c.URL, c.TLS)
	return err
}

// tlsURL returns rawURL parsed if tc enables TLS, and nil if it does not.
// It returns errSSLNeedsLDAPS if tc enables TLS but rawURL does not use
// ldaps://: TLS is only used for ldaps:// URLs, so the ssl settings would
// be ignored and the bind sent unencrypted.
func tlsURL(rawURL string, tc *tlscommon.Config) (*url.URL, error) {
	if !tc.IsEnabled() {
		return nil, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parsing ad_url: %w", err)
	}
	if u.Scheme != "ldaps" {
		return nil, errSSLNeedsLDAPS
	}
	return u, nil
}

func (c *conf) wantUsers() bool {
	switch strings.ToLower(c.Dataset) {
	case "", "all", "users":
		return true
	default:
		return false
	}
}

func (c *conf) wantDevices() bool {
	switch strings.ToLower(c.Dataset) {
	case "", "all", "devices":
		return true
	default:
		return false
	}
}

func (c *conf) wantEmptyGroups() bool {
	return c.IncludeEmptyGroups
}
