// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package cel

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/go-cmp/cmp"
	"github.com/icholy/digest"
	"go.opentelemetry.io/otel/attribute"

	v2 "github.com/elastic/beats/v7/filebeat/input/v2"
	inputcursor "github.com/elastic/beats/v7/filebeat/input/v2/input-cursor"
	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/version"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/pkg/paths"
	"github.com/elastic/beats/v7/pkg/useragent"
	"github.com/elastic/beats/v7/x-pack/filebeat/input/internal/jwtauth"
)

var runRemote = flag.Bool("run_remote", false, "run tests using remote endpoints")

var userAgent = useragent.UserAgent("Filebeat", version.GetDefaultVersion(), "", "", "")

var inputTests = []struct {
	name                string
	remote              bool
	server              func(*testing.T, http.HandlerFunc, map[string]any)
	handler             http.HandlerFunc
	config              map[string]any
	time                func() time.Time
	persistCursor       map[string]any
	want                []map[string]any
	wantCursor          []map[string]any
	wantErr             error
	prepare             func() error
	wantFile            string
	wantNoFile          string
	wantTraceNotContain []string
	wantTraceContain    []string
}{
	// Autonomous tests (no FS or net dependency).
	{
		name: "hello_world",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":"Hello, World!"}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "Hello, World!"},
		},
	},
	{
		name: "hello_world_sprintf",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":sprintf("Hello, %s!", ["World"])}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "Hello, World!"},
		},
	},
	{
		name: "hello_world_time",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":{"Hello, World!": now}}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		time: func() time.Time { return time.Date(2010, 2, 8, 0, 0, 0, 0, time.UTC) },
		want: []map[string]any{{
			"message": map[string]any{
				"Hello, World!": "2010-02-08T00:00:00Z",
			},
		}},
	},
	{
		name: "hello_world_sum",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":string(sum([1,2,3,4]))}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{{
			"message": "10",
		}},
	},
	{
		name: "hello_world_bytes",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":string(hex_decode("68656c6c6f20776f726c64"))}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{{
			"message": "hello world",
		}},
	},
	{
		name: "hello_world_front_and_tail_2",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":front([1,2,3,4,5],2)}, {"message":tail([1,2,3,4,5],2)}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": []any{1.0, 2.0}},
			{"message": []any{3.0, 4.0, 5.0}},
		},
	},
	{
		name: "bad_events_type",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":["Hello, World!"]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		wantErr: fmt.Errorf("unexpected type returned for evaluation events: %T", "Hello, World!"),
	},
	{
		name: "hello_world_non_nil_state",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":"Hello, World!"}]}`,
			"state":    map[string]any{},
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "Hello, World!"},
		},
	},
	{
		name: "what_is_next",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":"Hello, World!"}],"cursor":[{"todo":"What's next?"}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "Hello, World!"},
		},
		wantCursor: []map[string]any{
			{"todo": "What's next?"},
		},
	},
	{
		name: "bad_cursor_type",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":"Hello, World!"}],"cursor":["What's next?"]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		wantErr: fmt.Errorf("unexpected type returned for evaluation cursor element: %T", "What's next?"),
	},
	{
		name: "show_state",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[state]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"url": ""},
		},
	},
	{
		name: "show_provided_state",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[state]}`,
			"state": map[string]any{
				"we":   "can",
				"put":  []string{"a", "bunch"},
				"of":   "stuff",
				"here": "!",
			},
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{
				"we":   "can",
				"put":  []any{"a", "bunch"}, // We lose typing.
				"of":   "stuff",
				"here": "!",
				"url":  "",
			},
		},
	},
	{
		name: "iterative_state",
		config: map[string]any{
			"interval": 1,
			"program": `
	{
		"events":[
			{"message": state.data[state.cursor.next]},
		],
		"cursor":[
			{"next": int(state.cursor.next)+1}, // Ensure we have a number index.
		],
		"data": state.data, // Make sure we have this for the next iteration.
	}
	`,
			"state": map[string]any{
				"data":   []string{"first", "second", "third"},
				"cursor": map[string]int{"next": 0},
			},
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "first"},
			{"message": "second"},
			{"message": "third"},
		},
		wantCursor: []map[string]any{
			// The serialisation of numbers is to float when under 1<<53 (strings above).
			// This is not visible within CEL, but presents in Go testing.
			{"next": 1.0},
			{"next": 2.0},
			{"next": 3.0},
		},
	},
	{
		name: "iterative_state_implicit_initial_cursor",
		config: map[string]any{
			"interval": 1,
			"program": `
	int(has(state.cursor) && has(state.cursor.next) ? state.cursor.next : 0).as(index, {
		"events":[
			{"message": state.data[index]},
		],
		"cursor":[
			{"next": index+1},
		],
		"data": state.data, // Make sure we have this for the next iteration.
	})
	`,
			"state": map[string]any{
				"data": []string{"first", "second", "third"},
			},
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "first"},
			{"message": "second"},
			{"message": "third"},
		},
		wantCursor: []map[string]any{
			// The serialisation of numbers is to float when under 1<<53 (strings above).
			// This is not visible within CEL, but presents in Go testing.
			{"next": 1.0},
			{"next": 2.0},
			{"next": 3.0},
		},
	},
	{
		name: "iterative_state_provided_stored_cursor",
		config: map[string]any{
			"interval": 1,
			"program": `
	{
		"events":[
			{"message": state.data[state.cursor.next]},
		],
		"cursor":[
			{"next": int(state.cursor.next)+1}, // Ensure we have a number index.
		],
		"data": state.data, // Make sure we have this for the next iteration.
	}
	`,
			"state": map[string]any{
				"data":   []string{"first", "second", "third"},
				"cursor": map[string]int{"next": 0},
			},
			"resource": map[string]any{
				"url": "",
			},
		},
		persistCursor: map[string]any{
			"next": 1,
		},
		want: []map[string]any{
			{"message": "second"},
			{"message": "third"},
		},
		wantCursor: []map[string]any{
			// The serialisation of numbers is to float when under 1<<53 (strings above).
			// This is not visible within CEL, but presents in Go testing.
			{"next": 2.0},
			{"next": 3.0},
		},
	},
	{
		name: "iterative_state_implicit_initial_cursor_provided_stored_cursor",
		config: map[string]any{
			"interval": 1,
			"program": `
	int(has(state.cursor) && has(state.cursor.next) ? state.cursor.next : 0).as(index, {
		"events":[
			{"message": state.data[index]},
		],
		"cursor":[
			{"next": index+1},
		],
		"data": state.data, // Make sure we have this for the next iteration.
	})
	`,
			"state": map[string]any{
				"data": []string{"first", "second", "third"},
			},
			"resource": map[string]any{
				"url": "",
			},
		},
		persistCursor: map[string]any{
			"next": 1,
		},
		want: []map[string]any{
			{"message": "second"},
			{"message": "third"},
		},
		wantCursor: []map[string]any{
			// The serialisation of numbers is to float when under 1<<53 (strings above).
			// This is not visible within CEL, but presents in Go testing.
			{"next": 2.0},
			{"next": 3.0},
		},
	},
	{
		name: "strings_split",
		config: map[string]any{
			"interval": 1,
			"program": `
	{
		"events": state.data.split(":").map(s,
			{
				"message": s
			}
		)
	}
	`,
			"state": map[string]any{
				"data": "first:second:third",
			},
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "first"},
			{"message": "second"},
			{"message": "third"},
		},
	},
	{
		name: "optional_types",
		config: map[string]any{
			"interval": 1,
			// Program returns a compilation error if optional types are not enabled.
			"program": `{"events":[
				has(state.?field.?does.?not.exist) ?
					{"message":"Hello, World!"}
				:
					{"message":"Hello, Void!"}
			]}`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "Hello, Void!"},
		},
	},
	{
		name: "env_var_static",
		config: map[string]any{
			"interval": 1,
			"allowed_environment": []string{
				"CELTESTENVVAR",
				"NONCELTESTENVVAR",
			},
			"program": `{"events":[
				{"message":env.?CELTESTENVVAR.orValue("not present")},
				{"message":env.?NONCELTESTENVVAR.orValue("not present")},
				{"message":env.?DISALLOWEDCELTESTENVVAR.orValue("not present")},
			]}`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "TESTVALUE"},
			{"message": "not present"},
			{"message": "not present"},
		},
	},
	{
		name: "env_var_dynamic",
		config: map[string]any{
			"interval": 1,
			"allowed_environment": []string{
				"CELTESTENVVAR",
				"NONCELTESTENVVAR",
			},
			"program": `{"events": ["CELTESTENVVAR","NONCELTESTENVVAR","DISALLOWEDCELTESTENVVAR"].map(k,
				{"message":env[?k].orValue("not present")}
			)}`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "TESTVALUE"},
			{"message": "not present"},
			{"message": "not present"},
		},
	},
	{
		// This test exists purely to demonstrate that the lib is available.
		name: "aws_signing_static",
		config: map[string]any{
			"interval": 1,
			"program": `{"events": [{
				"message": post_request("http://www.example.com/", "text/plain", "request data").sign_aws_from_static(
					"id", "long_enough_secret", "token", // secret must be longer than 112 bits for FIPS140 tests to pass.
					{
						"service": "service",
						"region": "region",
						"sign_time": timestamp("2009-11-10T23:00:00Z"),
						"no_hoist": false,
						"no_escape": false,
						"disable_session_token": false,
					}
				).Header.Authorization[?0].orValue("nope")
			}]}`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "AWS4-HMAC-SHA256 Credential=id/20091110/region/service/aws4_request, SignedHeaders=content-length;content-type;host;x-amz-date;x-amz-security-token, Signature=ad27046c0009e06c6626e6009ba2af96027f4893b7a190ab67aaec85becb25cd"},
		},
	},
	{
		// This test exists purely to demonstrate that the lib is available.
		name: "optional_types_v2",
		config: map[string]any{
			"interval": 1,
			"program": `{"events": [{
				"message": optional.unwrap([optional.of(42), optional.none()]).encode_json(),
			}]}`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "[42]"},
		},
	},
	{
		// This test exists purely to demonstrate that the lib is available.
		name: "two_var_comprehension_v2",
		config: map[string]any{
			"interval": 1,
			"program": `{"events": [{
				"message": {'hello': 'world'}.transformMap(k, v, v + '!').encode_json(),
			}]}`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": `{"hello":"world!"}`},
		},
	},
	{
		name: "timestamp_round",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":timestamp("2009-11-10T23:00:00Z").round(duration("24h"))}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{{
			"message": "2009-11-11T00:00:00Z",
		}},
	},
	{
		name: "timestamp_truncate",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":timestamp("2009-11-10T23:00:00Z").truncate(duration("24h"))}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{{
			"message": "2009-11-10T00:00:00Z",
		}},
	},

	// Emit tests.
	{
		name: "emit_no_cursor",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[], "emit_result": [{"message":"hello"},{"message":"world"}].emit(e, e)}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "hello"},
			{"message": "world"},
		},
	},
	{
		name: "emit_with_cursor",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[], "emit_result": [{"message":"hello","id":1},{"message":"world","id":2}].emit(e, {"message":e.message}, {"id":e.id})}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"message": "hello"},
			{"message": "world"},
		},
		wantCursor: []map[string]any{
			{"id": int64(1)},
			{"id": int64(2)},
		},
	},

	// Emit error-handling pattern (mirrors the documented example).
	{
		name: "emit_error_handling_success",
		config: map[string]any{
			"interval": 1,
			"program": `
	[{"msg":"a"},{"msg":"b"}].emit(e, e, {"id": e.msg}).as(r,
		has(r.error) ?
			{"events": [{"error": r.error}]}
		:
			{"events": [r], "cursor": [r.cursor]}
	)
	`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"msg": "a"},
			{"msg": "b"},
			{"published": float64(2), "cursor": map[string]any{"id": "b"}},
		},
		wantCursor: []map[string]any{
			{"id": "a"},
			{"id": "b"},
			{"id": "b"},
		},
	},
	{
		name: "emit_error_handling_failure",
		config: map[string]any{
			"interval": 1,
			"program": `
	[{"msg":"a"}, "bad"].emit(e, e, {"id": "x"}).as(r,
		has(r.error) ?
			{"events": [{"error": r.error}]}
		:
			{"events": [r], "cursor": [r.cursor]}
	)
	`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"msg": "a"},
			{"error": "emit: event must be a map, got string"},
		},
		wantCursor: []map[string]any{
			{"id": "x"},
		},
	},

	// Stream decode tests.
	{
		name: "decode_csv_stream_lazy_gzip",
		config: map[string]any{
			"interval": 1,
			"program": `
	base64_decode(
		// base64 encoded gzip compressed:
		//  name,age,city
		//  Alice,30,New York
		//  Bob,25,London
		"H4sIAAAAAAAAA8tLzE3VSUxP1UnOLKnkcszJTE7VMTbQ8UstV4jML8rmcspP0jEy1fHJz0vJz+MCACmhrnIuAAAA"
	).stream_gzip().decode_csv_stream_lazy().map(row,
		row
	).as(rows,
		{"events": rows}
	)
	`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"name": "Alice", "age": "30", "city": "New York"},
			{"name": "Bob", "age": "25", "city": "London"},
		},
	},
	{
		name: "decode_csv_stream_lazy_no_header_gzip",
		config: map[string]any{
			"interval": 1,
			"program": `
	base64_decode(
		// base64 encoded gzip compressed:
		//  Alice,30,New York
		//  Bob,25,London
		"H4sIAAAAAAAAA3PMyUxO1TE20PFLLVeIzC/K5nLKT9IxMtXxyc9Lyc/jAgAMH1FQIAAAAA=="
	).stream_gzip().decode_csv_stream_lazy_no_header().map(row,
		{"fields": row}
	).as(rows,
		{"events": rows}
	)
	`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"fields": []any{"Alice", "30", "New York"}},
			{"fields": []any{"Bob", "25", "London"}},
		},
	},
	{
		name: "decode_lines_gzip",
		config: map[string]any{
			"interval": 1,
			"program": `
	base64_decode(
		// base64 encoded gzip compressed:
		//  hello world
		//  foo bar
		//  baz qux
		"H4sIAAAAAAAAA8tIzcnJVyjPL8pJ4UrLz1dISiziSkqsUigsreACAEowrZIcAAAA"
	).stream_gzip().decode_lines().map(line,
		{"line": line}
	).as(lines,
		{"events": lines}
	)
	`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"line": "hello world"},
			{"line": "foo bar"},
			{"line": "baz qux"},
		},
	},
	{
		name: "emit_with_decode_lines_gzip",
		config: map[string]any{
			"interval": 1,
			"program": `
	base64_decode(
		// base64 encoded gzip compressed:
		//  hello world
		//  foo bar
		//  baz qux
		"H4sIAAAAAAAAA8tIzcnJVyjPL8pJ4UrLz1dISiziSkqsUigsreACAEowrZIcAAAA"
	).stream_gzip().decode_lines().emit(line,
		{"line": line}
	).as(result,
		{
			"events": [],
			"emit_result": result,
		}
	)
	`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"line": "hello world"},
			{"line": "foo bar"},
			{"line": "baz qux"},
		},
	},
	{
		name: "decode_json_stream_lazy_bzip2",
		config: map[string]any{
			"interval": 1,
			"program": `
	base64_decode(
		// base64 encoded bzip2 compressed:
		//  {"id":"a"}
		//  {"id":"b"}
		"QlpoOTFBWSZTWXDyMnQAAAlZgAAQEAAAEDQgAAogADEGTEBVTQ02pHnUZmEUinxdyRThQkHDyMnQ"
	).stream_bzip2().decode_json_stream_lazy().map(e, e).as(events,
		{"events": events}
	)
	`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"id": "a"},
			{"id": "b"},
		},
	},
	{
		// An archive like the hourly feed of a service that provides a
		// .tar.bz2 of bzip2 compressed NDJSON files.
		name: "stream_tar_bzip2_all_entries",
		config: map[string]any{
			"interval": 1,
			"program": `
	base64_decode(
		// base64 encoded bzip2 compressed tar archive holding a directory
		// and two bzip2 compressed NDJSON files:
		//  d/m1.ndjson.bz2: {"id":"a"} {"id":"b"}
		//  d/m2.ndjson.bz2: {"id":"c"}
		"QlpoOTFBWSZTWVG1EEEAAJh//8/2RABjAf+gdBYqM3VT3jRMEAIQJAAARAxiRCAwABQIMADWsDUpk0DQAAAAGgBk0ZA0GEaZpqDSiemhNNAxGgyAAAAGgAAAA0VPU0PUyADIZAAAANAAAAA0GGQ3+EUvCIHJQgA280HxEAmENYQdlwXQvDBMpGRJUQSSQAMEZhQwGEEhaoYQBTu9wklUsjOTwmeVwWswaiYyXDBAiBxhWIiODN1zB4wNZGwWkvqqYTKSuso6gc4ySgkdFPXCckbygwObNsWURHAK8QsrCRDLsYBhMigLPfzCBgJDoGRHDY1qkaDhNyBGiPuB40gthwq6H3a6rivQPAx7MBZgMaIQD+LuSKcKEgo2oggg"
	).stream_bzip2().stream_tar().stream_bzip2().decode_json_stream_lazy().map(e, e).as(events,
		{"events": events}
	)
	`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"id": "a"},
			{"id": "b"},
			{"id": "c"},
		},
	},
	{
		// Indexes count only regular files, so index 1 is the second file
		// and not the first file after the directory entry.
		name: "stream_tar_bzip2_entry_by_index",
		config: map[string]any{
			"interval": 1,
			"program": `
	base64_decode(
		// The archive in stream_tar_bzip2_all_entries.
		"QlpoOTFBWSZTWVG1EEEAAJh//8/2RABjAf+gdBYqM3VT3jRMEAIQJAAARAxiRCAwABQIMADWsDUpk0DQAAAAGgBk0ZA0GEaZpqDSiemhNNAxGgyAAAAGgAAAA0VPU0PUyADIZAAAANAAAAA0GGQ3+EUvCIHJQgA280HxEAmENYQdlwXQvDBMpGRJUQSSQAMEZhQwGEEhaoYQBTu9wklUsjOTwmeVwWswaiYyXDBAiBxhWIiODN1zB4wNZGwWkvqqYTKSuso6gc4ySgkdFPXCckbygwObNsWURHAK8QsrCRDLsYBhMigLPfzCBgJDoGRHDY1qkaDhNyBGiPuB40gthwq6H3a6rivQPAx7MBZgMaIQD+LuSKcKEgo2oggg"
	).stream_bzip2().stream_tar(1).stream_bzip2().decode_json_stream_lazy().map(e, e).as(events,
		{"events": events}
	)
	`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"id": "c"},
		},
	},
	{
		name: "mime_bzip2",
		config: map[string]any{
			"interval": 1,
			"program": `
	base64_decode(
		// The data in decode_json_stream_lazy_bzip2.
		"QlpoOTFBWSZTWXDyMnQAAAlZgAAQEAAAEDQgAAogADEGTEBVTQ02pHnUZmEUinxdyRThQkHDyMnQ"
	).mime("application/x-bzip2").as(text,
		{"events": [{"text": string(text)}]}
	)
	`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"text": "{\"id\":\"a\"}\n{\"id\":\"b\"}\n"},
		},
	},
	{
		name: "mime_tar",
		config: map[string]any{
			"interval": 1,
			"program": `
	base64_decode(
		// base64 encoded bzip2 compressed tar archive holding a directory
		// and the files a.txt and b.txt:
		"QlpoOTFBWSZTWUGac1wAAG9bgMmQQAH/gAAhdgGewAQoIAB0G1U09IQ9QNpG2lA8oJJQNGhoAAA4J4PKF88ZDkkMyRLbC0jpFXGMnpwgYFrWR6IlHqRWggVE+YG6Ydau0FRcMssEyzUFjAN6GELX+Ts0yxdXGsrnMkC/i7kinChIIM05rgA="
	).mime("application/x-bzip2").mime("application/x-tar").File.map(f,
		{"name": f.Name, "type": f.Type, "data": string(f.Data)}
	).as(files,
		{"events": files}
	)
	`,
			"state": nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		want: []map[string]any{
			{"name": "d/", "type": "5", "data": ""},
			{"name": "d/a.txt", "type": "0", "data": "one\n"},
			{"name": "d/b.txt", "type": "0", "data": "two\n"},
		},
	},

	// FS-based tests.
	{
		name: "ndjson_log_file_simple",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events": try(file(state.url, "application/x-ndjson").map(e, try(e, "error.message")), "file.error")}`,
			"resource": map[string]any{
				"url": "testdata/log-1.ndjson",
			},
		},
		want: []map[string]any{
			{"level": "info", "message": "something happened"},
			{"level": "error", "message": "something bad happened"},
		},
	},
	{
		name: "ndjson_log_file_simple_file_scheme",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events": try(file(state.url, "application/x-ndjson").map(e, try(e, "error.message")), "file.error")}`,
			"resource": map[string]any{
				"url": fileSchemePath("testdata/log-1.ndjson"),
			},
		},
		want: []map[string]any{
			{"level": "info", "message": "something happened"},
			{"level": "error", "message": "something bad happened"},
		},
	},
	{
		name: "ndjson_log_file_corrupted",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events": try(file(state.url, "application/x-ndjson").map(e, try(e, "error.message")), "file.error")}`,
			"resource": map[string]any{
				"url": "testdata/corrupted-log-1.ndjson",
			},
		},
		want: []map[string]any{
			{"level": "info", "message": "something happened"},
			{"error.message": `unexpected end of JSON input: {"message":"Dave, stop. Stop, will you? Stop, Dave. Will you stop, Dave? Stop, Dave."`},
			{"level": "error", "message": "something bad happened"},
		},
	},
	{
		name: "missing_file",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events": try(file(state.url, "application/x-ndjson").map(e, try(e, "error.message")), "file.error")}`,
			"resource": map[string]any{
				"url": "testdata/absent.ndjson",
			},
		},
		want: []map[string]any{
			{"file.error": "file: " + missingFileError("testdata/absent.ndjson")},
		},
	},

	// Decoder tests.
	{
		name: "decode_xml",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			r := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const text = `<?xml version="1.0" encoding="UTF-8"?>
<order orderid="56733" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:noNamespaceSchemaLocation="sales.xsd">
  <sender>Ástríðr Ragnar</sender>
  <address>
    <name>Joord Lennart</name>
    <company>Sydøstlige Gruppe</company>
    <address>Beekplantsoen 594, 2 hoog, 6849 IG</address>
    <city>Boekend</city>
    <country>Netherlands</country>
  </address>
  <item>
    <name>Egil's Saga</name>
    <note>Free Sample</note>
    <number>1</number>
    <cost>99.95</cost>
    <sent>FALSE</sent>
  </item>
</order>
`
				io.ReadAll(r.Body)
				r.Body.Close()
				w.Write([]byte(text))
			})
			server := httptest.NewServer(r)
			config["resource.url"] = server.URL
			t.Cleanup(server.Close)
		},
		config: map[string]any{
			"interval": 1,
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_xml("order").doc]
	})
	`,
			"xsd": map[string]string{
				"order": `<?xml version="1.0" encoding="UTF-8" ?>
<xs:schema xmlns:xs="http://www.w3.org/2001/XMLSchema">
  <xs:element name="order">
    <xs:complexType>
      <xs:sequence>
        <xs:element name="sender" type="xs:string"/>
        <xs:element name="address">
          <xs:complexType>
            <xs:sequence>
              <xs:element name="name" type="xs:string"/>
              <xs:element name="company" type="xs:string"/>
              <xs:element name="address" type="xs:string"/>
              <xs:element name="city" type="xs:string"/>
              <xs:element name="country" type="xs:string"/>
            </xs:sequence>
          </xs:complexType>
        </xs:element>
        <xs:element name="item" maxOccurs="unbounded">
          <xs:complexType>
            <xs:sequence>
              <xs:element name="name" type="xs:string"/>
              <xs:element name="note" type="xs:string" minOccurs="0"/>
              <xs:element name="number" type="xs:positiveInteger"/>
              <xs:element name="cost" type="xs:decimal"/>
              <xs:element name="sent" type="xs:boolean"/>
            </xs:sequence>
          </xs:complexType>
        </xs:element>
      </xs:sequence>
      <xs:attribute name="orderid" type="xs:string" use="required"/>
    </xs:complexType>
  </xs:element>
</xs:schema>
`,
			},
		},
		handler: defaultHandler(http.MethodGet, ""),
		want: []map[string]any{
			{
				"order": map[string]any{
					"address": map[string]any{
						"address": "Beekplantsoen 594, 2 hoog, 6849 IG",
						"city":    "Boekend",
						"company": "Sydøstlige Gruppe",
						"country": "Netherlands",
						"name":    "Joord Lennart",
					},
					"item": []any{
						map[string]any{
							"cost":   99.95,
							"name":   "Egil's Saga",
							"note":   "Free Sample",
							"number": 1.0, // CEL assumes float for number, so on exit from the env this stops being an int.
							"sent":   false,
						},
					},
					"noNamespaceSchemaLocation": "sales.xsd",
					"orderid":                   "56733",
					"sender":                    "Ástríðr Ragnar",
					"xsi":                       "http://www.w3.org/2001/XMLSchema-instance",
				},
			},
		},
	},

	// HTTP-based tests.
	{
		name:   "GET_request",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: defaultHandler(http.MethodGet, ""),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name:   "GET_request_check_user_agent_default",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get(state.url).Body.as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "application/json")
			msg := `{"hello":[{"world":"moon"},{"space":[{"cake":"pumpkin"}]}]}`
			if r.UserAgent() != userAgent {
				w.WriteHeader(http.StatusBadRequest)
				msg = fmt.Sprintf(`{"error":"expected user agent was %#q"}`, userAgent)
			}
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusBadRequest)
				msg = fmt.Sprintf(`{"error":"expected method was %#q"}`, http.MethodGet)
			}

			w.Write([]byte(msg))
		},
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name:   "GET_request_check_user_agent_user_defined",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get_request(state.url).with({
		"Header": {
			"User-Agent": ["custom user agent"]
		}
	}).do_request().Body.as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			const customUserAgent = "custom user agent"

			w.Header().Set("content-type", "application/json")
			msg := `{"hello":[{"world":"moon"},{"space":[{"cake":"pumpkin"}]}]}`
			if r.UserAgent() != customUserAgent {
				w.WriteHeader(http.StatusBadRequest)
				msg = fmt.Sprintf(`{"error":"expected user agent was %#q"}`, customUserAgent)
			}
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusBadRequest)
				msg = fmt.Sprintf(`{"error":"expected method was %#q"}`, http.MethodGet)
			}

			w.Write([]byte(msg))
		},
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name:   "GET_headers",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval":         1,
			"resource.headers": http.Header{"foo": {"bar"}},
			"program": `
	get(state.url).Body.as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			enc := json.NewEncoder(w)
			enc.Encode(map[string][]any{"events": {r.Header.Get("foo")}})
		},
		want: []map[string]any{
			{
				"events": []any{"bar"},
			},
		},
	},
	{
		name:   "GET_redirect_follow",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get(state.url).Body.as(body, {
		"events": [{"message": string(body)}]
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" {
				w.Header().Set("Location", "/file")
				w.Header().Set("Content-Length", "2")
				w.WriteHeader(http.StatusFound)
				_, _ = w.Write([]byte("{}"))
				return
			}
			_, _ = w.Write([]byte("hello"))
		},
		want: []map[string]any{
			{
				"message": "hello",
			},
		},
	},
	{
		// The Location is longer than the 1024-byte limit for header values
		// in span attributes, as with some pre-signed download URLs.
		name:   "GET_redirect_follow_long_location",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get(state.url).Body.as(body, {
		"events": [{"message": string(body)}]
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			token := strings.Repeat("a", 1100)
			if r.URL.Path == "/" {
				w.Header().Set("Location", "/file?token="+token)
				w.WriteHeader(http.StatusFound)
				return
			}
			if r.URL.Query().Get("token") != token {
				http.Error(w, "token was cut", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte("hello"))
		},
		want: []map[string]any{
			{
				"message": "hello",
			},
		},
	},
	{
		name:   "GET_redirect_no_follow",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval":                 1,
			"resource.redirect.follow": false,
			"program": `
	get(state.url).as(resp, {
		"events": [{
			"status":   resp.StatusCode == 302 ? "found" : "other",
			"location": resp.Header["Location"][0],
			"message":  string(resp.Body),
		}]
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" {
				w.Header().Set("Location", "/file")
				w.Header().Set("Content-Length", "2")
				w.WriteHeader(http.StatusFound)
				_, _ = w.Write([]byte("{}"))
				return
			}
			_, _ = w.Write([]byte("hello"))
		},
		want: []map[string]any{
			{
				"status":   "found",
				"location": "/file",
				"message":  "{}",
			},
		},
	},
	{
		name:   "GET_max_body_size_ok",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval":               1,
			"resource.max_body_size": int64(6),
			"program": `
	get(state.url).Body.as(body, {
		"events": [{"message": string(body)}]
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("hello"))
		},
		want: []map[string]any{
			{
				"message": "hello",
			},
		},
	},
	{
		name:   "GET_max_body_size_too_big",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval":               1,
			"resource.max_body_size": int64(4),
			"program": `
	get(state.url).Body.as(body, {
		"events": [string(body)]
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("hello"))
		},
		want: []map[string]any{
			{
				"error": map[string]any{
					"message": `failed eval: ERROR: <input>:2:5: response body too big
 |  get(state.url).Body.as(body, {
 | ....^`,
				},
			},
		},
	},
	{
		name:   "GET_request_check_user_agent_none",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get_request(state.url).with({
		"Header": {
			"User-Agent": [""]
		}
	}).do_request().Body.as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "application/json")
			msg := `{"hello":[{"world":"moon"},{"space":[{"cake":"pumpkin"}]}]}`
			if _, ok := r.Header["User-Agent"]; ok {
				w.WriteHeader(http.StatusBadRequest)
				msg = fmt.Sprintf(`{"error":"expected no user agent header, but got %#q"}`, r.UserAgent())
			}
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusBadRequest)
				msg = fmt.Sprintf(`{"error":"expected method was %#q"}`, http.MethodGet)
			}

			w.Write([]byte(msg))
		},
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name:   "GET_request_TLS",
		server: newTestServer(httptest.NewTLSServer),
		config: map[string]any{
			"interval":                       1,
			"resource.ssl.verification_mode": "none",
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: defaultHandler(http.MethodGet, ""),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name:   "retry_after_request",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get(state.url).as(resp, {
		"url": state.url,
		"events": [bytes(resp.Body).decode_json()],
		"status_code": resp.StatusCode,
		"header": resp.Header,
	})
	`,
		},
		handler: retryAfterHandler("1"),
		want: []map[string]any{
			{"hello": "world"},
		},
	},
	{
		name:   "retry_after_request_time",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get(state.url).as(resp, {
		"url": state.url,
		"events": [bytes(resp.Body).decode_json()],
		"status_code": resp.StatusCode,
		"header": resp.Header,
	})
	`,
		},
		handler: retryAfterHandler(time.Now().Add(time.Second).UTC().Format(http.TimeFormat)),
		want: []map[string]any{
			{"hello": "world"},
		},
	},
	{
		name:   "rate_limit_request_0",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get(state.url).as(resp, {
		"url": state.url,
		"events": [bytes(resp.Body).decode_json()],
		"status_code": resp.StatusCode,
		"header": resp.Header,
		"rate_limit": rate_limit(resp.Header, 'okta', duration('1m')),
	})
	`,
		},
		handler: rateLimitHandler("0", 100*time.Millisecond),
		want: []map[string]any{
			{"hello": "world"},
		},
	},
	{
		name:   "rate_limit_request_10",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get(state.url).as(resp, {
		"url": state.url,
		"events": [bytes(resp.Body).decode_json()],
		"status_code": resp.StatusCode,
		"header": resp.Header,
		"rate_limit": rate_limit(resp.Header, 'okta', duration('1m')),
	})
	`,
		},
		handler: rateLimitHandler("10", 100*time.Millisecond),
		want: []map[string]any{
			{"hello": "world"},
		},
	},
	{
		name:   "rate_limit_request_10_too_slow",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get(state.url).as(resp, {
		"url": state.url,
		"events": [bytes(resp.Body).decode_json()],
		"status_code": resp.StatusCode,
		"header": resp.Header,
		"rate_limit": rate_limit(resp.Header, 'okta', duration('1m')),
	})
	`,
		},
		handler: rateLimitHandler("10", 10*time.Second),
		want:    []map[string]any{},
	},
	{
		name:   "retry_failure",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get(state.url).as(resp, {
		"url": state.url,
		"events": [bytes(resp.Body).decode_json()],
		"status_code": resp.StatusCode,
		"header": resp.Header,
	})
	`,
		},
		handler: retryHandler(),
		want: []map[string]any{
			{"hello": "world"},
		},
	},
	{
		name:   "retry_failure_no_success",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"resource": map[string]any{
				"retry": map[string]any{
					"max_attempts": 2,
				},
			},
			"program": `
	get(state.url).as(resp, {
		"url": state.url,
		"events": [
			bytes(resp.Body).decode_json(),
			{"status": resp.StatusCode},
		],
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusGatewayTimeout)
			//nolint:errcheck // No point checking errors in test server.
			w.Write([]byte(`{"error":"we were too slow"}`))
		},
		want: []map[string]any{
			{"error": "we were too slow"},
			{"status": float64(504)}, // Float because of JSON.
		},
	},

	{
		name:   "POST_request",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	bytes(post(state.url, "application/json", '{"test":"abc"}').Body).as(body, {
		"url": state.url,
		"events": [body.decode_json()]
	})
	`,
		},
		handler: defaultHandler(http.MethodPost, `{"test":"abc"}`),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name:   "repeated_POST_request",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": "100ms",
			"program": `
	bytes(post(state.url, "application/json", '{"test":"abc"}').Body).as(body, {
		"url": state.url,
		"events": [body.decode_json()]
	})
	`,
		},
		handler: defaultHandler(http.MethodPost, `{"test":"abc"}`),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name:   "split_events",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": body.decode_json().hello
	})
	`,
		},
		handler: defaultHandler(http.MethodGet, ""),
		want: []map[string]any{
			{
				"world": "moon",
			},
			{
				"space": []any{
					map[string]any{
						"cake": "pumpkin",
					},
				},
			},
		},
	},
	{
		name:   "split_events_keep_parent",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": body.decode_json().hello.map(e,
		{
			"hello": e
		})
	})
	`,
		},
		handler: defaultHandler(http.MethodGet, ""),
		want: []map[string]any{
			{
				"hello": map[string]any{
					"world": "moon",
				},
			},
			{
				"hello": map[string]any{
					"space": []any{
						map[string]any{
							"cake": "pumpkin",
						},
					},
				},
			},
		},
	},
	{
		name:   "nested_split_events",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	bytes(get(state.url).Body).decode_json().as(e0, {
		"events": e0.hello.map(e1, has(e1.space) ?
			e1.space.map(e2, {
				"space": e2,
			})
		:
			[e1] // Make sure the two conditions are the same shape.
		).flatten()
	})
	`,
		},
		handler: defaultHandler(http.MethodGet, ""),
		want: []map[string]any{
			{
				"world": "moon",
			},
			{
				"space": map[string]any{
					"cake": "pumpkin",
				},
			},
		},
	},
	{
		name:   "absent_split",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	bytes(get(state.url).Body).decode_json().as(e, {
		"url": state.url,
		"events": has(e.unknown) ?
			e.unknown.map(u, {
				"unknown": u,
			})
		:
			[]
	})
	`,
		},
		handler: defaultHandler(http.MethodGet, ""),
		want:    []map[string]any(nil),
	},

	// Cursor/pagination tests.
	{
		name:   "date_cursor",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"state": map[string]any{
				"fake_now": "2002-10-02T15:00:00Z",
			},
			"program": `
	// Use terse non-standard check for presence of timestamp. The standard
	// alternative is to use has(state.cursor) && has(state.cursor.timestamp).
	(!is_error(state.cursor.timestamp) ?
		state.cursor.timestamp
	:
		timestamp(state.fake_now)-duration('10m')
	).as(time_cursor,
	string(state.url).parse_url().with_replace({
		"RawQuery": {"$filter": ["alertCreationTime ge "+string(time_cursor)]}.format_query()
	}).format_url().as(url, bytes(get(url).Body)).decode_json().as(event, {
		"events": [event],
		// Get the timestamp from the event if it exists, otherwise advance a little to break a request loop.
		// Due to the name of the @timestamp field, we can't use has(), so use is_error().
		"cursor": [{"timestamp": !is_error(event["@timestamp"]) ? event["@timestamp"] : time_cursor+duration('1s')}],

		// Just for testing, cycle this back into the next state.
		"fake_now": state.fake_now
	}))
	`,
		},
		handler: dateCursorHandler(),
		want: []map[string]any{
			{"@timestamp": "2002-10-02T15:00:00Z", "foo": "bar"},
			{"@timestamp": "2002-10-02T15:00:01Z", "foo": "bar"},
			{"@timestamp": "2002-10-02T15:00:02Z", "foo": "bar"},
		},
		wantCursor: []map[string]any{
			{"timestamp": "2002-10-02T15:00:00Z"},
			{"timestamp": "2002-10-02T15:00:01Z"},
			{"timestamp": "2002-10-02T15:00:02Z"},
		},
	},
	{
		name: "tracer_filename_sanitization",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			server := httptest.NewServer(h)
			config["resource.url"] = server.URL
			t.Cleanup(server.Close)
		},
		config: map[string]any{
			"interval":                 1,
			"resource.tracer.filename": "cel/logs/http-request-trace-*.ndjson",
			"state": map[string]any{
				"fake_now": "2002-10-02T15:00:00Z",
			},
			"program": `
	// Use terse non-standard check for presence of timestamp. The standard
	// alternative is to use has(state.cursor) && has(state.cursor.timestamp).
	(!is_error(state.cursor.timestamp) ?
		state.cursor.timestamp
	:
		timestamp(state.fake_now)-duration('10m')
	).as(time_cursor,
	string(state.url).parse_url().with_replace({
		"RawQuery": {"$filter": ["alertCreationTime ge "+string(time_cursor)]}.format_query()
	}).format_url().as(url, bytes(get(url).Body)).decode_json().as(event, {
		"events": [event],
		// Get the timestamp from the event if it exists, otherwise advance a little to break a request loop.
		// Due to the name of the @timestamp field, we can't use has(), so use is_error().
		"cursor": [{"timestamp": !is_error(event["@timestamp"]) ? event["@timestamp"] : time_cursor+duration('1s')}],

		// Just for testing, cycle this back into the next state.
		"fake_now": state.fake_now
	}))
	`,
		},
		handler: dateCursorHandler(),
		want: []map[string]any{
			{"@timestamp": "2002-10-02T15:00:00Z", "foo": "bar"},
			{"@timestamp": "2002-10-02T15:00:01Z", "foo": "bar"},
			{"@timestamp": "2002-10-02T15:00:02Z", "foo": "bar"},
		},
		wantCursor: []map[string]any{
			{"timestamp": "2002-10-02T15:00:00Z"},
			{"timestamp": "2002-10-02T15:00:01Z"},
			{"timestamp": "2002-10-02T15:00:02Z"},
		},
		wantFile: filepath.Join("cel", "logs", "http-request-trace-test_id_tracer_filename_sanitization.ndjson"),
	},
	{
		name: "tracer_filename_sanitization_enabled",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			server := httptest.NewServer(h)
			config["resource.url"] = server.URL
			t.Cleanup(server.Close)
		},
		config: map[string]any{
			"interval":                 1,
			"resource.tracer.enabled":  true,
			"resource.tracer.filename": "cel/logs/http-request-trace-*.ndjson",
			"state": map[string]any{
				"fake_now": "2002-10-02T15:00:00Z",
			},
			"program": `
	// Use terse non-standard check for presence of timestamp. The standard
	// alternative is to use has(state.cursor) && has(state.cursor.timestamp).
	(!is_error(state.cursor.timestamp) ?
		state.cursor.timestamp
	:
		timestamp(state.fake_now)-duration('10m')
	).as(time_cursor,
	string(state.url).parse_url().with_replace({
		"RawQuery": {"$filter": ["alertCreationTime ge "+string(time_cursor)]}.format_query()
	}).format_url().as(url, bytes(get(url).Body)).decode_json().as(event, {
		"events": [event],
		// Get the timestamp from the event if it exists, otherwise advance a little to break a request loop.
		// Due to the name of the @timestamp field, we can't use has(), so use is_error().
		"cursor": [{"timestamp": !is_error(event["@timestamp"]) ? event["@timestamp"] : time_cursor+duration('1s')}],

		// Just for testing, cycle this back into the next state.
		"fake_now": state.fake_now
	}))
	`,
		},
		handler: dateCursorHandler(),
		want: []map[string]any{
			{"@timestamp": "2002-10-02T15:00:00Z", "foo": "bar"},
			{"@timestamp": "2002-10-02T15:00:01Z", "foo": "bar"},
			{"@timestamp": "2002-10-02T15:00:02Z", "foo": "bar"},
		},
		wantCursor: []map[string]any{
			{"timestamp": "2002-10-02T15:00:00Z"},
			{"timestamp": "2002-10-02T15:00:01Z"},
			{"timestamp": "2002-10-02T15:00:02Z"},
		},
		wantFile: filepath.Join("cel", "logs", "http-request-trace-test_id_tracer_filename_sanitization_enabled.ndjson"),
	},
	{
		name: "tracer_filename_sanitization_disabled",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			server := httptest.NewServer(h)
			config["resource.url"] = server.URL
			t.Cleanup(server.Close)
		},
		config: map[string]any{
			"interval":                 1,
			"resource.tracer.enabled":  false,
			"resource.tracer.filename": "cel/logs/http-request-trace-*.ndjson",
			"state": map[string]any{
				"fake_now": "2002-10-02T15:00:00Z",
			},
			"program": `
	// Use terse non-standard check for presence of timestamp. The standard
	// alternative is to use has(state.cursor) && has(state.cursor.timestamp).
	(!is_error(state.cursor.timestamp) ?
		state.cursor.timestamp
	:
		timestamp(state.fake_now)-duration('10m')
	).as(time_cursor,
	string(state.url).parse_url().with_replace({
		"RawQuery": {"$filter": ["alertCreationTime ge "+string(time_cursor)]}.format_query()
	}).format_url().as(url, bytes(get(url).Body)).decode_json().as(event, {
		"events": [event],
		// Get the timestamp from the event if it exists, otherwise advance a little to break a request loop.
		// Due to the name of the @timestamp field, we can't use has(), so use is_error().
		"cursor": [{"timestamp": !is_error(event["@timestamp"]) ? event["@timestamp"] : time_cursor+duration('1s')}],

		// Just for testing, cycle this back into the next state.
		"fake_now": state.fake_now
	}))
	`,
		},
		handler: dateCursorHandler(),
		want: []map[string]any{
			{"@timestamp": "2002-10-02T15:00:00Z", "foo": "bar"},
			{"@timestamp": "2002-10-02T15:00:01Z", "foo": "bar"},
			{"@timestamp": "2002-10-02T15:00:02Z", "foo": "bar"},
		},
		wantCursor: []map[string]any{
			{"timestamp": "2002-10-02T15:00:00Z"},
			{"timestamp": "2002-10-02T15:00:01Z"},
			{"timestamp": "2002-10-02T15:00:02Z"},
		},
		wantNoFile: filepath.Join("cel", "logs", "http-request-trace-test_id_tracer_filename_sanitization_disabled*"),
	},
	// Path containment is enforced regardless of whether the tracer is
	// enabled. The enabled case is tested in
	// httplog.TestResolveTraceFilename; the test harness here rewrites
	// enabled tracer filenames into a temp dir, so only the disabled
	// case can exercise an out-of-tree path at the input level.
	{
		name:   "tracer_disabled_escaping_logs",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval":                 1,
			"resource.tracer.enabled":  false,
			"resource.tracer.filename": "/var/log/http-request-trace-*.ndjson",
			"program":                  `bytes(get(state.url).Body).as(body, {"events": [body.decode_json()]})`,
		},
		handler: defaultHandler(http.MethodGet, ""),
		wantErr: errors.New("request tracer path"),
	},
	{
		name:   "pagination_cursor_object",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	(!is_error(state.cursor.page) ?
		state.cursor.page
	:
		""
	).as(page_cursor,
	string(state.url).parse_url().with_replace({
		"RawQuery": (page_cursor != "" ? {"page": [page_cursor]}.format_query() : "")
	}).format_url().as(url, bytes(get(url).Body)).decode_json().as(resp, {
		"events": resp.items,
		"cursor": (has(resp.nextPageToken) ? resp.nextPageToken : "").as(page, {"page": page}),
	}))
	`,
		},
		handler: paginationHandler(),
		want: []map[string]any{
			{"foo": "a"},
			{"foo": "b"},
		},
		wantCursor: []map[string]any{
			{"page": "bar"},
			{"page": ""},
		},
	},
	{
		name:   "pagination_cursor_array",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	(!is_error(state.cursor.page) ?
		state.cursor.page
	:
		""
	).as(page_cursor,
	string(state.url).parse_url().with_replace({
		"RawQuery": (page_cursor != "" ? {"page": [page_cursor]}.format_query() : "")
	}).format_url().as(url, bytes(get(url).Body)).decode_json().as(resp, {
		"events": resp.items,

		// The use of map here is to ensure the cursor is size-matched with the
		// events. In the test case all the items arrays are size 1, but this
		// may not be the case. In any case, calculate the page token only once.
		"cursor": (has(resp.nextPageToken) ? resp.nextPageToken : "").as(page, resp.items.map(e, {"page": page})),
	}))
	`,
		},
		handler: paginationHandler(),
		want: []map[string]any{
			{"foo": "a"},
			{"foo": "b"},
		},
		wantCursor: []map[string]any{
			{"page": "bar"},
			{"page": ""},
		},
	},
	{
		// This doesn't match the behaviour of the equivalent test in httpjson ("Test first
		// event"), but I am not entirely sure what the basis of that behaviour is.
		// In particular the transition {"first":"a", "foo":"b"} => {"first":"a", "foo":"c"}
		// retaining identity in "first" doesn't follow a logic that I understand.
		name:   "first_event_cursor",
		server: newTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	(!is_error(state.cursor.page) ?
		state.cursor.page
	:
		""
	).as(page_cursor,
	string(state.url).parse_url().with_replace({
		"RawQuery": (page_cursor != "" ? {"page": [page_cursor]}.format_query() : "")
	}).format_url().as(url, bytes(get(url).Body)).decode_json().as(resp, {
		"events": resp.items.map(e, e.with_update({
			"first": (!is_error(state.cursor.first) ? state.cursor.first : "none"),
		})),
		"cursor": (has(resp.nextPageToken) ? resp.nextPageToken : "").as(page, resp.items.map(e, {
			"page": page,
			"first": e.foo,
		})),
	}))
	`,
		},
		handler: paginationHandler(),
		want: []map[string]any{
			{"first": "none", "foo": "a"},
			{"first": "a", "foo": "b"},
			{"first": "b", "foo": "c"},
			{"first": "c", "foo": "d"},
		},
		wantCursor: []map[string]any{
			{"first": "a", "page": "bar"},
			{"first": "b", "page": ""},
			{"first": "c", "page": ""},
			{"first": "d", "page": ""},
		},
	},

	// Authenticated access tests.
	{
		name: "basic_accept",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":            1,
			"auth.basic.user":     "test_client",
			"auth.basic.password": "secret_password",
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: tokenAuthHandler(
			fmt.Sprintf("Basic %s", base64.StdEncoding.EncodeToString([]byte("test_client:secret_password"))),
			defaultHandler(http.MethodGet, ""),
		),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name: "basic_reject",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":            1,
			"auth.basic.user":     "test_client",
			"auth.basic.password": "pleeassssee",
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: tokenAuthHandler(
			fmt.Sprintf("Basic %s", base64.StdEncoding.EncodeToString([]byte("test_client:secret_password"))),
			defaultHandler(http.MethodGet, ""),
		),
		want: []map[string]any{
			{
				"error": "not authorized",
			},
		},
	},
	{
		name: "token_accept",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":         1,
			"auth.token.type":  "Token",
			"auth.token.value": "sssh_super_secret_token",
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: tokenAuthHandler(
			"Token sssh_super_secret_token",
			defaultHandler(http.MethodGet, ""),
		),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name: "token_reject",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":         1,
			"auth.token.type":  "Token",
			"auth.token.value": "leaked_but_rolled_over_token_found_on_github",
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: tokenAuthHandler(
			"Token sssh_super_secret_token",
			defaultHandler(http.MethodGet, ""),
		),
		want: []map[string]any{
			{
				"error": "not authorized",
			},
		},
	},
	{
		name: "file_auth_default_header",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			dir := t.TempDir()
			secret := "file-secret"
			path := filepath.Join(dir, "auth_token")
			if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
				t.Fatalf("failed to write auth token: %v", err)
			}
			config["auth.file.path"] = path
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":                   1,
			"auth.file.prefix":           "Bearer ",
			"auth.file.refresh_interval": "100ms",
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: tokenAuthHandler(
			"Bearer file-secret",
			defaultHandler(http.MethodGet, ""),
		),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name: "file_auth_custom_header",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			dir := t.TempDir()
			tokenPath := filepath.Join(dir, "api_token")
			if err := os.WriteFile(tokenPath, []byte("secret-api-token\n"), 0o600); err != nil {
				t.Fatalf("failed to write token file: %v", err)
			}
			config["auth.file.path"] = tokenPath
			config["auth.file.header"] = "X-API-Key"
			config["auth.file.prefix"] = "ApiToken "
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval": 1,
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: tokenAuthHandlerWithHeader(
			"ApiToken secret-api-token",
			"X-API-Key",
			defaultHandler(http.MethodGet, ""),
		),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name: "digest_accept",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":             1,
			"auth.digest.user":     "test_client",
			"auth.digest.password": "secret_password",
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: digestAuthHandler(
			"test_client",
			"secret_password",
			"test",
			"random_string",
			defaultHandler(http.MethodGet, ""),
		),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name: "digest_reject",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":             1,
			"auth.digest.user":     "test_client",
			"auth.digest.password": "wrong_secret_password",
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: digestAuthHandler(
			"test_client",
			"secret_password",
			"test",
			"random_string",
			defaultHandler(http.MethodGet, ""),
		),
		want: []map[string]any{
			{
				"error": "not authorized",
			},
		},
	},
	{
		// Test case modelled on `curl --digest -u test_user:secret_password https://httpbin.org/digest-auth/auth/test_user/secret_password/md5`.
		name:   "digest_remote",
		remote: true,
		server: func(_ *testing.T, _ http.HandlerFunc, _ map[string]any) {},
		config: map[string]any{
			"resource.url":         "https://httpbin.org/digest-auth/auth/test_user/secret_password/md5",
			"interval":             1,
			"auth.digest.user":     "test_user",
			"auth.digest.password": "secret_password",
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		want: []map[string]any{
			{
				"authenticated": true,
				"user":          "test_user",
			},
		},
	},
	{
		name: "OAuth2",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			config["auth.oauth2.token_url"] = s.URL + "/token"
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":                  1,
			"auth.oauth2.client.id":     "a_client_id",
			"auth.oauth2.client.secret": "a_client_secret",
			"auth.oauth2.endpoint_params": map[string]any{
				"param1": "v1",
			},
			"auth.oauth2.scopes": []string{"scope1", "scope2"},
			"program": `
	bytes(post(state.url, '', '').Body).as(body, {
		"events": body.decode_json()
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			if r.UserAgent() != userAgent {
				w.WriteHeader(http.StatusBadRequest)
				w.Write(fmt.Appendf(nil, "unexpected UA: %s", r.UserAgent()))
				return
			}
			oauth2Handler(w, r)
		},
		want: []map[string]any{
			{"hello": "world"},
		},
	},

	{
		name: "JWT direct",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":             1,
			"auth.jwt.mode":        "direct",
			"auth.jwt.key_id":      "k1",
			"auth.jwt.lifetime":    "10m",
			"auth.jwt.private_key": testBoxPEMForConfig,
			"auth.jwt.claims": map[string]any{
				"iss": "ACCT.USER.%{public_key_sha256}",
				"sub": "ACCT.USER",
			},
			"program": `
	bytes(post(state.url, '', '').Body).as(body, {
		"events": body.decode_json()
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			jwtHandler(w, r, "ACCT.USER.")
		},
		want: []map[string]any{
			{"hello": "world"},
		},
	},
	{
		name: "JWT grant",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			config["auth.jwt.token_url"] = s.URL + "/token"
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":             1,
			"auth.jwt.mode":        "grant",
			"auth.jwt.private_key": testBoxPEMForConfig,
			"auth.jwt.claims": map[string]any{
				"iss":   "integration_key",
				"sub":   "user_guid",
				"aud":   "account.example.com",
				"scope": "signature impersonation",
			},
			"auth.jwt.endpoint_params": map[string]any{
				"param1": "v1",
			},
			"program": `
	bytes(post(state.url, '', '').Body).as(body, {
		"events": body.decode_json()
	})
	`,
		},
		handler: jwtGrantHandler,
		want: []map[string]any{
			{"hello": "world"},
		},
	},

	{
		name: "JWT client_assertion",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			config["auth.jwt.token_url"] = s.URL + "/token"
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":             1,
			"auth.jwt.mode":        "client_assertion",
			"auth.jwt.private_key": testBoxPEMForConfig,
			"auth.jwt.client.id":   "a_client_id",
			"auth.jwt.scopes":      []string{"scope1", "scope2"},
			"auth.jwt.claims": map[string]any{
				"iss": "a_client_id",
				"sub": "a_client_id",
			},
			"program": `
	bytes(post(state.url, '', '').Body).as(body, {
		"events": body.decode_json()
	})
	`,
		},
		handler: jwtClientAssertionHandler,
		want: []map[string]any{
			{"hello": "world"},
		},
	},
	{
		name: "Auth AWS V4 Signer",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":                   1,
			"auth.aws.access_key_id":     "AKIAIOSFODNN7EXAMPLE",
			"auth.aws.secret_access_key": "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
			"auth.aws.default_region":    "us-east-1",
			"auth.aws.service_name":      "guardduty",
			"program": `
	bytes(get(state.url).Body).as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: awsAuthHandler("AKIAIOSFODNN7EXAMPLE", defaultHandler(http.MethodGet, "")),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},

	// Auth header sanitization in trace logs.
	{
		name: "trace_sanitize_basic_auth",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":                 1,
			"auth.basic.user":          "test_client",
			"auth.basic.password":      "secret_password",
			"resource.tracer.enabled":  true,
			"resource.tracer.filename": "cel/logs/http-request-trace-*.ndjson",
			"program": `
	get(state.url).Body.as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: tokenAuthHandler(
			fmt.Sprintf("Basic %s", base64.StdEncoding.EncodeToString([]byte("test_client:secret_password"))),
			defaultHandler(http.MethodGet, ""),
		),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
		wantFile:            filepath.Join("cel", "logs", "http-request-trace-test_id_trace_sanitize_basic_auth.ndjson"),
		wantTraceNotContain: []string{base64.StdEncoding.EncodeToString([]byte("test_client:secret_password")), "secret_password"},
		wantTraceContain:    []string{"REDACTED"},
	},
	{
		name: "trace_sanitize_token_auth",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":                 1,
			"auth.token.type":          "Token",
			"auth.token.value":         "sssh_super_secret_token",
			"resource.tracer.enabled":  true,
			"resource.tracer.filename": "cel/logs/http-request-trace-*.ndjson",
			"program": `
	get(state.url).Body.as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: tokenAuthHandler(
			"Token sssh_super_secret_token",
			defaultHandler(http.MethodGet, ""),
		),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
		wantFile:            filepath.Join("cel", "logs", "http-request-trace-test_id_trace_sanitize_token_auth.ndjson"),
		wantTraceNotContain: []string{"sssh_super_secret_token"},
		wantTraceContain:    []string{"REDACTED"},
	},
	{
		name: "trace_sanitize_oauth2",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			config["auth.oauth2.token_url"] = s.URL + "/token"
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":                  1,
			"auth.oauth2.client.id":     "a_client_id",
			"auth.oauth2.client.secret": "a_client_secret",
			"auth.oauth2.endpoint_params": map[string]any{
				"param1": "v1",
			},
			"auth.oauth2.scopes":       []string{"scope1", "scope2"},
			"resource.tracer.enabled":  true,
			"resource.tracer.filename": "cel/logs/http-request-trace-*.ndjson",
			"program": `
	post(state.url, '', '').Body.as(body, {
		"events": body.decode_json()
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			if r.UserAgent() != userAgent {
				w.WriteHeader(http.StatusBadRequest)
				w.Write(fmt.Appendf(nil, "unexpected UA: %s", r.UserAgent()))
				return
			}
			oauth2Handler(w, r)
		},
		want: []map[string]any{
			{"hello": "world"},
		},
		wantFile:            filepath.Join("cel", "logs", "http-request-trace-test_id_trace_sanitize_oauth2.ndjson"),
		wantTraceNotContain: []string{"a_client_secret", "Bearer abcd"},
		wantTraceContain:    []string{"REDACTED"},
	},
	{
		name: "trace_secret_value_in_body",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{ //nolint:gosec // fake credential in a test
			"interval":                 1,
			"auth.basic.user":          "test_client",
			"auth.basic.password":      "a_long_basic_password",
			"resource.tracer.enabled":  true,
			"resource.tracer.filename": "cel/logs/http-request-trace-*.ndjson",
			"program": `
	get(state.url).Body.as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"echo":"a_long_basic_password","other":"visible"}`))
		},
		want: []map[string]any{
			{"echo": "a_long_basic_password", "other": "visible"},
		},
		wantFile:            filepath.Join("cel", "logs", "http-request-trace-test_id_trace_secret_value_in_body.ndjson"),
		wantTraceNotContain: []string{"a_long_basic_password"},
		wantTraceContain:    []string{"visible", "REDACTED"},
	},

	{
		name: "trace_secret_in_state",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			s := httptest.NewServer(h)
			config["resource.url"] = s.URL
			t.Cleanup(s.Close)
		},
		config: map[string]any{
			"interval":                 1,
			"state":                    map[string]any{"auth_token": "a_long_state_token_value"},
			"redact.fields":            []string{"auth_token"},
			"resource.tracer.enabled":  true,
			"resource.tracer.filename": "cel/logs/http-request-trace-*.ndjson",
			"program": `
	get_request(state.url).with({
		"Header": {
			"SEC": [state.auth_token]
		}
	}).do_request().Body.as(body, {
		"events": [body.decode_json()]
	})
	`,
		},
		handler: func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("SEC") != "a_long_state_token_value" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			defaultHandler(http.MethodGet, "")(w, r)
		},
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{"world": "moon"},
					map[string]any{"space": []any{map[string]any{"cake": "pumpkin"}}},
				},
			},
		},
		wantFile:            filepath.Join("cel", "logs", "http-request-trace-test_id_trace_secret_in_state.ndjson"),
		wantTraceNotContain: []string{"a_long_state_token_value"},
		wantTraceContain:    []string{"SEC", "REDACTED"},
	},

	// Multi-step requests.
	{
		name:   "simple_multistep_GET_request",
		server: newChainTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	// Get the record IDs.
	bytes(get(state.url).Body).decode_json().records.map(r,
		// Get each event by its ID.
		bytes(get(state.url+'/'+string(r.id)).Body).decode_json()).as(events, {
			"events": events,
	})
	`,
		},
		handler: defaultHandler(http.MethodGet, ""),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},
	{
		name: "three_step_GET_request",
		server: func(t *testing.T, h http.HandlerFunc, config map[string]any) {
			r := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/":
					fmt.Fprintln(w, `{"records":[{"id":1}]}`)
				case "/1":
					fmt.Fprintln(w, `{"file_name": "file_1"}`)
				case "/file_1":
					fmt.Fprintln(w, `{"hello":[{"world":"moon"},{"space":[{"cake":"pumpkin"}]}]}`)
				}
			})
			server := httptest.NewServer(r)
			config["resource.url"] = server.URL
			t.Cleanup(server.Close)
		},
		config: map[string]any{
			"interval": 1,
			"program": `
	// Get the record IDs.
	bytes(get(state.url).Body).decode_json().records.map(r,
		// Get the set of all files from the set of IDs.
		bytes(get(state.url+'/'+string(r.id)).Body).decode_json()).map(f,
		// Collate all the files into the events list.
		bytes(get(state.url+'/'+f.file_name).Body).decode_json()).as(events, {
			"events": events,
	})
	`,
		},
		handler: defaultHandler(http.MethodGet, ""),
		want: []map[string]any{
			{
				"hello": []any{
					map[string]any{
						"world": "moon",
					},
					map[string]any{
						"space": []any{
							map[string]any{
								"cake": "pumpkin",
							},
						},
					},
				},
			},
		},
	},

	// Programmer error.
	{
		name:   "type_error_message_compile_time",
		server: newChainTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get(state.url).Body.decode_json().records.map(r,
		get(state.url+'/'+int(r.id)).Body.decode_json()).as(events, {
	//                    ^~~~ r.id converted to incorrect type.
			"events": events,
	})
	`,
		},
		handler: defaultHandler(http.MethodGet, ""),
		wantErr: fmt.Errorf(`failed to check program: failed compilation: ERROR: <input>:3:20: found no matching overload for '_+_' applied to '(string, int)'
 |   get(state.url+'/'+int(r.id)).Body.decode_json()).as(events, {
 | ...................^ accessing config`),
	},
	{
		name:   "type_error_message_run_time",
		server: newChainTestServer(httptest.NewServer),
		config: map[string]any{
			"interval": 1,
			"program": `
	get(state.url).Body.decode_json().records.map(r,
		get(state.url+'/'+r.id).Body.decode_json()).as(events, {
	//                    ^~~~ r.id not converted to string: can't add integer to string.
			"events": events,
	})
	`,
		},
		handler: defaultHandler(http.MethodGet, ""),
		want: []map[string]any{
			{
				"error": map[string]any{
					"message": `failed eval: ERROR: <input>:3:20: no such overload
 |   get(state.url+'/'+r.id).Body.decode_json()).as(events, {
 | ...................^`,
				},
			},
		},
	},

	{
		name: "debug",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":{"value": 1+debug("partial sum", 2+3)}}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		time: func() time.Time { return time.Date(2010, 2, 8, 0, 0, 0, 0, time.UTC) },
		want: []map[string]any{{
			"message": map[string]any{
				"value": 6.0, // float64 due to json encoding.
			},
		}},
	},
	{
		name: "debug_error",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":{"value": try(debug("divide by zero", 0/0))}}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
		},
		time: func() time.Time { return time.Date(2010, 2, 8, 0, 0, 0, 0, time.UTC) },
		want: []map[string]any{{
			"message": map[string]any{
				"value": "division by zero",
			},
		}},
	},
	{
		name: "dump_no_error",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":{"value": try(debug("divide by zero", 0/0))}}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
			"failure_dump": map[string]any{
				"enabled":  true,
				"filename": "failure_dumps/dump.json",
			},
		},
		time:       func() time.Time { return time.Date(2010, 2, 8, 0, 0, 0, 0, time.UTC) },
		wantNoFile: filepath.Join("cel", "failure_dumps", "dump-2010-02-08T00-00-00.000.json"),
		want: []map[string]any{{
			"message": map[string]any{
				"value": "division by zero",
			},
		}},
	},
	{
		name: "dump_error",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":{"value": debug("divide by zero", 0/0)}}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
			"failure_dump": map[string]any{
				"enabled":  true,
				"filename": "failure_dumps/dump.json",
			},
		},
		time:     func() time.Time { return time.Date(2010, 2, 9, 0, 0, 0, 0, time.UTC) },
		wantFile: filepath.Join("cel", "failure_dumps", "dump-2010-02-09T00-00-00.000.json"), // One day after the no dump case.
		want: []map[string]any{
			{
				"error": map[string]any{
					"message": `failed eval: ERROR: <input>:1:58: division by zero
 | {"events":[{"message":{"value": debug("divide by zero", 0/0)}}]}
 | .........................................................^`,
				},
			},
		},
	},
	{
		name: "dump_error_delete",
		config: map[string]any{
			"interval": 1,
			"program":  `{"events":[{"message":{"value": debug("divide by zero", 0/0)}}]}`,
			"state":    nil,
			"resource": map[string]any{
				"url": "",
			},
			"failure_dump": map[string]any{
				"enabled":  false, // We have a name but are disabled, so delete.
				"filename": "failure_dumps/dump.json",
			},
		},
		time: func() time.Time { return time.Date(2010, 2, 9, 0, 0, 0, 0, time.UTC) },
		prepare: func() error {
			// Make a file that the configuration should delete.
			err := os.MkdirAll(filepath.Join("cel", "failure_dumps"), 0o700)
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join("cel", "failure_dumps", "dump-2010-02-09T00-00-00.000.json"), nil, 0o600)
		},
		wantNoFile: filepath.Join("cel", "failure_dumps", "dump-2010-02-09T00-00-00.000.json"), // One day after the no dump case.
		want: []map[string]any{
			{
				"error": map[string]any{
					"message": `failed eval: ERROR: <input>:1:58: division by zero
 | {"events":[{"message":{"value": debug("divide by zero", 0/0)}}]}
 | .........................................................^`,
				},
			},
		},
	},

	{
		name: "max_executions_with_remaining_executions",
		config: map[string]any{
			"interval":       1,
			"max_executions": 5,
			"program": `debug("STATE", int(state.n).as(n, {
							"events": [{"n": n+1, "remaining_executions": remaining_executions}],
							"n":          n+1,
							"want_more":  remaining_executions != 0,
						}))`,
			"state": map[string]any{"n": 0},
			"resource": map[string]any{
				"url": "",
			},
		},
		time: func() time.Time { return time.Date(2010, 2, 9, 0, 0, 0, 0, time.UTC) },
		want: []map[string]any{
			{"n": float64(1), "remaining_executions": float64(4)},
			{"n": float64(2), "remaining_executions": float64(3)},
			{"n": float64(3), "remaining_executions": float64(2)},
			{"n": float64(4), "remaining_executions": float64(1)},
			{"n": float64(5), "remaining_executions": float64(0)},
			{"n": float64(6), "remaining_executions": float64(4)},
			{"n": float64(7), "remaining_executions": float64(3)},
		},
	},

	{
		name: "empty_events_not_retained",
		config: map[string]any{
			"interval": 1,
			// The first evaluation returns an empty events array and asks
			// for another evaluation. The second reports whether the empty
			// array was left in state.
			"program": `int(state.n).as(n, {
							"events":    n == 0 ? [] : [{"had_events": has(state.events)}],
							"n":         n+1,
							"want_more": n == 0,
						})`,
			"state": map[string]any{"n": 0},
			"resource": map[string]any{
				"url": "",
			},
		},
		time: func() time.Time { return time.Date(2010, 2, 9, 0, 0, 0, 0, time.UTC) },
		want: []map[string]any{
			{"had_events": false},
		},
	},

	// Coverage
	{
		name: "coverage",
		config: map[string]any{
			"interval": 1,
			"program": `int(state.n).as(n, {
							"events": [{"n": n+1}],
							"n":          n+1,
							"want_more":  n+1 < 5,
							"probe":      n < 2 ?
								"little"
							:
								"big",
							"fail_probe": n < 0 ?
								"negative"
							:
								"non-negative",
						})`,
			"record_coverage": true,
			"state":           map[string]any{"n": 0},
			"resource": map[string]any{
				"url": "",
			},
		},
		time: func() time.Time { return time.Date(2010, 2, 9, 0, 0, 0, 0, time.UTC) },
		// The program will be evaluated five times in the first periodic
		// run and then once for all subsequent runs. We depend here on
		// the test construction that asks that we get at least as many
		// results from the input as there are elements in the want slice
		// and then stop.
		want: []map[string]any{
			// First periodic run.
			{"n": float64(1)},
			{"n": float64(2)},
			{"n": float64(3)},
			{"n": float64(4)},
			{"n": float64(5)},
			// Second and subsequent periodic runs.
			{"n": float64(6)},
			{"n": float64(7)},
		},
	},

	// not yet done from httpjson (some are redundant since they are compositional products).
	//
	// cursor/pagination (place above auth test block)
	//  Test pagination with array response
	//  Test request transforms can access state from previous transforms
	//  Test response transforms can't access request state from previous transforms
	// more chain tests (place after other chain tests)
	//  Test date cursor while using chain
	//  Test split by json objects array in chain
	//  Test split by json objects array with keep parent in chain
	//  Test nested split in chain
}

func TestInput(t *testing.T) {
	skipOnWindows := map[string]string{
		"ndjson_log_file_simple_file_scheme": "Path handling on Windows is incompatible with url.Parse/url.URL.String. See go.dev/issue/6027.",
	}

	// Set a var that is available to test env look-up.
	os.Setenv("CELTESTENVVAR", "TESTVALUE")
	os.Setenv("DISALLOWEDCELTESTENVVAR", "DISALLOWEDTESTVALUE")

	err := os.RemoveAll(filepath.Join("cel", "failure_dumps"))
	if err != nil {
		t.Fatalf("failed to remove failure_dumps directory: %v", err)
	}

	for _, test := range inputTests {
		t.Run(test.name, func(t *testing.T) {
			if reason, skip := skipOnWindows[test.name]; runtime.GOOS == "windows" && skip {
				t.Skip(reason)
			}
			if test.remote && !*runRemote {
				t.Skip("skipping remote endpoint test")
			}

			if test.prepare != nil {
				err := test.prepare()
				if err != nil {
					t.Fatalf("unexpected from prepare(): %v", err)
				}
			}

			if test.server != nil {
				test.server(t, test.handler, test.config)
			}

			cfg := conf.MustNewConfigFrom(test.config)

			conf := defaultConfig()
			conf.Redact = &redact{} // Make sure we pass the redact requirement.
			err := cfg.Unpack(&conf)
			if err != nil {
				if fmt.Sprint(err) != fmt.Sprint(test.wantErr) {
					t.Fatalf("unexpected error unpacking config: %v", err)
				}
				return
			}

			var tempDir string
			if conf.Resource.Tracer.enabled() {
				err := os.MkdirAll("cel", 0o700)
				if err != nil {
					t.Fatalf("failed to create root logging destination: %v", err)
				}
				tempDir, err = os.MkdirTemp("cel", "logs-*")
				if err != nil {
					t.Fatalf("failed to create logging destination: %v", err)
				}
				tempDir, err = filepath.Abs(tempDir)
				if err != nil {
					t.Fatalf("failed to get absolute path for logging destination: %v", err)
				}
				defer os.RemoveAll("cel")
				conf.Resource.Tracer.Filename = filepath.Join(tempDir, conf.Resource.Tracer.Filename)
			}

			name := input{}.Name()
			if name != "cel" {
				t.Errorf(`unexpected input name: got:%q want:"cel"`, name)
			}
			src := &source{conf}
			err = input{}.Test(src, v2.TestContext{})
			if err != nil {
				t.Fatalf("unexpected error running test: %v", err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			id := "test_id:" + test.name
			cwd, err := os.Getwd()
			if err != nil {
				t.Fatalf("failed to get working directory: %v", err)
			}
			v2Ctx := v2.Context{
				Logger:          logp.NewLogger("cel_test"),
				ID:              id,
				IDWithoutName:   id,
				Cancelation:     ctx,
				Agent:           beat.Info{Paths: &paths.Path{Logs: cwd}, Beat: "Filebeat", Version: version.GetDefaultVersion(), UserAgent: userAgent},
				MetricsRegistry: monitoring.NewRegistry(),
			}
			var client publisher
			client.done = func() {
				if len(client.published) >= len(test.want) {
					cancel()
				}
			}
			err = input{time: test.time}.run(v2Ctx, src, test.persistCursor, &client, &v2Ctx)
			if !sameErrorOrContains(err, test.wantErr) {
				t.Errorf("unexpected error from running input: got:%v want:%v", err, test.wantErr)
			}
			if test.wantFile != "" {
				if _, err := os.Stat(filepath.Join(tempDir, test.wantFile)); err != nil {
					t.Errorf("expected log file not found: %v", err)
				}
			}
			if test.wantNoFile != "" {
				paths, err := filepath.Glob(filepath.Join(tempDir, test.wantNoFile))
				if err != nil {
					t.Fatalf("unexpected error calling filepath.Glob(%q): %v", test.wantNoFile, err)
				}
				if len(paths) != 0 {
					t.Errorf("unexpected files found: %v", paths)
				}
			}
			if (len(test.wantTraceNotContain) > 0 || len(test.wantTraceContain) > 0) && test.wantFile != "" {
				traceData, err := os.ReadFile(filepath.Join(tempDir, test.wantFile))
				if err != nil {
					t.Fatalf("failed to read trace file for content check: %v", err)
				}
				for _, s := range test.wantTraceNotContain {
					if bytes.Contains(traceData, []byte(s)) {
						t.Errorf("trace log must not contain %q", s)
					}
				}
				for _, s := range test.wantTraceContain {
					if !bytes.Contains(traceData, []byte(s)) {
						t.Errorf("trace log must contain %q", s)
					}
				}
			}
			if test.wantErr != nil {
				return
			}

			if len(client.published) < len(test.want) {
				t.Errorf("unexpected number of published events: got:%d want at least:%d", len(client.published), len(test.want))
				test.want = test.want[:len(client.published)]
			}
			client.published = client.published[:len(test.want)]
			for i, got := range client.published {
				if !reflect.DeepEqual(got.Fields, mapstr.M(test.want[i])) {
					t.Errorf("unexpected result for event %d: got:- want:+\n%s", i, cmp.Diff(got.Fields, mapstr.M(test.want[i])))
				}
			}

			switch {
			case len(test.wantCursor) == 0 && len(client.cursors) == 0:
				return
			case len(test.wantCursor) == 0:
				t.Errorf("unexpected cursors: %v", client.cursors)
				return
			}
			if len(client.cursors) < len(test.wantCursor) {
				t.Errorf("unexpected number of cursors events: got:%d want at least:%d", len(client.cursors), len(test.wantCursor))
				test.wantCursor = test.wantCursor[:len(client.published)]
			}
			client.cursors = client.cursors[:len(test.wantCursor)]
			for i, got := range client.cursors {
				if !reflect.DeepEqual(mapstr.M(got), mapstr.M(test.wantCursor[i])) {
					t.Errorf("unexpected cursor for event %d: got:- want:+\n%s", i, cmp.Diff(got, test.wantCursor[i]))
				}
			}
		})
	}
}

var _ inputcursor.Publisher = (*publisher)(nil)

type publisher struct {
	done      func()
	mu        sync.Mutex
	published []beat.Event
	cursors   []map[string]any
}

func (p *publisher) Publish(e beat.Event, cursor any) error {
	p.mu.Lock()
	p.published = append(p.published, e)
	if cursor != nil {
		c, ok := cursor.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid cursor type for testing: %T", cursor)
		}
		p.cursors = append(p.cursors, c)
	}
	p.done()
	p.mu.Unlock()
	return nil
}

func fileSchemePath(path string) string {
	p, err := filepath.Abs(path)
	if err != nil {
		panic(err)
	}
	return (&url.URL{Scheme: "file", Path: p}).String()
}

// missingFileError returns the string of an error for opening a file. This is needed
// for cross-platform testing since Windows returns a different error string.
func missingFileError(path string) string {
	f, err := os.Open(path)
	if err == nil {
		f.Close()
	}
	return fmt.Sprint(err)
}

func newTestServer(serve func(http.Handler) *httptest.Server) func(*testing.T, http.HandlerFunc, map[string]any) {
	return func(t *testing.T, h http.HandlerFunc, config map[string]any) {
		server := serve(h)
		config["resource.url"] = server.URL
		t.Cleanup(server.Close)
	}
}

func newChainTestServer(serve func(http.Handler) *httptest.Server) func(*testing.T, http.HandlerFunc, map[string]any) {
	return func(t *testing.T, h http.HandlerFunc, config map[string]any) {
		r := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/":
				fmt.Fprintln(w, `{"records":[{"id":1}]}`)
			case "/1":
				fmt.Fprintln(w, `{"hello":[{"world":"moon"},{"space":[{"cake":"pumpkin"}]}]}`)
			}
		})
		server := httptest.NewServer(r)
		config["resource.url"] = server.URL
		t.Cleanup(server.Close)
	}
}

//nolint:errcheck // No point checking errors in test server.
func defaultHandler(expectedMethod, expectedBody string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		msg := `{"hello":[{"world":"moon"},{"space":[{"cake":"pumpkin"}]}]}`
		switch {
		case r.Method != expectedMethod:
			w.WriteHeader(http.StatusBadRequest)
			msg = fmt.Sprintf(`{"error":"expected method was %#q"}`, expectedMethod)
		case expectedBody != "":
			body, _ := io.ReadAll(r.Body)
			r.Body.Close()
			if expectedBody != string(body) {
				w.WriteHeader(http.StatusBadRequest)
				msg = fmt.Sprintf(`{"error":"expected body was %#q"}`, expectedBody)
			}
		}

		w.Write([]byte(msg))
	}
}

//nolint:errcheck // No point checking errors in test server.
func retryAfterHandler(after string) http.HandlerFunc {
	var isRetry bool
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if isRetry {
			w.Write([]byte(`{"hello":"world"}`))
			return
		}
		w.Header().Set("Retry-After", after)
		w.WriteHeader(http.StatusTooManyRequests)
		isRetry = true
		w.Write([]byte(`{"error":"too many requests"}`))
	}
}

//nolint:errcheck // No point checking errors in test server.
func rateLimitHandler(limit string, wait time.Duration) http.HandlerFunc {
	var isRetry bool
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if isRetry {
			w.Write([]byte(`{"hello":"world"}`))
			return
		}
		w.Header().Set("X-Rate-Limit-Limit", limit)
		w.Header().Set("X-Rate-Limit-Remaining", "0")
		w.Header().Set("X-Rate-Limit-Reset", fmt.Sprint(time.Now().Add(wait).Unix()))
		w.WriteHeader(http.StatusTooManyRequests)
		isRetry = true
		w.Write([]byte(`{"error":"too many requests"}`))
	}
}

//nolint:errcheck // No point checking errors in test server.
func retryHandler() http.HandlerFunc {
	var count int
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if count == 2 {
			w.Write([]byte(`{"hello":"world"}`))
			return
		}
		// Any 5xx except 501 will result in a retry.
		w.WriteHeader(500)
		count++
	}
}

//nolint:errcheck // No point checking errors in test server.
func tokenAuthHandler(want string, handle http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != want {
			http.Error(w, `{"error":"not authorized"}`, http.StatusBadRequest)
			return
		}

		handle(w, r)
	}
}

func tokenAuthHandlerWithHeader(want, headerName string, handle http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		value := r.Header.Get(headerName)
		if value != want {
			http.Error(w, `{"error":"not authorized"}`, http.StatusUnauthorized)
			return
		}

		handle(w, r)
	}
}

func awsAuthHandler(expectedTokenID string, handle http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if !strings.HasPrefix(authHeader, fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/", expectedTokenID)) {
			http.Error(w, `{"error":"not authorized"}`, http.StatusBadRequest)
			return
		}

		amzDate := r.Header.Get("X-Amz-Date")
		if amzDate == "" {
			http.Error(w, `{"error":"not authorized"}`, http.StatusBadRequest)
			return
		}

		handle(w, r)
	}
}

//nolint:errcheck // No point checking errors in test server.
func digestAuthHandler(user, pass, realm, nonce string, handle http.HandlerFunc) http.HandlerFunc {
	chal := &digest.Challenge{
		Realm:     realm,
		Nonce:     nonce,
		Algorithm: "SHA-256",
		QOP:       []string{"auth"},
	}
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "" {
			w.Header().Add("WWW-Authenticate", chal.String())
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		reqCred, err := digest.ParseCredentials(auth)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		srvCred, err := digest.Digest(chal, digest.Options{
			Method:   r.Method,
			URI:      r.URL.RequestURI(),
			Cnonce:   reqCred.Cnonce,
			Count:    reqCred.Nc,
			Username: user,
			Password: pass,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if reqCred.Response != srvCred.Response {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":"not authorized"}`))
			return
		}

		handle(w, r)
	}
}

//nolint:errcheck // No point checking errors in test server.
func oauth2Handler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		oauth2TokenHandler(w, r)
		return
	}

	w.Header().Set("content-type", "application/json")
	switch {
	case r.Method != http.MethodPost:
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong method"}`))
	case r.Header.Get("Authorization") != "Bearer abcd":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong bearer"}`))
	default:
		w.Write([]byte(`{"hello":"world"}`))
	}
}

// jwtHandler checks that the request is authenticated with a Bearer JWT signed
// with the test key, whose iss claim starts with issPrefix, and that the
// fingerprint in the iss claim matches the test key.
//
//nolint:errcheck // No point checking errors in test server.
func jwtHandler(w http.ResponseWriter, r *http.Request, issPrefix string) {
	w.Header().Set("content-type", "application/json")
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"no bearer"}`))
		return
	}
	claims, tok, err := parseTestJWT(raw)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	const fp = testBoxPEMFingerprint
	switch {
	case claims["iss"] != issPrefix+fp:
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]any{"error": "wrong iss", "iss": claims["iss"]})
	case claims["sub"] != "ACCT.USER":
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"wrong sub"}`))
	case tok.Header["kid"] != "k1":
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"wrong kid"}`))
	default:
		w.Write([]byte(`{"hello":"world"}`))
	}
}

func parseTestJWT(raw string) (jwt.MapClaims, *jwt.Token, error) {
	key, err := jwtauth.ParsePrivateKey([]byte(testBoxPEMForConfig), "")
	if err != nil {
		return nil, nil, err
	}
	claims := jwt.MapClaims{}
	tok, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) {
		return key.Public(), nil
	}, jwt.WithValidMethods([]string{"RS256"}), jwt.WithExpirationRequired(), jwt.WithIssuedAt())
	return claims, tok, err
}

// jwtGrantHandler is a token endpoint for the JWT bearer grant that issues the
// token "abcd", and a resource that requires it.
//
//nolint:errcheck // No point checking errors in test server.
func jwtGrantHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/token" {
		oauth2Handler(w, r)
		return
	}
	w.Header().Set("content-type", "application/json")
	r.ParseForm()
	claims, _, err := parseTestJWT(r.FormValue("assertion"))
	switch {
	case r.FormValue("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong grant_type"}`))
	case err != nil:
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant", "error_description": err.Error()})
	case claims["iss"] != "integration_key" || claims["sub"] != "user_guid" || claims["aud"] != "account.example.com" || claims["scope"] != "signature impersonation":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong claims"}`))
	case r.FormValue("param1") != "v1":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong param1"}`))
	default:
		w.Write([]byte(`{"token_type": "Bearer", "expires_in": "60", "access_token": "abcd"}`))
	}
}

// jwtClientAssertionHandler is a token endpoint for the client credentials
// grant with a JWT client assertion that issues the token "abcd", and a
// resource that requires it.
//
//nolint:errcheck // No point checking errors in test server.
func jwtClientAssertionHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/token" {
		oauth2Handler(w, r)
		return
	}
	w.Header().Set("content-type", "application/json")
	r.ParseForm()
	claims, _, err := parseTestJWT(r.FormValue("client_assertion"))
	switch {
	case r.FormValue("grant_type") != "client_credentials":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong grant_type"}`))
	case r.FormValue("client_assertion_type") != "urn:ietf:params:oauth:client-assertion-type:jwt-bearer":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong client_assertion_type"}`))
	case err != nil:
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client", "error_description": err.Error()})
	case claims["iss"] != "a_client_id" || claims["sub"] != "a_client_id":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong claims"}`))
	case !strings.HasPrefix(fmt.Sprint(claims["aud"]), "http://127.0.0.1:") || !strings.HasSuffix(fmt.Sprint(claims["aud"]), "/token"):
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"aud is not the token url"}`))
	case r.FormValue("client_id") != "a_client_id":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong client_id"}`))
	case r.FormValue("scope") != "scope1 scope2":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong scope"}`))
	default:
		w.Write([]byte(`{"token_type": "Bearer", "expires_in": "60", "access_token": "abcd"}`))
	}
}

//nolint:errcheck // No point checking errors in test server.
func oauth2TokenHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("content-type", "application/json")
	r.ParseForm()
	switch {
	case r.Method != http.MethodPost:
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong method"}`))
	case r.FormValue("grant_type") != "client_credentials":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong grant_type"}`))
	case r.FormValue("client_id") != "a_client_id":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong client_id"}`))
	case r.FormValue("client_secret") != "a_client_secret":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong client_secret"}`))
	case r.FormValue("scope") != "scope1 scope2":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong scope"}`))
	case r.FormValue("param1") != "v1":
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"wrong param1"}`))
	default:
		w.Write([]byte(`{"token_type": "Bearer", "expires_in": "60", "access_token": "abcd"}`))
	}
}

//nolint:errcheck // No point checking errors in test server.
func dateCursorHandler() http.HandlerFunc {
	var count int
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch count {
		case 0:
			if q := r.URL.Query().Get("$filter"); q != "alertCreationTime ge 2002-10-02T14:50:00Z" {
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":"wrong initial cursor value: ` + q + `"}`))
				return
			}
			w.Write([]byte(`{"@timestamp":"2002-10-02T15:00:00Z","foo":"bar"}`))
		case 1:
			if q := r.URL.Query().Get("$filter"); q != "alertCreationTime ge 2002-10-02T15:00:00Z" {
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":"wrong cursor value: ` + q + `"}`))
				return
			}
			w.Write([]byte(`{"@timestamp":"2002-10-02T15:00:01Z","foo":"bar"}`))
		case 2:
			if q := r.URL.Query().Get("$filter"); q != "alertCreationTime ge 2002-10-02T15:00:01Z" {
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":"wrong cursor value: ` + q + `"}`))
				return
			}
			w.Write([]byte(`{"@timestamp":"2002-10-02T15:00:02Z","foo":"bar"}`))
		}
		count++
	}
}

//nolint:errcheck // No point checking errors in test server.
func paginationHandler() http.HandlerFunc {
	var count int
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch count {
		case 0:
			w.Write([]byte(`{"@timestamp":"2002-10-02T15:00:00Z","nextPageToken":"bar","items":[{"foo":"a"}]}`))
		case 1:
			if r.URL.Query().Get("page") != "bar" {
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":"wrong page token value"}`))
				return
			}
			w.Write([]byte(`{"@timestamp":"2002-10-02T15:00:01Z","items":[{"foo":"b"}]}`))
		case 2:
			w.Write([]byte(`{"@timestamp":"2002-10-02T15:00:02Z","items":[{"foo":"c"}]}`))
		case 3:
			w.Write([]byte(`{"@timestamp":"2002-10-02T15:00:03Z","items":[{"foo":"d"}]}`))
		}
		count++
	}
}

var redactorTests = []struct {
	name  string
	state mapstr.M
	cfg   *redact

	wantOrig   string
	wantRedact string
}{
	{
		name: "nil_redact",
		state: mapstr.M{
			"auth": mapstr.M{
				"user": "fred",
				"pass": "top_secret",
			},
			"other": "data",
		},
		cfg:        nil,
		wantOrig:   `{"auth":{"pass":"top_secret","user":"fred"},"other":"data"}`,
		wantRedact: `{"auth":{"pass":"top_secret","user":"fred"},"other":"data"}`,
	},
	{
		name: "auth_no_delete",
		state: mapstr.M{
			"auth": mapstr.M{
				"user": "fred",
				"pass": "top_secret",
			},
			"other": "data",
		},
		cfg: &redact{
			Fields: []string{"auth"},
			Delete: false,
		},
		wantOrig:   `{"auth":{"pass":"top_secret","user":"fred"},"other":"data"}`,
		wantRedact: `{"auth":"*","other":"data"}`,
	},
	{
		name: "auth_delete",
		state: mapstr.M{
			"auth": mapstr.M{
				"user": "fred",
				"pass": "top_secret",
			},
			"other": "data",
		},
		cfg: &redact{
			Fields: []string{"auth"},
			Delete: true,
		},
		wantOrig:   `{"auth":{"pass":"top_secret","user":"fred"},"other":"data"}`,
		wantRedact: `{"other":"data"}`,
	},
	{
		name: "pass_no_delete",
		state: mapstr.M{
			"auth": mapstr.M{
				"user": "fred",
				"pass": "top_secret",
			},
			"other": "data",
		},
		cfg: &redact{
			Fields: []string{"auth.pass"},
			Delete: false,
		},
		wantOrig:   `{"auth":{"pass":"top_secret","user":"fred"},"other":"data"}`,
		wantRedact: `{"auth":{"pass":"*","user":"fred"},"other":"data"}`,
	},
	{
		name: "pass_delete",
		state: mapstr.M{
			"auth": mapstr.M{
				"user": "fred",
				"pass": "top_secret",
			},
			"other": "data",
		},
		cfg: &redact{
			Fields: []string{"auth.pass"},
			Delete: true,
		},
		wantOrig:   `{"auth":{"pass":"top_secret","user":"fred"},"other":"data"}`,
		wantRedact: `{"auth":{"user":"fred"},"other":"data"}`,
	},
	{
		name: "multi_cursor_no_delete",
		state: mapstr.M{
			"cursor": []mapstr.M{
				{"key": "val_one", "other": "data"},
				{"key": "val_two", "other": "data"},
			},
			"other": "data",
		},
		cfg: &redact{
			Fields: []string{"cursor.key"},
			Delete: false,
		},
		wantOrig:   `{"cursor":[{"key":"val_one","other":"data"},{"key":"val_two","other":"data"}],"other":"data"}`,
		wantRedact: `{"cursor":[{"key":"*","other":"data"},{"key":"*","other":"data"}],"other":"data"}`,
	},
	{
		name: "multi_cursor_delete",
		state: mapstr.M{
			"cursor": []mapstr.M{
				{"key": "val_one", "other": "data"},
				{"key": "val_two", "other": "data"},
			},
			"other": "data",
		},
		cfg: &redact{
			Fields: []string{"cursor.key"},
			Delete: true,
		},
		wantOrig:   `{"cursor":[{"key":"val_one","other":"data"},{"key":"val_two","other":"data"}],"other":"data"}`,
		wantRedact: `{"cursor":[{"other":"data"},{"other":"data"}],"other":"data"}`,
	},
	{
		name: "secret_flat_no_delete",
		state: mapstr.M{
			"secret": mapstr.M{
				"api_key": "super_secret_key",
			},
			"other": "data",
		},
		cfg: &redact{
			Fields: []string{"secret"},
			Delete: false,
		},
		wantOrig:   `{"other":"data","secret":{"api_key":"super_secret_key"}}`,
		wantRedact: `{"other":"data","secret":"*"}`,
	},
	{
		name: "secret_flat_delete",
		state: mapstr.M{
			"secret": mapstr.M{
				"api_key": "super_secret_key",
			},
			"other": "data",
		},
		cfg: &redact{
			Fields: []string{"secret"},
			Delete: true,
		},
		wantOrig:   `{"other":"data","secret":{"api_key":"super_secret_key"}}`,
		wantRedact: `{"other":"data"}`,
	},
	{
		name: "secret_nested_no_delete",
		state: mapstr.M{
			"secret": mapstr.M{
				"auth": mapstr.M{
					"user":     "admin",
					"password": "p@ss",
				},
				"token": "bearer_xyz",
			},
			"other": "data",
		},
		cfg: &redact{
			Fields: []string{"secret"},
			Delete: false,
		},
		wantOrig:   `{"other":"data","secret":{"auth":{"password":"p@ss","user":"admin"},"token":"bearer_xyz"}}`,
		wantRedact: `{"other":"data","secret":"*"}`,
	},
	{
		name: "secret_absent_no_op",
		state: mapstr.M{
			"other":   "data",
			"another": "value",
		},
		cfg: &redact{
			Fields: []string{"secret"},
			Delete: false,
		},
		wantOrig:   `{"another":"value","other":"data"}`,
		wantRedact: `{"another":"value","other":"data"}`,
	},
}

func TestRedactor(t *testing.T) {
	for _, test := range redactorTests {
		t.Run(test.name, func(t *testing.T) {
			got := fmt.Sprint(redactor{state: test.state, cfg: test.cfg})
			orig := fmt.Sprint(test.state)
			if orig != test.wantOrig {
				t.Errorf("unexpected original state after redaction:\n--- got\n--- want\n%s", cmp.Diff(orig, test.wantOrig))
			}
			if got != test.wantRedact {
				t.Errorf("unexpected redaction:\n--- got\n--- want\n%s", cmp.Diff(got, test.wantRedact))
			}
		})
	}
}

func TestGetResourceAttributesIncludesInputType(t *testing.T) {
	env := v2.Context{IDWithoutName: "input-id"}
	cfg := config{
		DataStream: "foo.bar",
		Package: map[string]string{
			"name":    "foo",
			"version": "1.2.3",
		},
	}

	attrs := getResourceAttributes(env, cfg)
	attrsMap := toResourceAttributeMap(attrs)

	if got, want := attrsMap["input_type"], "cel"; got != want {
		t.Errorf("input_type should be set from input name: got %q, want %q", got, want)
	}
}

func TestGetResourceAttributesInputTypeCannotBeOverridden(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "input_type=httpjson,deployment.environment=production")

	env := v2.Context{IDWithoutName: "input-id"}
	cfg := config{
		DataStream: "foo.bar",
		Package: map[string]string{
			"name":    "foo",
			"version": "1.2.3",
		},
	}

	attrs := getResourceAttributes(env, cfg)
	attrsMap := toResourceAttributeMap(attrs)

	if got, want := attrsMap["input_type"], "cel"; got != want {
		t.Errorf("built-in input_type should not be overridden from OTEL_RESOURCE_ATTRIBUTES: got %q, want %q", got, want)
	}
	if got, want := attrsMap["deployment.environment"], "production"; got != want {
		t.Errorf("custom resource attributes from OTEL_RESOURCE_ATTRIBUTES should still be included: got %q, want %q", got, want)
	}
}

func toResourceAttributeMap(attrs []attribute.KeyValue) map[string]string {
	result := make(map[string]string, len(attrs))
	for _, attr := range attrs {
		result[string(attr.Key)] = attr.Value.AsString()
	}
	return result
}

// sameErrorOrContains reports whether got matches want: both nil, or got's
// message contains want's message.
func sameErrorOrContains(got, want error) bool {
	switch {
	case got == nil && want == nil:
		return true
	case got == nil, want == nil:
		return false
	default:
		return strings.Contains(got.Error(), want.Error())
	}
}
