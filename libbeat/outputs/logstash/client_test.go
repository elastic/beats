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

package logstash

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/libbeat/beat"
	"github.com/elastic/beats/v7/libbeat/common/transport/transptest"
	"github.com/elastic/beats/v7/libbeat/outputs/outest"
	"github.com/elastic/beats/v7/pkg/mapstr"
	"github.com/elastic/beats/v7/pkg/transport"
	v2 "github.com/elastic/go-lumber/server/v2"
)

const (
	driverCmdQuit = iota
	driverCmdPublish
	driverCmdConnect
	driverCmdClose
)

type testClientDriver interface {
	Connect()
	Close()
	Stop()
	Publish(*outest.Batch)
	Returns() []testClientReturn
}

type clientFactory func(*transport.Client) testClientDriver

type testClientReturn struct {
	batch *outest.Batch
	err   error
}

type testDriverCommand struct {
	code  int
	batch *outest.Batch
}

func testSendZero(t *testing.T, factory clientFactory) {
	server := transptest.NewMockServerTCP(t, time.Second, "", nil)
	defer server.Close()

	sock, transp, err := server.ConnectPair()
	require.NoError(t, err, "Failed to connect server and client")

	client := factory(transp)
	defer sock.Close()
	defer transp.Close()

	client.Publish(outest.NewBatch())

	client.Stop()
	returns := client.Returns()

	require.Len(t, returns, 1)
	assert.Equal(t, []outest.BatchSignal{{Tag: outest.BatchACK}}, returns[0].batch.Signals)
	assert.NoError(t, returns[0].err)
}

func testSimpleEvent(t *testing.T, factory clientFactory) {
	mock, server := newLumberServer(t)

	transp, err := mock.Connect()
	require.NoError(t, err, "Failed to connect")
	client := factory(transp)
	defer transp.Close()
	defer client.Stop()

<<<<<<< HEAD
	event := beat.Event{
		Fields: mapstr.M{
			"name": "me",
			"line": 10,
		},
	}
	go client.Publish(outest.NewBatch(event))

	// try to receive event from server
	batch := server.Receive()
	batch.ACK()

	// validate
	events := batch.Events
	assert.Equal(t, 1, len(events))
	msg := events[0].(map[string]interface{})
	assert.Equal(t, "me", msg["name"])
	assert.Equal(t, 10.0, msg["line"])
=======
	publishLine(t, client, server, 10)
>>>>>>> 022887e (logstash: stop the TTL and status tests waiting 10s each (#55478))
}

func testSimpleEventWithTTL(t *testing.T, factory clientFactory) {
	// Outside the synctest bubble: goroutines blocked on the network stop its fake clock.
	mock, server := newLumberServer(t)

	synctest.Test(t, func(t *testing.T) {
		transp, err := mock.Connect()
		require.NoError(t, err, "Failed to connect")
		client := factory(transp)
		defer transp.Close()
		defer client.Stop()

		firstConn := publishLine(t, client, server, 10)
		// Twice the TTL configured by the client factory.
		time.Sleep(10 * time.Second)
		secondConn := publishLine(t, client, server, 11)

<<<<<<< HEAD
	// try to receive event from server
	batch := server.Receive()
	batch.ACK()

	// validate
	events := batch.Events
	assert.Equal(t, 1, len(events))
	msg := events[0].(map[string]interface{})
	assert.Equal(t, "me", msg["name"])
	assert.Equal(t, 10.0, msg["line"])

	//wait 10 seconds (ttl: 5 seconds) then send the event again
	time.Sleep(10 * time.Second)

	event = beat.Event{
		Timestamp: time.Now(),
		Fields:    mapstr.M{"type": "test", "name": "me", "line": 11},
	}
	go client.Publish(outest.NewBatch(event))

	// try to receive event from server
	batch = server.Receive()
	batch.ACK()

	// validate
	events = batch.Events
	assert.Equal(t, 1, len(events))
	msg = events[0].(map[string]interface{})
	assert.Equal(t, "me", msg["name"])
	assert.Equal(t, 11.0, msg["line"])
=======
		assert.NotEqual(t, firstConn, secondConn, "the client must reconnect once the TTL has expired")
	})
>>>>>>> 022887e (logstash: stop the TTL and status tests waiting 10s each (#55478))
}

func testStructuredEvent(t *testing.T, factory clientFactory) {
	mock, server := newLumberServer(t)

	transp, err := mock.Connect()
	require.NoError(t, err, "Failed to connect")
	client := factory(transp)
	defer transp.Close()
	defer client.Stop()

	event := beat.Event{Fields: mapstr.M{
		"type": "test",
		"name": "test",
		"struct": mapstr.M{
			"field1": 1,
			"field2": true,
			"field3": []int{1, 2, 3},
			"field4": []interface{}{
				1,
				"test",
				mapstr.M{
					"sub": "field",
				},
			},
			"field5": mapstr.M{
				"sub1": 2,
			},
		},
	}}
	go client.Publish(outest.NewBatch(event))

	batch := server.Receive()
	batch.ACK()

	require.Len(t, batch.Events, 1)
	msg := batch.Events[0].(map[string]any)
	assert.Equal(t, "test", msg["name"])
	// Decoded from JSON: numbers are float64 and arrays are []any.
	assert.Equal(t, map[string]any{
		"field1": 1.0,
		"field2": true,
		"field3": []any{1.0, 2.0, 3.0},
		"field4": []any{1.0, "test", map[string]any{"sub": "field"}},
		"field5": map[string]any{"sub1": 2.0},
	}, msg["struct"])
}

<<<<<<< HEAD
func eventGet(event interface{}, path string) interface{} {
	doc := event.(map[string]interface{})
	elems := strings.Split(path, ".")
	for i := 0; i < len(elems)-1; i++ {
		doc = doc[elems[i]].(map[string]interface{})
	}
	return doc[elems[len(elems)-1]]
=======
// newLumberServer starts a lumberjack v2 server on a mock TCP listener.
func newLumberServer(t *testing.T) (*transptest.MockServer, *v2.Server) {
	t.Helper()
	mock := transptest.NewMockServerTCP(t, time.Second, "", nil)
	server, err := v2.NewWithListener(mock.Listener)
	require.NoError(t, err, "Failed to start the lumberjack server")
	t.Cleanup(func() { server.Close() })
	return mock, server
}

// publishLine publishes an event carrying line, checks the server receives it
// and returns the address of the connection it arrived on.
func publishLine(t *testing.T, client testClientDriver, server *v2.Server, line int) string {
	t.Helper()
	go client.Publish(outest.NewBatch(beat.Event{
		Timestamp: time.Now(),
		Fields:    mapstr.M{"name": "me", "line": line},
	}))

	batch := server.Receive()
	batch.ACK()

	require.Len(t, batch.Events, 1)
	msg := batch.Events[0].(map[string]any)
	assert.Equal(t, "me", msg["name"])
	assert.Equal(t, float64(line), msg["line"])
	return batch.RemoteAddr
>>>>>>> 022887e (logstash: stop the TTL and status tests waiting 10s each (#55478))
}
