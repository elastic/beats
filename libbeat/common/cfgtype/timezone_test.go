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

package cfgtype

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTimezoneUnpack(t *testing.T) {
	testCases := []struct {
		ZoneName string
	}{
		{"America/New_York"},
		{"Local"},
		{"+0500"},
		{"-0500"},
		{"+05:00"},
		{"-05:00"},
		{"+05"},
		{"-05"},
		{"UTC"},
	}

	for _, tc := range testCases {
		t.Run(tc.ZoneName, func(t *testing.T) {
			tz := &Timezone{}
			err := tz.Unpack(tc.ZoneName)
			require.NoError(t, err)
		})
	}
}

func TestTimezoneUnpackFixedZone(t *testing.T) {
	tz := &Timezone{}
	err := tz.Unpack("+0530")
	require.NoError(t, err)

	now := time.Time{}
	loc := tz.Location()
	offset := now.In(loc)
	offsetHour := offset.Hour()
	offsetMinute := offset.Minute()
	require.Equal(t, 5, offsetHour)
	require.Equal(t, 30, offsetMinute)
}

// TestTimezoneUnpackDoesNotChangeSharedLocations unpacks into timezones created
// from names that Go resolves to process-wide locations.
func TestTimezoneUnpackDoesNotChangeSharedLocations(t *testing.T) {
	instant := time.Date(2026, time.July, 1, 12, 0, 0, 0, time.UTC)
	testCases := []struct {
		name   string
		shared *time.Location
	}{
		{"Local", time.Local},
		{"UTC", time.UTC},
		{"+05", time.FixedZone("", 5*60*60)},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			wantName := tc.shared.String()
			_, wantOffset := instant.In(tc.shared).Zone()

			tz := MustNewTimezone(tc.name)
			require.NoError(t, tz.Unpack("Asia/Kathmandu"), "Unpack(\"Asia/Kathmandu\") into MustNewTimezone(%q)", tc.name)
			assert.Equal(t, "Asia/Kathmandu", tz.Location().String(), "timezone after Unpack")

			_, gotOffset := instant.In(tc.shared).Zone()
			assert.Equal(t, wantName, tc.shared.String(), "name of the shared %q location after Unpack", tc.name)
			assert.Equal(t, wantOffset, gotOffset, "offset of the shared %q location after Unpack", tc.name)
		})
	}
}
