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

package inputmon

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
)

type TestCase struct {
	request string
	status  int
	method  string
	body    string
	allow   string
	vary    string
}

// The test client sends "Accept-Encoding: gzip".
var testCases = []TestCase{
	{request: "/inputs/", status: http.StatusOK, body: `[{"gauge":13344,"id":"123abc","input":"foo"}]`, vary: "Accept-Encoding"},
	{request: "/inputs", status: http.StatusOK, vary: "Accept-Encoding"},
	{request: "/inputs/", method: "POST", status: http.StatusMethodNotAllowed, allow: "GET"},
	{request: "/inputs/", method: "HEAD", status: http.StatusMethodNotAllowed, allow: "GET"},
	{request: "/inputs/", method: "OPTIONS", status: http.StatusOK, allow: "GET"},
	{request: "/inputs/?XX", status: http.StatusBadRequest},
	{request: "/inputs/?pretty", status: http.StatusOK, vary: "Accept-Encoding"},
	{request: "/inputs/?type", status: http.StatusBadRequest, vary: "Accept-Encoding"},
	{request: "/inputs/?type=udp", status: http.StatusOK, body: `[]`, vary: "Accept-Encoding"},
	{request: "/inputs/?type=FOO", status: http.StatusOK, body: `[{"gauge":13344,"id":"123abc","input":"foo"}]`, vary: "Accept-Encoding"},
	{request: "/inputs/XX", status: http.StatusNotFound},
}

func TestHandler(t *testing.T) {
	parent := monitoring.NewRegistry()
	reg := NewMetricsRegistry(
		"123abc", "foo", parent, logptest.NewTestingLogger(t, ""))
	monitoring.NewInt(reg, "gauge").Set(13344)

	// Register legacy metrics without id or input. This must be ignored.
	{
		legacy := parent.GetOrCreateRegistry("f49c0680-fc5f-4b78-bd98-7b16628f9a77")
		monitoring.NewString(legacy, "name").Set("/var/log/wifi.log")
		monitoring.NewTimestamp(legacy, "last_event_published_time").Set(time.Now())
	}

	r := http.NewServeMux()
	s := httptest.NewServer(r)
	defer s.Close()

	if err := attachHandler(r, parent, nil); err != nil {
		t.Fatal(err)
	}

	t.Logf("http://%s", s.Listener.Addr().String())

	for _, tc := range testCases {
		if tc.method == "" {
			tc.method = http.MethodGet
		}

		t.Run(tc.method+" "+strings.ReplaceAll(tc.request, "/", "_"), func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), tc.method, s.URL+tc.request, nil)
			if err != nil {
				t.Fatal(err)
			}

			resp, err := s.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}

			t.Logf("body=%s", body)
			if resp.StatusCode != tc.status {
				t.Fatalf("bad status code, want=%d, got=%d", tc.status, resp.StatusCode)
			}

			if tc.body != "" {
				assert.JSONEq(t, tc.body, string(body))
			}
			assert.Equal(t, tc.allow, resp.Header.Get("Allow"), "unexpected Allow header")
			assert.Equal(t, tc.vary, resp.Header.Get("Vary"), "unexpected Vary header")
		})
	}
}

func TestHandlerCompression(t *testing.T) {
	encodings := []struct {
		acceptEncoding  string
		contentEncoding string
	}{
		{acceptEncoding: "gzip", contentEncoding: "gzip"},
		{acceptEncoding: "zstd, gzip", contentEncoding: "gzip"},
		{acceptEncoding: "zstd", contentEncoding: ""},
		{acceptEncoding: "deflate", contentEncoding: ""},
	}

	// A single input gives a response of a few dozen bytes, 100 inputs several KiB.
	for _, inputs := range []int{1, 100} {
		parent := monitoring.NewRegistry()
		log := logptest.NewTestingLogger(t, "")
		for i := range inputs {
			reg := NewMetricsRegistry("id-"+strconv.Itoa(i), "foo", parent, log)
			monitoring.NewInt(reg, "gauge").Set(int64(i))
		}

		r := http.NewServeMux()
		require.NoError(t, attachHandler(r, parent, nil), "attaching the handler should succeed")
		s := httptest.NewServer(r)
		t.Cleanup(s.Close)

		for _, enc := range encodings {
			t.Run(fmt.Sprintf("inputs=%d,accept=%s", inputs, enc.acceptEncoding), func(t *testing.T) {
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, s.URL+"/inputs/", nil)
				require.NoError(t, err, "creating the request should succeed")
				// Setting the header explicitly disables the transparent
				// decompression of the client, so the raw response can be checked.
				req.Header.Set("Accept-Encoding", enc.acceptEncoding)
				resp, err := s.Client().Do(req)
				require.NoError(t, err, "request should succeed")
				defer resp.Body.Close()

				assert.Equal(t, http.StatusOK, resp.StatusCode, "unexpected status code")
				assert.Equal(t, enc.contentEncoding, resp.Header.Get("Content-Encoding"), "unexpected Content-Encoding header")
				assert.Equal(t, []string{"Accept-Encoding"}, resp.Header.Values("Vary"), "unexpected Vary header")

				body := io.Reader(resp.Body)
				if enc.contentEncoding == "gzip" {
					body, err = gzip.NewReader(resp.Body)
					require.NoError(t, err, "response should be valid gzip")
				}
				var got []map[string]any
				require.NoError(t, json.NewDecoder(body).Decode(&got), "body should be JSON")
				assert.Len(t, got, inputs, "all inputs should be reported")
			})
		}
	}
}

func BenchmarkHandlers(b *testing.B) {
	reg := monitoring.NewRegistry()
	log := logptest.NewTestingLogger(b, "")
	for i := range 1000 {
		reg := NewMetricsRegistry("id-"+strconv.Itoa(i), "foo", reg, log)
		monitoring.NewInt(reg, "gauge").Set(int64(i))
	}

	h := &handler{globalReg: reg}

	b.Run("allInputs", func(b *testing.B) {
		req := httptest.NewRequest(http.MethodGet, "/inputs/", nil)
		resp := httptest.NewRecorder()

		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			h.allInputs(resp, req)
		}
	})
}
