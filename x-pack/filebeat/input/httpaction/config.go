// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package httpaction

import (
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/elastic/beats/v7/pkg/transport/httpcommon"
)

// config uses the option names of the CEL input, so that the auth types can be
// shared with it later.
type config struct {
	Resource resourceConfig `config:"resource"`
	Auth     authConfig     `config:"auth"`
}

type resourceConfig struct {
	// URL is the API the input sends requests to. Requests to another scheme
	// or host are rejected.
	URL *urlConfig `config:"url" validate:"required"`

	Transport httpcommon.HTTPTransportSettings `config:",inline"`
}

type urlConfig struct {
	*url.URL
}

func (u *urlConfig) Unpack(in string) error {
	parsed, err := url.Parse(in)
	if err != nil {
		return err
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("unsupported scheme %q: must be http or https", parsed.Scheme)
	}
	if parsed.Host == "" {
		return errors.New("url must have a host")
	}
	if parsed.User != nil {
		return errors.New("url must not contain credentials: use auth.basic")
	}
	u.URL = parsed
	return nil
}

type authConfig struct {
	Basic *basicAuthConfig `config:"basic"`
	Token *tokenAuthConfig `config:"token"`
}

func (c authConfig) Validate() error {
	if c.Basic.isEnabled() && c.Token.isEnabled() {
		return errors.New("only one kind of auth can be enabled")
	}
	return nil
}

type basicAuthConfig struct {
	Enabled  *bool  `config:"enabled"`
	User     string `config:"user"`
	Password string `config:"password"`
}

func (b *basicAuthConfig) isEnabled() bool {
	return b != nil && (b.Enabled == nil || *b.Enabled)
}

func (b *basicAuthConfig) Validate() error {
	if b.isEnabled() && (b.User == "" || b.Password == "") {
		return errors.New("both user and password must be set")
	}
	return nil
}

type tokenAuthConfig struct {
	Enabled *bool  `config:"enabled"`
	Type    string `config:"type"`
	Value   string `config:"value"`
}

func (t *tokenAuthConfig) isEnabled() bool {
	return t != nil && (t.Enabled == nil || *t.Enabled)
}

func (t *tokenAuthConfig) Validate() error {
	if t.isEnabled() && (t.Type == "" || t.Value == "") {
		return errors.New("both type and value must be set")
	}
	return nil
}

func defaultConfig() config {
	transport := httpcommon.DefaultHTTPTransportSettings()
	transport.Timeout = 30 * time.Second
	return config{Resource: resourceConfig{Transport: transport}}
}
