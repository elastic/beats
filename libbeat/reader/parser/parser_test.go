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

package parser

import (
	"io"

	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/common/cfgtype"
	"github.com/elastic/beats/v7/libbeat/reader"
	"github.com/elastic/beats/v7/libbeat/reader/multiline"
	"github.com/elastic/beats/v7/libbeat/reader/readertest"
	"github.com/elastic/beats/v7/libbeat/reader/readfile"
	"github.com/elastic/beats/v7/libbeat/reader/readfile/encoding"
	"github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/mapstr"
)

func TestParsersConfigSuffix(t *testing.T) {
	tests := map[string]struct {
		parsers        map[string]any
		expectedSuffix string
		expectedError  string
	}{
		"parsers with no suffix config": {
			parsers: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"container": map[string]any{
							"stream": "all",
						},
					},
				},
			},
		},
		"parsers with correct suffix config": {
			parsers: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"container": map[string]any{
							"stream": "stdout",
						},
					},
				},
			},
			expectedSuffix: "stdout",
		},
		"parsers with multiple suffix config": {
			parsers: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"container": map[string]any{
							"stream": "stdout",
						},
					},
					map[string]any{
						"container": map[string]any{
							"stream": "stderr",
						},
					},
				},
			},
			expectedError: "only one stream selection is allowed",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := config.MustNewConfigFrom(test.parsers)
			var parsersConfig testParsersConfig
			err := cfg.Unpack(&parsersConfig)
			require.NoError(t, err)
			c, err := NewConfig(CommonConfig{MaxBytes: 1024, LineTerminator: readfile.AutoLineTerminator}, parsersConfig.Parsers)

			if test.expectedError == "" {
				require.NoError(t, err)
			} else {
				require.Contains(t, err.Error(), test.expectedError)
				return
			}
			require.Equal(t, test.expectedSuffix, c.Suffix)
		})
	}

}

func TestParsersConfigAndReading(t *testing.T) {
	tests := map[string]struct {
		lines            string
		parsers          map[string]any
		expectedMessages []string
		expectedError    string
	}{
		"no parser, no error": {
			lines:            "line 1\nline 2\n",
			parsers:          map[string]any{},
			expectedMessages: []string{"line 1\n", "line 2\n"},
		},
		"correct multiline parser": {
			lines: "line 1.1\nline 1.2\nline 1.3\nline 2.1\nline 2.2\nline 2.3\n",
			parsers: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"multiline": map[string]any{
							"type":        "count",
							"count_lines": 3,
						},
					},
				},
			},
			expectedMessages: []string{
				"line 1.1\n\nline 1.2\n\nline 1.3\n",
				"line 2.1\n\nline 2.2\n\nline 2.3\n",
			},
		},
		"multiline docker logs parser": {
			lines: `{"log":"[log] The following are log messages\n","stream":"stdout","time":"2016-03-02T22:58:51.338462311Z"}
{"log":"[log] This one is\n","stream":"stdout","time":"2016-03-02T22:58:51.338462311Z"}
{"log":" on multiple\n","stream":"stdout","time":"2016-03-02T22:58:51.338462311Z"}
{"log":" lines","stream":"stdout","time":"2016-03-02T22:58:51.338462311Z"}
{"log":"[log] In total there should be 3 events\n","stream":"stdout","time":"2016-03-02T22:58:51.338462311Z"}
`,
			parsers: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"ndjson": map[string]any{
							"keys_under_root": true,
							"message_key":     "log",
						},
					},
					map[string]any{
						"multiline": map[string]any{
							"match":   "after",
							"negate":  true,
							"pattern": "^\\[log\\]",
						},
					},
				},
			},
			expectedMessages: []string{
				"[log] The following are log messages\n",
				"[log] This one is\n\n on multiple\n\n lines",
				"[log] In total there should be 3 events\n",
			},
		},
		"non existent parser configuration": {
			parsers: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"no_such_parser": nil,
					},
				},
			},
			expectedError: ErrNoSuchParser.Error(),
		},
		"invalid multiline parser configuration is caught before parser creation": {
			parsers: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"multiline": map[string]any{
							"match": "after",
						},
					},
				},
			},
			expectedError: multiline.ErrMissingPattern.Error(),
		},
		"ndjson with syslog": {
			parsers: map[string]any{
				"parsers": []map[string]any{
					{
						"ndjson": map[string]any{
							"keys_under_root": true,
							"message_key":     "log",
						},
					},
					{
						"syslog": map[string]any{
							"format":   "auto",
							"timezone": "Local",
						},
					},
				},
			},
			lines: `{"log": "<13>Jan 12 12:32:15 vagrant processd[123]: This is an RFC 3164 syslog message"}
{"log": "<165>1 2003-10-11T22:14:15.003Z mymachine.example.com evntslog 1024 ID47 [exampleSDID@32473 iut=\"3\" eventSource=\"Application\" eventID=\"1011\"][examplePriority@32473 class=\"high\"] This is an RFC 5424 syslog message"}
{"log": "Not a valid message"}`,
			expectedMessages: []string{
				"This is an RFC 3164 syslog message",
				"This is an RFC 5424 syslog message",
				"Not a valid message",
			},
		},
		"multiline syslog": {
			parsers: map[string]any{
				"parsers": []map[string]any{
					{
						"multiline": map[string]any{
							"match":        "after",
							"negate":       true,
							"pattern":      "^<\\d{1,3}>",
							"skip_newline": true, // This option is set since testReader does not strip newlines when splitting lines.
						},
					},
					{
						"syslog": map[string]any{
							"format": "rfc5424",
						},
					},
				},
			},
			lines: `<165>1 2003-08-24T05:14:15.000003-07:00 192.168.2.1 myproc 8710 - - [beat-logstash-some-name-832-2015.11.28] IndexNotFoundException[no such index]
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver$WildcardExpressionResolver.resolve(IndexNameExpressionResolver.java:566)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:133)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:77)
    at org.elasticsearch.action.admin.indices.delete.TransportDeleteIndexAction.checkBlock(TransportDeleteIndexAction.java:75)
<165>1 2003-08-24T05:14:20.000003-07:00 192.168.2.1 myproc 8710 - - [beat-logstash-some-name-832-2015.11.28] IndexNotFoundException[no such index]
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver$WildcardExpressionResolver.resolve(IndexNameExpressionResolver.java:566)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:133)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:77)
    at org.elasticsearch.action.admin.indices.delete.TransportDeleteIndexAction.checkBlock(TransportDeleteIndexAction.java:75)
<165>1 2003-08-24T05:14:30.000003-07:00 192.168.2.1 myproc 8710 - - This is some other debug message.`,
			expectedMessages: []string{
				`[beat-logstash-some-name-832-2015.11.28] IndexNotFoundException[no such index]
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver$WildcardExpressionResolver.resolve(IndexNameExpressionResolver.java:566)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:133)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:77)
    at org.elasticsearch.action.admin.indices.delete.TransportDeleteIndexAction.checkBlock(TransportDeleteIndexAction.java:75)
`,
				`[beat-logstash-some-name-832-2015.11.28] IndexNotFoundException[no such index]
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver$WildcardExpressionResolver.resolve(IndexNameExpressionResolver.java:566)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:133)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:77)
    at org.elasticsearch.action.admin.indices.delete.TransportDeleteIndexAction.checkBlock(TransportDeleteIndexAction.java:75)
`,
				`This is some other debug message.
`,
			},
		},
		"syslog multiline": {
			parsers: map[string]any{
				"parsers": []map[string]any{
					{
						"syslog": map[string]any{
							"format": "rfc5424",
						},
					},
					{
						"multiline": map[string]any{
							"match":        "after",
							"pattern":      "^\\s",
							"skip_newline": true, // This option is set since testReader does not strip newlines when splitting lines.
						},
					},
				},
			},
			lines: `<165>1 2003-08-24T05:14:15.000003-07:00 192.0.2.1 myproc 8710 - - [beat-logstash-some-name-832-2015.11.28] IndexNotFoundException[no such index]
<165>1 2003-08-24T05:14:15.000003-07:00 192.0.2.1 myproc 8710 - -     at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver$WildcardExpressionResolver.resolve(IndexNameExpressionResolver.java:566)
<165>1 2003-08-24T05:14:15.000003-07:00 192.0.2.1 myproc 8710 - -     at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:133)
<165>1 2003-08-24T05:14:15.000003-07:00 192.0.2.1 myproc 8710 - -     at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:77)
<165>1 2003-08-24T05:14:15.000003-07:00 192.0.2.1 myproc 8710 - -     at org.elasticsearch.action.admin.indices.delete.TransportDeleteIndexAction.checkBlock(TransportDeleteIndexAction.java:75)
<165>1 2003-08-24T05:14:20.000003-07:00 192.168.2.1 myproc 8710 - - This is some other debug message.
<165>1 2003-08-24T05:14:30.000003-07:00 192.0.2.1 myproc 8710 - - [beat-logstash-some-name-832-2015.11.28] IndexNotFoundException[no such index]
<165>1 2003-08-24T05:14:30.000003-07:00 192.0.2.1 myproc 8710 - -     at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver$WildcardExpressionResolver.resolve(IndexNameExpressionResolver.java:566)
<165>1 2003-08-24T05:14:30.000003-07:00 192.0.2.1 myproc 8710 - -     at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:133)
<165>1 2003-08-24T05:14:30.000003-07:00 192.0.2.1 myproc 8710 - -     at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:77)
<165>1 2003-08-24T05:14:30.000003-07:00 192.0.2.1 myproc 8710 - -     at org.elasticsearch.action.admin.indices.delete.TransportDeleteIndexAction.checkBlock(TransportDeleteIndexAction.java:75)
`,
			expectedMessages: []string{
				`[beat-logstash-some-name-832-2015.11.28] IndexNotFoundException[no such index]
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver$WildcardExpressionResolver.resolve(IndexNameExpressionResolver.java:566)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:133)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:77)
    at org.elasticsearch.action.admin.indices.delete.TransportDeleteIndexAction.checkBlock(TransportDeleteIndexAction.java:75)
`,
				`This is some other debug message.
`,
				`[beat-logstash-some-name-832-2015.11.28] IndexNotFoundException[no such index]
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver$WildcardExpressionResolver.resolve(IndexNameExpressionResolver.java:566)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:133)
    at org.elasticsearch.cluster.metadata.IndexNameExpressionResolver.concreteIndices(IndexNameExpressionResolver.java:77)
    at org.elasticsearch.action.admin.indices.delete.TransportDeleteIndexAction.checkBlock(TransportDeleteIndexAction.java:75)
`,
			},
		},
	}

	logger := logptest.NewTestingLogger(t, "")
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := config.MustNewConfigFrom(test.parsers)
			var parsersConfig testParsersConfig
			err := cfg.Unpack(&parsersConfig)
			require.NoError(t, err)
			c, err := NewConfig(CommonConfig{MaxBytes: 1024, LineTerminator: readfile.AutoLineTerminator}, parsersConfig.Parsers)
			if test.expectedError == "" {
				require.NoError(t, err)
			} else {
				require.Contains(t, err.Error(), test.expectedError)
				return
			}

			p, err := c.Create(testReader(test.lines), logger)
			require.NoError(t, err, "creating parsers")

			i := 0
			msg, err := p.Next()
			for err == nil {
				require.Equal(t, test.expectedMessages[i], string(msg.Content))
				i++
				msg, err = p.Next()
			}
		})
	}
}

func TestJSONParsersWithFields(t *testing.T) {
	tests := map[string]struct {
		message         reader.Message
		config          map[string]any
		expectedMessage reader.Message
	}{
		"no postprocessor, no processing": {
			message: reader.Message{
				Content: []byte("line 1"),
			},
			config: map[string]any{},
			expectedMessage: reader.Message{
				Content: []byte("line 1"),
			},
		},
		"JSON post processor with keys_under_root": {
			message: reader.Message{
				Content: []byte("{\"key\":\"value\"}"),
				Fields:  mapstr.M{},
			},
			config: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"ndjson": map[string]any{
							"target": "",
						},
					},
				},
			},
			expectedMessage: reader.Message{
				Content: []byte(""),
				Fields: mapstr.M{
					"key": "value",
				},
			},
		},
		"JSON post processor with dotted target key": {
			message: reader.Message{
				Content: []byte("{\"key\":\"value\"}"),
				Fields:  mapstr.M{},
			},
			config: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"ndjson": map[string]any{
							"target": "kubernetes.audit",
						},
					},
				},
			},
			expectedMessage: reader.Message{
				Content: []byte(""),
				Fields: mapstr.M{
					"kubernetes": mapstr.M{
						"audit": mapstr.M{
							"key": "value",
						},
					},
				},
			},
		},
		"JSON post processor with non-dotted target key": {
			message: reader.Message{
				Content: []byte("{\"key\":\"value\"}"),
				Fields:  mapstr.M{},
			},
			config: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"ndjson": map[string]any{
							"target": "kubernetes",
						},
					},
				},
			},
			expectedMessage: reader.Message{
				Content: []byte(""),
				Fields: mapstr.M{
					"kubernetes": mapstr.M{
						"key": "value",
					},
				},
			},
		},
		"JSON post processor with document ID": {
			message: reader.Message{
				Content: []byte("{\"key\":\"value\", \"my-id-field\":\"my-id\"}"),
				Fields:  mapstr.M{},
			},
			config: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"ndjson": map[string]any{
							"target":      "",
							"document_id": "my-id-field",
						},
					},
				},
			},
			expectedMessage: reader.Message{
				Content: []byte(""),
				Fields: mapstr.M{
					"key": "value",
				},
				Meta: mapstr.M{
					"_id": "my-id",
				},
			},
		},
		"JSON post processor with overwrite keys and under root": {
			message: reader.Message{
				Content: []byte("{\"key\": \"value\"}"),
				Fields: mapstr.M{
					"key":       "another-value",
					"other-key": "other-value",
				},
			},
			config: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"ndjson": map[string]any{
							"target":         "",
							"overwrite_keys": true,
						},
					},
				},
			},
			expectedMessage: reader.Message{
				Content: []byte(""),
				Fields: mapstr.M{
					"key":       "value",
					"other-key": "other-value",
				},
			},
		},
		"JSON post processor with type in message": {
			message: reader.Message{
				Content: []byte(`{"timestamp":"2016-04-05T18:47:18.444Z","level":"INFO","logger":"iapi.logger","thread":"JobCourier4","appInfo":{"appname":"SessionManager","appid":"Pooler","host":"demohost.mydomain.com","ip":"192.168.128.113","pid":13982},"userFields":{"ApplicationId":"PROFAPP_001","RequestTrackingId":"RetrieveTBProfileToken-6066477"},"source":"DataAccess\/FetchActiveSessionToken.process","msg":"FetchActiveSessionToken process ended", "type": "test"}`),
				Fields:  mapstr.M{},
			},
			config: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"ndjson": map[string]any{
							"target":         "",
							"overwrite_keys": true,
							"add_error_key":  true,
							"message_key":    "msg",
						},
					},
				},
			},
			expectedMessage: reader.Message{
				Content: []byte("FetchActiveSessionToken process ended"),
				Fields: mapstr.M{
					"appInfo": mapstr.M{
						"appname": "SessionManager",
						"appid":   "Pooler",
						"host":    "demohost.mydomain.com",
						"ip":      "192.168.128.113",
						"pid":     int64(13982),
					},
					"level":  "INFO",
					"logger": "iapi.logger",
					"userFields": mapstr.M{
						"ApplicationId":     "PROFAPP_001",
						"RequestTrackingId": "RetrieveTBProfileToken-6066477",
					},
					"msg":       "FetchActiveSessionToken process ended",
					"source":    "DataAccess/FetchActiveSessionToken.process",
					"thread":    "JobCourier4",
					"type":      "test",
					"timestamp": "2016-04-05T18:47:18.444Z",
				},
			},
		},
		"JSON post processor on invalid type in message": {
			message: reader.Message{
				Content: []byte(`{"timestamp":"2016-04-05T18:47:18.444Z","level":"INFO","logger":"iapi.logger","thread":"JobCourier4","appInfo":{"appname":"SessionManager","appid":"Pooler","host":"demohost.mydomain.com","ip":"192.168.128.113","pid":13982},"userFields":{"ApplicationId":"PROFAPP_001","RequestTrackingId":"RetrieveTBProfileToken-6066477"},"source":"DataAccess\/FetchActiveSessionToken.process","msg":"FetchActiveSessionToken process ended", "type": 5}`),
				Fields:  mapstr.M{},
			},
			config: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"ndjson": map[string]any{
							"target":         "",
							"overwrite_keys": true,
							"add_error_key":  true,
							"message_key":    "msg",
						},
					},
				},
			},
			expectedMessage: reader.Message{
				Content: []byte("FetchActiveSessionToken process ended"),
				Fields: mapstr.M{
					"appInfo": mapstr.M{
						"appname": "SessionManager",
						"appid":   "Pooler",
						"host":    "demohost.mydomain.com",
						"ip":      "192.168.128.113",
						"pid":     int64(13982),
					},
					"level":  "INFO",
					"logger": "iapi.logger",
					"userFields": mapstr.M{
						"ApplicationId":     "PROFAPP_001",
						"RequestTrackingId": "RetrieveTBProfileToken-6066477",
					},
					"msg":       "FetchActiveSessionToken process ended",
					"source":    "DataAccess/FetchActiveSessionToken.process",
					"thread":    "JobCourier4",
					"timestamp": "2016-04-05T18:47:18.444Z",
					"error": mapstr.M{
						"message": "type not overwritten (not string)",
						"type":    "json",
					},
				},
			},
		},
		"JSON post processor on invalid struct under type in message": {
			message: reader.Message{
				Content: []byte(`{"timestamp":"2016-04-05T18:47:18.444Z","level":"INFO","logger":"iapi.logger","thread":"JobCourier4","appInfo":{"appname":"SessionManager","appid":"Pooler","host":"demohost.mydomain.com","ip":"192.168.128.113","pid":13982},"userFields":{"ApplicationId":"PROFAPP_001","RequestTrackingId":"RetrieveTBProfileToken-6066477"},"source":"DataAccess\/FetchActiveSessionToken.process","msg":"FetchActiveSessionToken process ended", "type": {"hello": "shouldn't work"}}`),
				Fields:  mapstr.M{},
			},
			config: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"ndjson": map[string]any{
							"target":         "",
							"overwrite_keys": true,
							"add_error_key":  true,
							"message_key":    "msg",
						},
					},
				},
			},
			expectedMessage: reader.Message{
				Content: []byte("FetchActiveSessionToken process ended"),
				Fields: mapstr.M{
					"appInfo": mapstr.M{
						"appname": "SessionManager",
						"appid":   "Pooler",
						"host":    "demohost.mydomain.com",
						"ip":      "192.168.128.113",
						"pid":     int64(13982),
					},
					"level":  "INFO",
					"logger": "iapi.logger",
					"userFields": mapstr.M{
						"ApplicationId":     "PROFAPP_001",
						"RequestTrackingId": "RetrieveTBProfileToken-6066477",
					},
					"msg":       "FetchActiveSessionToken process ended",
					"source":    "DataAccess/FetchActiveSessionToken.process",
					"thread":    "JobCourier4",
					"timestamp": "2016-04-05T18:47:18.444Z",
					"error": mapstr.M{
						"message": "type not overwritten (not string)",
						"type":    "json",
					},
				},
			},
		},
	}

	logger := logptest.NewTestingLogger(t, "")
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := config.MustNewConfigFrom(test.config)
			var parsersConfig testParsersConfig
			err := cfg.Unpack(&parsersConfig)
			require.NoError(t, err)
			c, err := NewConfig(CommonConfig{MaxBytes: 1024, LineTerminator: readfile.AutoLineTerminator}, parsersConfig.Parsers)
			require.NoError(t, err)
			p, err := c.Create(msgReader(test.message), logger)
			require.NoError(t, err, "creating parsers")

			msg, _ := p.Next()
			require.Equal(t, test.expectedMessage, msg)
		})
	}

}

func TestContainerParser(t *testing.T) {
	tests := map[string]struct {
		lines            string
		parsers          map[string]any
		expectedMessages []reader.Message
	}{
		"simple docker lines": {
			lines: `{"log":"Fetching main repository github.com/elastic/beats...\n","stream":"stdout","time":"2016-03-02T22:58:51.338462311Z"}
{"log":"Fetching dependencies...\n","stream":"stdout","time":"2016-03-02T22:59:04.609292428Z"}
{"log":"Execute /scripts/packetbeat_before_build.sh\n","stream":"stdout","time":"2016-03-02T22:59:04.617434682Z"}
{"log":"patching file vendor/github.com/tsg/gopacket/pcap/pcap.go\n","stream":"stdout","time":"2016-03-02T22:59:04.626534779Z"}
`,
			parsers: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"container": map[string]any{},
					},
				},
			},
			expectedMessages: []reader.Message{
				reader.Message{
					Content: []byte("Fetching main repository github.com/elastic/beats...\n"),
					Fields: mapstr.M{
						"stream": "stdout",
					},
				},
				reader.Message{
					Content: []byte("Fetching dependencies...\n"),
					Fields: mapstr.M{
						"stream": "stdout",
					},
				},
				reader.Message{
					Content: []byte("Execute /scripts/packetbeat_before_build.sh\n"),
					Fields: mapstr.M{
						"stream": "stdout",
					},
				},
				reader.Message{
					Content: []byte("patching file vendor/github.com/tsg/gopacket/pcap/pcap.go\n"),
					Fields: mapstr.M{
						"stream": "stdout",
					},
				},
			},
		},
		"CRI docker lines": {
			lines: `2017-09-12T22:32:21.212861448Z stdout F 2017-09-12 22:32:21.212 [INFO][88] table.go 710: Invalidating dataplane cache
`,
			parsers: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"container": map[string]any{
							"format": "cri",
						},
					},
				},
			},
			expectedMessages: []reader.Message{
				reader.Message{
					Content: []byte("2017-09-12 22:32:21.212 [INFO][88] table.go 710: Invalidating dataplane cache\n"),
					Fields: mapstr.M{
						"stream": "stdout",
					},
				},
			},
		},
		"corrupt docker lines are skipped": {
			lines: `{"log":"Fetching main repository github.com/elastic/beats...\n","stream":"stdout","time":"2016-03-02T22:58:51.338462311Z"}
"log":"Fetching dependencies...\n","stream":"stdout","time":"2016-03-02T22:59:04.609292428Z"}
{"log":"Execute /scripts/packetbeat_before_build.sh\n","stream":"stdout","time":"2016-03-02T22:59:04.617434682Z"}
`,
			parsers: map[string]any{
				"parsers": []map[string]any{
					map[string]any{
						"container": map[string]any{},
					},
				},
			},
			expectedMessages: []reader.Message{
				reader.Message{
					Content: []byte("Fetching main repository github.com/elastic/beats...\n"),
					Fields: mapstr.M{
						"stream": "stdout",
					},
				},
				reader.Message{
					Content: []byte("Execute /scripts/packetbeat_before_build.sh\n"),
					Fields: mapstr.M{
						"stream": "stdout",
					},
				},
			},
		},
	}

	logger := logptest.NewTestingLogger(t, "")
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := config.MustNewConfigFrom(test.parsers)
			var parsersConfig testParsersConfig
			err := cfg.Unpack(&parsersConfig)
			require.NoError(t, err)
			c, err := NewConfig(CommonConfig{MaxBytes: 1024, LineTerminator: readfile.AutoLineTerminator}, parsersConfig.Parsers)
			require.NoError(t, err)
			p, err := c.Create(testReader(test.lines), logger)
			require.NoError(t, err, "creating parsers")

			i := 0
			msg, err := p.Next()
			for err == nil {
				require.Equal(t, test.expectedMessages[i].Content, msg.Content)
				require.Equal(t, test.expectedMessages[i].Fields, msg.Fields)
				i++
				msg, err = p.Next()
			}
		})
	}
}

func TestParserIncludeMessages(t *testing.T) {
	parserConfig := map[string]any{
		"parsers": []map[string]any{
			{
				"include_message": map[string]any{
					"patterns": []string{"^INCLUDE"},
				},
			},
		},
	}

	lines := "INCLUDE - FOO\ndo not include this line\n\nINCLUDE BAR\n"
	expectedMessages := []string{
		"INCLUDE - FOO\n",
		"INCLUDE BAR\n",
	}

	cfg := config.MustNewConfigFrom(parserConfig)
	var c inputParsersConfig
	err := cfg.Unpack(&c)
	require.NoError(t, err)

	logger := logptest.NewTestingLogger(t, "")
	p, err := c.Parsers.Create(testReader(lines), logger)
	require.NoError(t, err, "creating parsers")

	readMsgs := []string{}
	msg, err := p.Next()
	for err == nil {
		readMsgs = append(readMsgs, string(msg.Content))
		msg, err = p.Next()
	}

	require.Equal(t, expectedMessages, readMsgs, "fii")
}

// TestCreateConcurrent builds and drains parser chains from one Config in
// parallel. Run with -race to catch chains mutating the shared parser configs.
func TestCreateConcurrent(t *testing.T) {
	const auditdLine = `type=SYSCALL msg=audit(1485893834.891:18877199): arch=c000003e syscall=59 success=yes exit=0 a0=7f095d0a4b88 items=2 ppid=1234 pid=5678 auid=1000 uid=0 gid=0 comm="ls" exe="/bin/ls" key=(null)`
	tests := map[string]struct {
		parsers []map[string]any
		lines   string
		want    []string
	}{
		"ndjson, multiline pattern and include_message": {
			parsers: []map[string]any{
				{"ndjson": map[string]any{"message_key": "log"}},
				{"multiline": map[string]any{"match": "after", "negate": true, "pattern": `^\[log\]`}},
				{"include_message": map[string]any{"patterns": []string{`^\[log\] first`}}},
			},
			lines: `{"log":"[log] first\n"}
{"log":" continued"}
{"log":"[log] second\n"}
{"log":" dropped with second"}
`,
			want: []string{"[log] first\n\n continued"},
		},
		"container and multiline count": {
			parsers: []map[string]any{
				{"container": map[string]any{"format": "docker"}},
				{"multiline": map[string]any{"type": "count", "count_lines": 2}},
			},
			lines: `{"log":"a\n","stream":"stdout","time":"2016-03-02T22:58:51.338462311Z"}
{"log":"b\n","stream":"stdout","time":"2016-03-02T22:58:51.338462311Z"}
{"log":"c\n","stream":"stdout","time":"2016-03-02T22:58:51.338462311Z"}
{"log":"d\n","stream":"stdout","time":"2016-03-02T22:58:51.338462311Z"}
`,
			want: []string{"a\n\nb\n", "c\n\nd\n"},
		},
		"syslog and multiline while_pattern": {
			parsers: []map[string]any{
				{"syslog": map[string]any{"format": "rfc3164", "timezone": "America/New_York"}},
				{"multiline": map[string]any{"type": "while_pattern", "pattern": `^cont`}},
			},
			lines: `<13>Jan 12 12:32:15 host proc[1]: first
<13>Jan 12 12:32:16 host proc[1]: cont 1
<13>Jan 12 12:32:17 host proc[1]: cont 2
<13>Jan 12 12:32:18 host proc[1]: last
`,
			want: []string{"first\n", "cont 1\n\ncont 2\n", "last\n"},
		},
		"auditd": {
			parsers: []map[string]any{
				{"auditd": map[string]any{"mode": "parse"}},
			},
			lines: auditdLine + "\n",
			want:  []string{auditdLine + "\n"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var c inputParsersConfig
			cfg := config.MustNewConfigFrom(map[string]any{"parsers": tc.parsers})
			require.NoError(t, cfg.Unpack(&c), "unpacking parsers config")
			logger := logptest.NewTestingLogger(t, "")

			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					p, err := c.Parsers.Create(testReader(tc.lines), logger)
					if !assert.NoError(t, err, "creating parsers") {
						return
					}
					defer func() { assert.NoError(t, p.Close(), "closing parsers") }()

					var got []string
					for {
						msg, err := p.Next()
						if err != nil {
							assert.ErrorIs(t, err, io.EOF, "reading parser chain")
							break
						}
						got = append(got, string(msg.Content))
					}
					assert.Equal(t, tc.want, got, "message contents read from the parser chain")
				})
			}
			wg.Wait()
		})
	}
}

// TestConfigEmptyParsersDifferFromUnset checks that "parsers: []" is not
// reflect.DeepEqual to a config without parsers, which inputs rely on.
func TestConfigEmptyParsersDifferFromUnset(t *testing.T) {
	var unset, empty Config
	require.NoError(t, config.NewConfig().Unpack(&unset), "unpacking config without parsers")
	require.NoError(t, config.MustNewConfigFrom(map[string]any{"parsers": []any{}}).Unpack(&empty), "unpacking config with empty parsers")
	assert.NotEqual(t, unset, empty, "config with \"parsers: []\" must differ from one without parsers")
}

// TestSyslogTimezonePerConfig checks that a syslog parser keeps its configured
// timezone after other configs are unpacked, and that none changes time.Local.
func TestSyslogTimezonePerConfig(t *testing.T) {
	localName := time.Local.String()
	unpack := func(tz string) Config {
		var c inputParsersConfig
		cfg := config.MustNewConfigFrom(map[string]any{"parsers": []map[string]any{
			{"syslog": map[string]any{"format": "rfc3164", "timezone": tz}},
		}})
		require.NoError(t, cfg.Unpack(&c), "unpacking syslog parser with timezone %q", tz)
		return c.Parsers
	}
	newYork := unpack("America/New_York")
	_ = unpack("Asia/Kathmandu")

	in := msgReader(reader.Message{Content: []byte("<13>Jan 12 12:32:15 host proc[1]: hello")})
	p, err := newYork.Create(in, logptest.NewTestingLogger(t, ""))
	require.NoError(t, err, "creating parsers")
	msg, err := p.Next()
	require.NoError(t, err, "reading syslog message")

	assert.Equal(t, "America/New_York", msg.Ts.Location().String(), "timezone of the parsed timestamp")
	assert.Equal(t, localName, time.Local.String(), "unpacking syslog timezones changed time.Local")
}

type testParsersConfig struct {
	Parsers []config.Namespace `struct:"parsers"`
}

func testReader(lines string) reader.Reader {
	encF, _ := encoding.FindEncoding("")
	reader := strings.NewReader(lines)
	enc, err := encF(reader)
	if err != nil {
		panic(err)
	}
	r, err := readfile.NewEncodeReader(io.NopCloser(reader), readfile.Config{
		Codec:      enc,
		BufferSize: 1024,
		Terminator: readfile.AutoLineTerminator,
		MaxBytes:   1024,
	}, logp.NewNopLogger())
	if err != nil {
		panic(err)
	}

	return r
}

func msgReader(m reader.Message) reader.Reader {
	return &messageReader{
		message: m,
	}
}

type messageReader struct {
	message reader.Message
	read    bool
}

func (r *messageReader) Next() (reader.Message, error) {
	if r.read {
		return reader.Message{}, io.EOF
	}
	r.read = true
	return r.message, nil
}

func (r *messageReader) Close() error {
	r.message = reader.Message{}
	r.read = false
	return nil
}

// createFlushPipeline builds the parsers on top of src followed by a
// readfile.LimitReader, like filestream's reader pipeline.
func createFlushPipeline(t *testing.T, src reader.Reader, maxBytes int, parsers ...map[string]any) reader.Reader {
	t.Helper()
	cfg := config.MustNewConfigFrom(map[string]any{"parsers": parsers})
	var parsersConfig testParsersConfig
	require.NoError(t, cfg.Unpack(&parsersConfig), "unpacking parsers config")
	c, err := NewConfig(CommonConfig{MaxBytes: cfgtype.ByteSize(maxBytes), LineTerminator: readfile.AutoLineTerminator}, parsersConfig.Parsers)
	require.NoError(t, err, "creating parsers config")
	p, err := c.Create(src, logp.NewNopLogger())
	require.NoError(t, err, "creating parsers")
	return readfile.NewLimitReader(p, maxBytes)
}

func logFlags(t *testing.T, msg reader.Message) []string {
	t.Helper()
	v, err := msg.Fields.GetValue("log.flags")
	if err != nil {
		return nil
	}
	flags, ok := v.([]string)
	require.True(t, ok, "log.flags must be a []string, got %T", v)
	return flags
}

// TestFlushPendingThroughParsers verifies that PendingDeadline and
// FlushPending reach a multiline reader through every parser that can wrap it,
// and that a flushed message is processed by those parsers like a message
// returned by Next.
func TestFlushPendingThroughParsers(t *testing.T) {
	multilineCfg := map[string]any{
		"multiline": map[string]any{"type": "pattern", "pattern": `^[ \t]+`, "match": "after"},
	}

	tests := map[string]struct {
		parsers     []map[string]any
		lines       []string
		resetsBytes bool
		check       func(t *testing.T, msg reader.Message)
	}{
		"multiline then ndjson": {
			parsers: []map[string]any{
				multilineCfg,
				{"ndjson": map[string]any{"target": "json"}},
			},
			lines: []string{`{"msg":"a",`, `  "n":1}`},
			check: func(t *testing.T, msg reader.Message) {
				assert.Empty(t, string(msg.Content), "content is replaced by the decoded JSON")
				v, err := msg.Fields.GetValue("json.msg")
				require.NoError(t, err, "json.msg must be decoded from the flushed message")
				assert.Equal(t, "a", v, "json.msg")
				v, err = msg.Fields.GetValue("json.n")
				require.NoError(t, err, "json.n must be decoded from the flushed message")
				assert.EqualValues(t, 1, v, "json.n")
				assert.Equal(t, []string{"multiline"}, logFlags(t, msg), "flags kept from multiline")
			},
		},
		"multiline then syslog": {
			parsers: []map[string]any{
				multilineCfg,
				{"syslog": map[string]any{"format": "rfc5424"}},
			},
			lines: []string{
				`<165>1 2003-10-11T22:14:15.003Z mymachine.example.com evntslog 1024 ID47 - first`,
				`  second`,
			},
			resetsBytes: true,
			check: func(t *testing.T, msg reader.Message) {
				assert.Equal(t, "first\n  second", string(msg.Content), "syslog message")
				v, err := msg.Fields.GetValue("log.syslog.hostname")
				require.NoError(t, err, "syslog fields must be added to the flushed message")
				assert.Equal(t, "mymachine.example.com", v, "syslog hostname")
				assert.Equal(t, time.Date(2003, 10, 11, 22, 14, 15, 3000000, time.UTC), msg.Ts.UTC(), "syslog timestamp")
			},
		},
		"multiline then include_message matching": {
			parsers: []map[string]any{
				multilineCfg,
				{"include_message": map[string]any{"patterns": []string{"^ERROR"}}},
			},
			lines: []string{"ERROR boom", "  at main"},
			check: func(t *testing.T, msg reader.Message) {
				assert.Equal(t, "ERROR boom\n  at main", string(msg.Content), "content")
				assert.False(t, msg.IsEmpty(), "matching message must not be dropped")
			},
		},
		"multiline then include_message dropping": {
			parsers: []map[string]any{
				multilineCfg,
				{"include_message": map[string]any{"patterns": []string{"^ERROR"}}},
			},
			lines: []string{"INFO fine", "  at main"},
			check: func(t *testing.T, msg reader.Message) {
				assert.True(t, msg.IsEmpty(), "dropped message must be empty so it is not published")
				assert.Empty(t, msg.Content, "dropped message content")
				assert.Zero(t, msg.Bytes, "dropped message bytes")
				assert.Equal(t, len("INFO fine")+1+len("  at main")+1, msg.Offset,
					"the dropped bytes of both lines (with newlines) must be reported in Offset")
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			src := readertest.NewScriptedReader()
			for _, l := range tc.lines {
				src.Push(readertest.LineStep(l))
			}
			src.Push(readertest.WouldBlockStep)
			r := createFlushPipeline(t, src, 1024, tc.parsers...)

			pending, _ := reader.PendingDeadline(r)
			assert.False(t, pending, "nothing pending before reading")

			_, err := r.Next()
			require.ErrorIs(t, err, reader.ErrWouldBlock, "ErrWouldBlock must reach the caller")

			pending, deadline := reader.PendingDeadline(r)
			require.True(t, pending, "multiline must report its buffered lines through the parsers")
			assert.False(t, deadline.IsZero(), "multiline timeout must yield a deadline")

			msg, ok, err := reader.FlushPending(r, true)
			require.NoError(t, err, "FlushPending")
			require.True(t, ok, "FlushPending must reach the multiline reader")
			if tc.check != nil {
				tc.check(t, msg)
			}
			// The syslog parser replaces Bytes with the length of the parsed message.
			// TODO(Tiago): File an issue for syslog parser
			if !msg.IsEmpty() && !tc.resetsBytes {
				assert.Equal(t, len(tc.lines[0])+1+len(tc.lines[1])+1, msg.Bytes, "bytes read by the flushed message")
			}

			pending, _ = reader.PendingDeadline(r)
			assert.False(t, pending, "nothing pending after the flush")
			_, ok, err = reader.FlushPending(r, true)
			require.NoError(t, err, "second FlushPending")
			assert.False(t, ok, "nothing left to flush")
		})
	}
}

// TestContainerParserPartialLineWouldBlock verifies that a partial CRI line
// interrupted by ErrWouldBlock is buffered until the final chunk arrives.
func TestContainerParserPartialLineWouldBlock(t *testing.T) {
	const ts = "2017-09-12T22:32:21.212861448Z"
	first, partial, last := ts+" stdout F first", ts+" stdout P   sec", ts+" stdout F ond"

	src := readertest.NewScriptedReader(
		readertest.LineStep(first),
		readertest.LineStep(partial),
		readertest.WouldBlockStep,
	)
	r := createFlushPipeline(t, src, 1024,
		map[string]any{"container": map[string]any{"format": "cri"}},
		map[string]any{"multiline": map[string]any{"type": "pattern", "pattern": `^[ \t]+`, "match": "after"}},
	)

	_, err := r.Next()
	require.ErrorIs(t, err, reader.ErrWouldBlock, "stall in the middle of a partial line")

	msg, ok, err := reader.FlushPending(r, true)
	require.NoError(t, err, "FlushPending")
	require.True(t, ok, "complete first line is buffered by multiline")
	assert.Equal(t, "first", string(msg.Content), "flushed content excludes partial line")
	assert.Equal(t, len(first)+1, msg.Bytes, "flushed bytes exclude partial line")

	src.Push(readertest.LineStep(last))
	msg, err = r.Next()
	require.NoError(t, err, "reading rest of partial line")
	assert.Equal(t, "  second", string(msg.Content), "partial line joined")
	assert.Equal(t, len(partial)+1+len(last)+1, msg.Bytes, "bytes of both chunks")
}
