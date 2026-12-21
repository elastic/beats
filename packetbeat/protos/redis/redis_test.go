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

//go:build !integration

package redis

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/elastic/beats/v7/packetbeat/protos/tcp"
	"github.com/elastic/beats/v7/pkg/logp"
)

func newTestStream(content []byte) *stream {
	st := newStream(time.Now(), nil, logp.NewNopLogger())
	st.Append(content)
	return st
}

func parse(content []byte) (*redisMessage, bool, bool) {
	st := newTestStream(content)
	ok, complete := st.parser.parse(&st.Buf)
	return st.parser.message, ok, complete
}

var noArgsRequest = []byte("*1\r\n" +
	"$4\r\n" +
	"INFO\r\n")

func TestRedisParser_NoArgsRequest(t *testing.T) {
	msg, ok, complete := parse(noArgsRequest)

	assert.True(t, ok)
	assert.True(t, complete)
	assert.True(t, msg.isRequest)
	assert.Equal(t, "INFO", string(msg.message))
	assert.Equal(t, len(noArgsRequest), msg.size)
}

var arrayRequest = []byte("*3\r\n" +
	"$3\r\n" +
	"SET\r\n" +
	"$4\r\n" +
	"key1\r\n" +
	"$5\r\n" +
	"Hello\r\n")

func TestRedisParser_ArrayRequest(t *testing.T) {
	msg, ok, complete := parse(arrayRequest)

	assert.True(t, ok)
	assert.True(t, complete)
	assert.True(t, msg.isRequest)
	assert.Equal(t, "SET key1 Hello", string(msg.message))
	assert.Equal(t, "SET", string(msg.method))
	assert.Equal(t, "key1", string(msg.path))
	assert.Equal(t, len(arrayRequest), msg.size)
}

var arrayRequest2 = []byte("*3\r\n" +
	"$6\r\n" +
	"CONFIG\r\n" +
	"$3\r\n" +
	"GET\r\n" +
	"$1\r\n" +
	"*\r\n")

func TestRedisParser_ArrayRequest2(t *testing.T) {
	msg, ok, complete := parse(arrayRequest2)

	assert.True(t, ok)
	assert.True(t, complete)
	assert.True(t, msg.isRequest)
	assert.Equal(t, "CONFIG GET *", string(msg.message))
	assert.Equal(t, "CONFIG GET", string(msg.method))
	assert.Equal(t, "*", string(msg.path))
	assert.Equal(t, len(arrayRequest2), msg.size)
}

var arrayResponse = []byte("*4\r\n" +
	"$3\r\n" +
	"foo\r\n" +
	"$-1\r\n" +
	"$3\r\n" +
	"bar\r\n" +
	":23\r\n")

func TestRedisParser_ArrayResponse(t *testing.T) {
	msg, ok, complete := parse(arrayResponse)

	assert.True(t, ok)
	assert.True(t, complete)
	assert.False(t, msg.isRequest)
	assert.Equal(t, "[foo, nil, bar, 23]", string(msg.message))
	assert.Equal(t, len(arrayResponse), msg.size)
}

var arrayNestedMessage = []byte("*3\r\n" +
	"*-1\r\n" +
	"+foo\r\n" +
	"*2\r\n" +
	":1\r\n" +
	"+bar\r\n")

func TestRedisParser_ArrayNested(t *testing.T) {
	msg, ok, complete := parse(arrayNestedMessage)

	assert.True(t, ok)
	assert.True(t, complete)
	assert.False(t, msg.isRequest)
	assert.Equal(t, "[nil, foo, [1, bar]]", string(msg.message))
	assert.Equal(t, len(arrayNestedMessage), msg.size)
}

func TestRedisParser_SimpleString(t *testing.T) {
	message := []byte("+OK\r\n")
	msg, ok, complete := parse(message)

	assert.True(t, ok)
	assert.True(t, complete)
	assert.False(t, msg.isRequest)
	assert.Equal(t, "OK", string(msg.message))
	assert.Equal(t, len(message), msg.size)
}

func TestRedisParser_InvalidBulkLength(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
	}{
		{name: "minus two", message: "$-2\r\n"},
		{name: "minus three", message: "$-3\r\n"},
		{name: "minimum int64", message: "$-9223372036854775808\r\n"},
		{name: "array element", message: "*1\r\n$-2\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.NotPanics(t, func() {
				_, ok, complete := parse([]byte(tc.message))
				assert.False(t, ok, "invalid bulk length must be rejected")
				assert.False(t, complete, "invalid bulk length must not yield a complete message")
			}, "invalid bulk length must not panic the parser")
		})
	}
}

func TestRedisParser_InvalidArrayLength(t *testing.T) {
	for _, tc := range []struct {
		name    string
		message string
	}{
		{name: "minus two", message: "*-2\r\n"},
		{name: "minus three", message: "*-3\r\n"},
		{name: "minimum int64", message: "*-9223372036854775808\r\n"},
		{name: "nested array element", message: "*1\r\n*-2\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.NotPanics(t, func() {
				_, ok, complete := parse([]byte(tc.message))
				assert.False(t, ok, "invalid array length must be rejected")
				assert.False(t, complete, "invalid array length must not yield a complete message")
			}, "invalid array length must not panic the parser")
		})
	}
}

func TestRedisParser_ArrayNestingDepth(t *testing.T) {
	// nest builds n nested single-element arrays around a simple string.
	nest := func(n int) []byte {
		return []byte(strings.Repeat("*1\r\n", n) + "+x\r\n")
	}

	t.Run("at_limit", func(t *testing.T) {
		_, ok, complete := parse(nest(maxArrayDepth))
		assert.True(t, ok, "nesting at the limit must be accepted")
		assert.True(t, complete, "nesting at the limit must yield a complete message")
	})

	t.Run("empty_array_over_limit", func(t *testing.T) {
		msg := []byte(strings.Repeat("*1\r\n", maxArrayDepth) + "*0\r\n")
		_, ok, complete := parse(msg)
		assert.True(t, ok, "an empty array does not recur and must be accepted")
		assert.True(t, complete, "an empty array at the limit must yield a complete message")
	})

	t.Run("over_limit", func(t *testing.T) {
		_, ok, complete := parse(nest(maxArrayDepth + 1))
		assert.False(t, ok, "nesting over the limit must be rejected")
		assert.False(t, complete, "nesting over the limit must not yield a complete message")
	})

	// Without a depth limit this stream, which fits in the stream buffer
	// (tcp.TCPMaxDataInStream, 10 MiB), recurs about 2.6 million levels deep and kills the process
	// with an unrecoverable stack overflow rather than failing the test.
	t.Run("stream_buffer_sized", func(t *testing.T) {
		_, ok, complete := parse([]byte(strings.Repeat("*1\r\n", tcp.TCPMaxDataInStream/4)))
		assert.False(t, ok, "deeply nested arrays must be rejected")
		assert.False(t, complete, "deeply nested arrays must not yield a complete message")
	})
}

func TestRedisParser_NilString(t *testing.T) {
	message := []byte("$-1\r\n")
	msg, ok, complete := parse(message)

	assert.True(t, ok)
	assert.True(t, complete)
	assert.False(t, msg.isRequest)
	assert.Equal(t, "nil", string(msg.message))
	assert.Equal(t, len(message), msg.size)
}

func TestRedisParser_EmptyString(t *testing.T) {
	message := []byte("$0\r\n\r\n")
	msg, ok, complete := parse(message)

	assert.True(t, ok)
	assert.True(t, complete)
	assert.False(t, msg.isRequest)
	assert.Equal(t, "", string(msg.message))
	assert.Equal(t, len(message), msg.size)
}

func TestRedisParser_LenString(t *testing.T) {
	message := []byte("$5\r\n" +
		"12345\r\n")
	msg, ok, complete := parse(message)

	assert.True(t, ok)
	assert.True(t, complete)
	assert.False(t, msg.isRequest)
	assert.Equal(t, "12345", string(msg.message))
	assert.Equal(t, len(message), msg.size)
}

func TestRedisParser_LenStringWithCRLF(t *testing.T) {
	message := []byte("$7\r\n" +
		"123\r\n45\r\n")
	msg, ok, complete := parse(message)

	assert.True(t, ok)
	assert.True(t, complete)
	assert.False(t, msg.isRequest)
	assert.Equal(t, "123\r\n45", string(msg.message))
	assert.Equal(t, len(message), msg.size)
}

func TestRedisParser_EmptyArray(t *testing.T) {
	message := []byte("*0\r\n")
	msg, ok, complete := parse(message)

	assert.True(t, ok)
	assert.True(t, complete)
	assert.False(t, msg.isRequest)
	assert.Equal(t, "[]", string(msg.message))
	assert.Equal(t, len(message), msg.size)
}

var (
	array2PassesPart1 = []byte("*3\r\n" +
		"$3\r\n" +
		"SET\r\n" +
		"$4\r\n")
	array2PassesPart2 = []byte("key1\r\n" +
		"$5\r\n" +
		"Hello\r\n")
)

func TestRedisParser_Array2Passes(t *testing.T) {
	st := newTestStream(array2PassesPart1)
	ok, complete := st.parser.parse(&st.Buf)
	assert.True(t, ok)
	assert.False(t, complete)

	st.Stream.Append(array2PassesPart2)
	ok, complete = st.parser.parse(&st.Buf)
	msg := st.parser.message

	assert.True(t, ok)
	assert.True(t, complete)
	assert.True(t, msg.isRequest)
	assert.Equal(t, "SET key1 Hello", string(msg.message))
	assert.Equal(t, len(array2PassesPart1)+len(array2PassesPart2), msg.size)
}

func TestRedisParser_SplitArrayHeader(t *testing.T) {
	for _, tc := range []struct {
		name      string
		parts     [][]byte
		wantReq   bool
		wantMsg   string
		wantTotal int
	}{
		{
			name: "split after star",
			parts: [][]byte{
				[]byte("*"),
				[]byte("3\r\n$3\r\nSET\r\n$4\r\nkey1\r\n$5\r\nHello\r\n"),
			},
			wantReq:   true,
			wantMsg:   "SET key1 Hello",
			wantTotal: len(arrayRequest),
		},
		{
			name: "split before CR",
			parts: [][]byte{
				[]byte("*3"),
				[]byte("\r\n$3\r\nSET\r\n$4\r\nkey1\r\n$5\r\nHello\r\n"),
			},
			wantReq:   true,
			wantMsg:   "SET key1 Hello",
			wantTotal: len(arrayRequest),
		},
		{
			name: "split between CR and LF",
			parts: [][]byte{
				[]byte("*3\r"),
				[]byte("\n$3\r\nSET\r\n$4\r\nkey1\r\n$5\r\nHello\r\n"),
			},
			wantReq:   true,
			wantMsg:   "SET key1 Hello",
			wantTotal: len(arrayRequest),
		},
		{
			name: "nested array split header",
			parts: [][]byte{
				[]byte("*2\r\n*1\r"),
				[]byte("\n$3\r\nfoo\r\n+OK\r\n"),
			},
			wantReq:   false,
			wantMsg:   "[[foo], OK]",
			wantTotal: len("*2\r\n*1\r\n$3\r\nfoo\r\n+OK\r\n"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newTestStream(tc.parts[0])
			ok, complete := st.parser.parse(&st.Buf)
			assert.True(t, ok, "incomplete array header must not report parse error")
			assert.False(t, complete, "incomplete array header must wait for more data")

			st.Stream.Append(tc.parts[1])
			ok, complete = st.parser.parse(&st.Buf)
			assert.True(t, ok)
			assert.True(t, complete)
			assert.Equal(t, tc.wantReq, st.parser.message.isRequest)
			assert.Equal(t, tc.wantMsg, string(st.parser.message.message))
			assert.Equal(t, tc.wantTotal, st.parser.message.size)
		})
	}
}

func TestRedisParser_PipelinedSegmentedStream(t *testing.T) {
	const numRequests = 20
	var raw []byte
	for i := 0; i < numRequests; i++ {
		raw = append(raw, arrayRequest...)
	}

	st := newStream(time.Now(), nil, logp.NewNopLogger())
	parsed := 0
	const segSize = 3
	for off := 0; off < len(raw); off += segSize {
		end := off + segSize
		if end > len(raw) {
			end = len(raw)
		}
		assert.NoError(t, st.Append(raw[off:end]))
		for st.Buf.Len() > 0 {
			if st.parser.message == nil {
				st.parser.message = newMessage(time.Now())
			}
			ok, complete := st.parser.parse(&st.Buf)
			if !assert.True(t, ok, "unexpected parse failure at byte offset %d", off) {
				return
			}
			if !complete {
				break
			}
			assert.Equal(t, "SET key1 Hello", string(st.parser.message.message))
			parsed++
			st.PrepareForNewMessage()
		}
	}
	assert.Equal(t, numRequests, parsed)
}

func BenchmarkParserNoArgsResult(b *testing.B) {
	for i := 0; i < b.N; i++ {
		parse(noArgsRequest)
	}
}

func BenchmarkParserArrayRequest(b *testing.B) {
	for i := 0; i < b.N; i++ {
		parse(arrayRequest)
	}
}

func BenchmarkParserArrayResponse(b *testing.B) {
	for i := 0; i < b.N; i++ {
		parse(arrayResponse)
	}
}

func BenchmarkParserArrayNested(b *testing.B) {
	for i := 0; i < b.N; i++ {
		parse(arrayNestedMessage)
	}
}

func BenchmarkParserArray2Passes(b *testing.B) {
	for i := 0; i < b.N; i++ {
		st := newTestStream(array2PassesPart1)
		st.parser.parse(&st.Buf)

		st.Stream.Append(array2PassesPart2)
		st.parser.parse(&st.Buf)
	}
}
