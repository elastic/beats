// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package syslog

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	conf "github.com/elastic/beats/v7/pkg/config"
)

// TestConfigTimezonePerInput checks that unpacking one input's timezone does
// not change the timezone of inputs configured before it.
func TestConfigTimezonePerInput(t *testing.T) {
	// A running Beat has loaded time.Local before inputs are configured.
	localName := time.Local.String()
	unpack := func(settings map[string]any) config {
		c := defaultConfig()
		require.NoError(t, conf.MustNewConfigFrom(settings).Unpack(&c), "unpacking syslog input config %v", settings)
		return c
	}
	newYork := unpack(map[string]any{"timezone": "America/New_York"})
	noTimezone := unpack(map[string]any{})
	_ = unpack(map[string]any{"timezone": "Asia/Kathmandu"})

	assert.Equal(t, "America/New_York", newYork.Timezone.Location().String(), "timezone of the input configured with America/New_York")
	assert.Equal(t, localName, noTimezone.Timezone.Location().String(), "timezone of the input configured without a timezone")
}
