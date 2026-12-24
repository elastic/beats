// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build linux || darwin || synthetics

package hbreceiver

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/elastic/beats/v7/heartbeat/monitors/plugin"
)

func TestSyntheticsMonitorTypesRegistered(t *testing.T) {
	for _, name := range []string{"browser", "api"} {
		_, found := plugin.GlobalPluginsReg.Get(name)
		assert.Truef(t, found, "monitor type %q not registered", name)
	}
}
