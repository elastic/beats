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

//go:build windows

package eventlog

import (
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/eventlog"

	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	"github.com/elastic/beats/v7/pkg/monitoring"
	"github.com/elastic/beats/v7/winlogbeat/checkpoint"
	"github.com/elastic/beats/v7/winlogbeat/sys/wineventlog"
	"github.com/elastic/go-sysinfo/providers/windows"
)

const (
	// Names that are registered by the test for logging events.
	providerName   = "WinlogbeatTestGo"
	sourceName     = "Integration Test"
	customXMLQuery = `<QueryList>
    <Query Id="0" Path="WinlogbeatTestGo">
        <Select Path="WinlogbeatTestGo">*</Select>
    </Query>
</QueryList>`

	// Event message files used when logging events.

	// EventCreate.exe has valid event IDs in the range of 1-1000 where each
	// event message requires a single parameter.
	eventCreateMsgFile = "%SystemRoot%\\System32\\EventCreate.exe"
)

func TestWinEventLogConfig_Validate(t *testing.T) {
	tests := []struct {
		In      winEventLogConfig
		WantErr bool
		Desc    string
	}{
		{
			In: winEventLogConfig{
				ConfigCommon: ConfigCommon{
					ID:       "test",
					XMLQuery: customXMLQuery,
				},
			},
			WantErr: false,
			Desc:    "xml query: all good",
		},
		{
			In: winEventLogConfig{
				ConfigCommon: ConfigCommon{
					ID:       "test",
					XMLQuery: customXMLQuery[:len(customXMLQuery)-4], // Malformed XML by truncation.
				},
			},
			WantErr: true,
			Desc:    "xml query: malformed XML",
		},
		{
			In: winEventLogConfig{
				ConfigCommon: ConfigCommon{
					XMLQuery: customXMLQuery,
				},
			},
			WantErr: true,
			Desc:    "xml query: missing ID",
		},
		{
			In: winEventLogConfig{
				ConfigCommon: ConfigCommon{
					ID:       "test",
					Name:     "test",
					XMLQuery: customXMLQuery,
				},
			},
			WantErr: true,
			Desc:    "xml query: conflicting keys (xml query and name)",
		},
		{
			In: winEventLogConfig{
				ConfigCommon: ConfigCommon{
					ID:       "test",
					XMLQuery: customXMLQuery,
				},
				SimpleQuery: query{IgnoreOlder: 1},
			},
			WantErr: true,
			Desc:    "xml query: conflicting keys (xml query and ignore_older)",
		},
		{
			In: winEventLogConfig{
				ConfigCommon: ConfigCommon{
					ID:       "test",
					XMLQuery: customXMLQuery,
				},
				SimpleQuery: query{Level: "error"},
			},
			WantErr: true,
			Desc:    "xml query: conflicting keys (xml query and level)",
		},
		{
			In: winEventLogConfig{
				ConfigCommon: ConfigCommon{
					ID:       "test",
					XMLQuery: customXMLQuery,
				},
				SimpleQuery: query{EventID: "1000"},
			},
			WantErr: true,
			Desc:    "xml query: conflicting keys (xml query and event_id)",
		},
		{
			In: winEventLogConfig{
				ConfigCommon: ConfigCommon{
					ID:       "test",
					XMLQuery: customXMLQuery,
				},
				SimpleQuery: query{Provider: []string{providerName}},
			},
			WantErr: true,
			Desc:    "xml query: conflicting keys (xml query and provider)",
		},
		{
			In: winEventLogConfig{
				ConfigCommon: ConfigCommon{},
			},
			WantErr: true,
			Desc:    "missing name",
		},
	}

	for _, tc := range tests {
		gotErr := tc.In.Validate()

		if tc.WantErr {
			assert.NotNil(t, gotErr, tc.Desc)
		} else {
			assert.Nil(t, gotErr, "%q got unexpected err: %v", tc.Desc, gotErr)
		}
	}
}

func TestWindowsEventLogAPI(t *testing.T) {
	testWindowsEventLog(t, winEventLogAPIName, false)
}

func TestWindowsEventLogAPIRaw(t *testing.T) {
	// for the raw api using include xml behave differently than not
	// so we must test both settings
	testWindowsEventLog(t, winEventLogRawAPIName, true)
	testWindowsEventLog(t, winEventLogRawAPIName, false)
}

func testWindowsEventLog(t *testing.T, api string, includeXML bool) {
	writer, teardown := createLog(t)
	defer teardown()

	setLogSize(t, providerName, gigabyte)

	// Publish large test messages.
	const messageSize = 256 // Originally 31800, such a large value resulted in an empty eventlog under Win10.
	const totalEvents = 1000
	for i := 0; i < totalEvents; i++ {
		safeWriteEvent(t, writer, uint32(i%1000)+1, strconv.Itoa(i)+" "+randomSentence(messageSize))
	}

	openLog := func(t testing.TB, config map[string]interface{}) EventLog {
		return openLog(t, api, nil, config)
	}

	t.Run("has_message", func(t *testing.T) {
		log := openLog(t, map[string]interface{}{"name": providerName, "batch_read_size": 1, "include_xml": includeXML})
		defer log.Close()

		for i := 0; i < 10; i++ {
			records, err := log.Read()
			require.NotEmpty(t, records)
			require.NoError(t, err)

			r := records[0]
			require.NotEmpty(t, r.Message, "message field is empty: errors:%v\nrecord:%#v", r.Event.RenderErr, r)
		}
	})

	// Test reading from an event log using a custom XML query.
	t.Run("custom_xml_query", func(t *testing.T) {
		cfg := map[string]interface{}{
			"id":          "custom-xml-query",
			"xml_query":   customXMLQuery,
			"include_xml": includeXML,
		}

		log := openLog(t, cfg)
		defer log.Close()

		var eventCount int

		for eventCount < totalEvents {
			records, err := log.Read()
			if err != nil {
				t.Fatal("read error", err)
			}
			if len(records) == 0 {
				t.Fatal("read returned 0 records")
			}

			t.Logf("Read() returned %d events.", len(records))
			eventCount += len(records)
		}

		assert.Equal(t, totalEvents, eventCount)
	})

	t.Run("batch_read_size_config", func(t *testing.T) {
		const batchReadSize = 2

		log := openLog(t, map[string]interface{}{"name": providerName, "batch_read_size": batchReadSize, "include_xml": includeXML})
		defer log.Close()

		records, err := log.Read()
		if err != nil {
			t.Fatal(err)
		}

		assert.Len(t, records, batchReadSize)
	})

	// Test reading from an event log using a large batch_read_size parameter.
	// When combined with large messages this causes EvtNext to fail with
	// RPC_S_INVALID_BOUND error. The reader should recover from the error.
	t.Run("large_batch_read", func(t *testing.T) {
		log := openLog(t, map[string]interface{}{"name": providerName, "batch_read_size": 1024, "include_xml": includeXML})
		defer log.Close()

		var eventCount int

		for eventCount < totalEvents {
			records, err := log.Read()
			if err != nil {
				t.Fatal("read error", err)
			}
			if len(records) == 0 {
				t.Fatal("read returned 0 records")
			}

			t.Logf("Read() returned %d events.", len(records))
			eventCount += len(records)
		}

		assert.Equal(t, totalEvents, eventCount)
	})

	// Test reading .evtx file without any query filters
	t.Run("evtx_file", func(t *testing.T) {
		path, err := filepath.Abs("../sys/wineventlog/testdata/sysmon-9.01.evtx")
		if err != nil {
			t.Fatal(err)
		}

		log := openLog(t, map[string]interface{}{
			"name":           path,
			"no_more_events": "stop",
			"include_xml":    includeXML,
		})
		defer log.Close()

		records, err := log.Read()

		// This implementation returns the EOF on the next call.
		if err == nil && api == winEventLogAPIName {
			_, err = log.Read()
		}

		if assert.Error(t, err, "no_more_events=stop requires io.EOF to be returned") {
			assert.Equal(t, io.EOF, err)
		}

		assert.Len(t, records, 32)
	})

	// Test reading .evtx file with event_id filter
	t.Run("evtx_file_with_query", func(t *testing.T) {
		path, err := filepath.Abs("../sys/wineventlog/testdata/sysmon-9.01.evtx")
		if err != nil {
			t.Fatal(err)
		}

		log := openLog(t, map[string]interface{}{
			"name":           path,
			"no_more_events": "stop",
			"event_id":       "3, 5",
			"include_xml":    includeXML,
		})
		defer log.Close()

		records, err := log.Read()

		// This implementation returns the EOF on the next call.
		if err == nil && api == winEventLogAPIName {
			_, err = log.Read()
		}

		if assert.Error(t, err, "no_more_events=stop requires io.EOF to be returned") {
			assert.Equal(t, io.EOF, err)
		}

		assert.Len(t, records, 21)
	})
}

// TestReadKeepsReducedBatchSize checks that the wineventlog reader keeps the
// batch size that it reduced after an RPC_S_INVALID_BOUND error. Later reads
// must start at the reduced size and must not get the error again.
func TestReadKeepsReducedBatchSize(t *testing.T) {
	writer, teardown := createLog(t)
	defer teardown()

	const totalEvents = 6
	for i := range totalEvents {
		safeWriteEvent(t, writer, uint32(i)+1, "event "+strconv.Itoa(i))
	}

	log := openLog(t, winEventLogAPIName, nil, map[string]any{
		"name":            providerName,
		"batch_read_size": 10,
	})
	defer log.Close()

	l, ok := log.(*winEventLog)
	require.True(t, ok, "the wineventlog API must give a *winEventLog")

	// Mock the error because current Windows versions do not return it.
	// A batch size of more than 3 fails, so 10 is reduced to 5 and then to 2.
	var boundErrors int
	l.evtHandles = func(subscription wineventlog.EvtHandle, maxHandles int) ([]wineventlog.EvtHandle, error) {
		if maxHandles > 3 {
			boundErrors++
			return nil, wineventlog.RPC_S_INVALID_BOUND
		}
		return wineventlog.EventHandles(subscription, maxHandles)
	}

	var recordIDs []uint64
	for len(recordIDs) < totalEvents {
		records, err := log.Read()
		require.NoError(t, err, "read must recover from RPC_S_INVALID_BOUND")
		require.NotEmpty(t, records, "read must return records")
		assert.LessOrEqual(t, len(records), 2, "a read must not return more than the reduced batch size")
		for _, r := range records {
			recordIDs = append(recordIDs, r.RecordID)
		}
	}

	assert.Equal(t, 2, l.maxRead, "the reader must keep the reduced batch size")
	assert.Equal(t, 2, boundErrors, "only the first read must get RPC_S_INVALID_BOUND")
	assert.Len(t, recordIDs, totalEvents, "each event must be read one time")
	for i := 1; i < len(recordIDs); i++ {
		assert.Greater(t, recordIDs[i], recordIDs[i-1], "record IDs must increase, with no event read two times")
	}
}

// TestReadKeepsReducedBatchSizeAfterEmptyRead checks that the wineventlog
// reader keeps the reduced batch size when the read after the recovery from
// an RPC_S_INVALID_BOUND error finds no events.
func TestReadKeepsReducedBatchSizeAfterEmptyRead(t *testing.T) {
	_, teardown := createLog(t)
	defer teardown()

	log := openLog(t, winEventLogAPIName, nil, map[string]any{
		"name":            providerName,
		"batch_read_size": 10,
	})
	defer log.Close()

	l, ok := log.(*winEventLog)
	require.True(t, ok, "the wineventlog API must give a *winEventLog")

	// The configured size fails. Each smaller size finds no events.
	var boundErrors int
	l.evtHandles = func(_ wineventlog.EvtHandle, maxHandles int) ([]wineventlog.EvtHandle, error) {
		if maxHandles > 5 {
			boundErrors++
			return nil, wineventlog.RPC_S_INVALID_BOUND
		}
		return nil, wineventlog.ERROR_NO_MORE_ITEMS
	}

	for range 3 {
		records, err := log.Read()
		require.NoError(t, err, "an empty read must not be an error")
		require.Empty(t, records, "the mock gives no events")
	}

	assert.Equal(t, 5, l.maxRead, "the reader must keep the reduced batch size after an empty read")
	assert.Equal(t, 1, boundErrors, "only the first read must get RPC_S_INVALID_BOUND")
}

func TestWindows2025IgnoresFilters(t *testing.T) {
	os, err := windows.OperatingSystem()
	if err != nil {
		t.Fatalf("failed to get operating system info: %v", err)
	}
	t.Logf("running tests on %s", os.Name)

	path, err := filepath.Abs("../sys/wineventlog/testdata/sysmon-9.01.evtx")
	if err != nil {
		t.Fatal(err)
	}

	for _, api := range []string{winEventLogAPIName, winEventLogRawAPIName} {
		log := openLog(t, api, nil, map[string]interface{}{
			"name":           path,
			"no_more_events": "stop",
			"event_id":       "3, 5",
			"include_xml":    false,
			"forwarded":      true,
		})

		records, err := log.Read()

		// This implementation returns the EOF on the next call.
		if err == nil && api == winEventLogAPIName {
			_, err = log.Read()
		}

		if assert.Error(t, err, "no_more_events=stop requires io.EOF to be returned") {
			assert.Equal(t, io.EOF, err)
		}

		if !strings.Contains(os.Name, "2025") {
			assert.Len(t, records, 21)
		} else {
			// we get all events on 2025
			// because the event log is not filtered by event id
			assert.Len(t, records, 32)
		}
		log.Close()
	}
}

// TestStaleBookmarkRecoveryIsLogged checks that the wineventlog-raw reader
// logs a warning when the bookmarked record is not in the channel, and that it
// then reads from the oldest record.
func TestStaleBookmarkRecoveryIsLogged(t *testing.T) {
	writer, teardown := createLog(t)
	defer teardown()
	safeWriteEvent(t, writer, 1, "backlog")

	// A bookmark for a record that does not exist triggers recovery, which
	// subscribes from the oldest record.
	stale := checkpoint.EventLogState{
		Bookmark:     "<BookmarkList><Bookmark Channel='" + providerName + "' RecordId='1000' IsCurrent='true'/></BookmarkList>",
		RecordNumber: 1000,
	}

	cfg, err := conf.NewConfigFrom(map[string]any{
		"name":           providerName,
		"no_more_events": "stop",
	})
	require.NoError(t, err, "the config must be valid")
	log, err := newWinEventLogRaw(cfg)
	require.NoError(t, err, "creating the reader must succeed")
	l, ok := log.(*winEventLogRaw)
	require.True(t, ok, "the test needs the winEventLogRaw implementation")

	// newWinEventLogRaw takes no logger, so the logger of the reader is
	// replaced before Open.
	logger, logs := logptest.NewTestingLoggerWithObserver(t, "")
	l.log = logger
	require.NoError(t, log.Open(stale, monitoring.NewRegistry()), "open with a stale bookmark must succeed")
	defer log.Close()

	warnings := logs.FilterMessageSnippet("Bookmarked event not found").All()
	require.Len(t, warnings, 1, "recovery must log one warning")
	assert.Equal(t, zapcore.WarnLevel, warnings[0].Level, "recovery must be logged at warn level")
	assert.Equal(t, uint64(1000), warnings[0].ContextMap()["last_record_id"], "the warning must have the record ID of the stale checkpoint")

	records, err := log.Read()
	assert.ErrorIs(t, err, io.EOF, "read should drain the channel")
	assert.Len(t, records, 1, "the backlog must be read from the oldest record")
}

// TestResetKeepsReducedBatchSize checks that the batch size of the iterator is
// given to the next iterator after Reset. The reduction of the size after
// RPC_S_INVALID_BOUND is tested in the wineventlog package. On this branch
// only the wineventlog-raw reader uses the iterator.
func TestResetKeepsReducedBatchSize(t *testing.T) {
	writer, teardown := createLog(t)
	defer teardown()
	safeWriteEvent(t, writer, 1, "event")

	log := openLog(t, winEventLogRawAPIName, nil, map[string]any{"name": providerName, "batch_read_size": 10})
	defer log.Close()
	l, ok := log.(*winEventLogRaw)
	require.True(t, ok, "the test needs the winEventLogRaw implementation")

	// Replace the iterator with one that has a smaller batch size, as it has
	// after a recovery from RPC_S_INVALID_BOUND.
	require.NoError(t, l.iterator.Close(), "closing the first iterator must succeed")
	var err error
	l.iterator, err = wineventlog.NewEventIterator(
		wineventlog.WithSubscriptionFactory(func() (wineventlog.EvtHandle, error) {
			return l.open(l.lastRead)
		}),
		wineventlog.WithBatchSize(2))
	require.NoError(t, err, "creating the iterator with a smaller batch size must succeed")

	require.NoError(t, l.Reset(), "reset must succeed")
	assert.Equal(t, 2, l.batchSize, "Reset must keep the batch size of the iterator")

	require.NoError(t, l.Open(l.lastRead, nil), "reopen must succeed")
	assert.Equal(t, 2, l.iterator.BatchSize(), "the iterator after Reset must start at the kept batch size")
}

// ---- Utility Functions -----

// createLog creates a new event log and returns a handle for writing events
// to the log.
func createLog(t testing.TB, messageFiles ...string) (log *eventlog.Log, tearDown func()) {
	const name = providerName
	const source = sourceName

	messageFile := eventCreateMsgFile
	if len(messageFiles) > 0 {
		messageFile = strings.Join(messageFiles, ";")
	}

	existed, err := install(name, source, messageFile, eventlog.Error|eventlog.Warning|eventlog.Info)
	if err != nil {
		t.Fatal(err)
	}

	if existed {
		wineventlog.EvtClearLog(wineventlog.NilHandle, name, "") //nolint:errcheck // This is just a resource release.
	}

	log, err = eventlog.Open(source)
	//nolint:errcheck // This is just a resource release.
	if err != nil {
		removeSource(name, source)
		removeProvider(name)
		t.Fatal(err)
	}

	//nolint:errcheck // This is just a resource release.
	tearDown = func() {
		log.Close()
		wineventlog.EvtClearLog(wineventlog.NilHandle, name, "")
		removeSource(name, source)
		removeProvider(name)
	}

	return log, tearDown
}

func safeWriteEvent(t testing.TB, log *eventlog.Log, eid uint32, msg string) {
	deadline := time.Now().Add(time.Second * 10)
	for {
		err := log.Info(eid, msg)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Failed to write event to event log", err)
			return
		}
	}
}

// setLogSize set the maximum number of bytes that an event log can hold.
func setLogSize(t testing.TB, provider string, sizeBytes int) {
	output, err := exec.Command("wevtutil.exe", "sl", "/ms:"+strconv.Itoa(sizeBytes), provider).CombinedOutput() //nolint:gosec // No possibility of command injection.
	if err != nil {
		t.Fatal("Failed to set log size", err, string(output))
	}
}

func openLog(t testing.TB, api string, state *checkpoint.EventLogState, config map[string]interface{}) EventLog {
	cfg, err := conf.NewConfigFrom(config)
	if err != nil {
		t.Fatal(err)
	}

	var log EventLog
	switch api {
	case winEventLogAPIName:
		log, err = newWinEventLog(cfg)
	case winEventLogRawAPIName:
		log, err = newWinEventLogRaw(cfg)
	default:
		t.Fatalf("Unknown API name: '%s'", api)
	}
	if err != nil {
		t.Fatal(err)
	}

	var eventLogState checkpoint.EventLogState
	if state != nil {
		eventLogState = *state
	}

	if err = log.Open(eventLogState, monitoring.NewRegistry()); err != nil {
		log.Close()
		t.Fatal(err)
	}

	return log
}

const Application = "Application"

const eventLogKeyName = `SYSTEM\CurrentControlSet\Services\EventLog`

// removeSource deletes all registry elements installed for an event logging source.
func removeSource(provider, src string) error {
	providerKeyName := fmt.Sprintf("%s\\%s", eventLogKeyName, provider)
	pk, err := registry.OpenKey(registry.LOCAL_MACHINE, providerKeyName, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer pk.Close()
	return registry.DeleteKey(pk, src)
}

// removeProvider deletes all registry elements installed for an event logging provider.
// Only use this method if you have installed a custom provider.
func removeProvider(provider string) error {
	// Protect against removing Application.
	if provider == Application {
		return fmt.Errorf("%s cannot be removed. Only custom providers can be removed.", provider)
	}

	eventLogKey, err := registry.OpenKey(registry.LOCAL_MACHINE, eventLogKeyName, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer eventLogKey.Close()
	return registry.DeleteKey(eventLogKey, provider)
}

func install(provider, src, msgFile string, eventsSupported uint32) (bool, error) {
	eventLogKey, err := registry.OpenKey(registry.LOCAL_MACHINE, eventLogKeyName, registry.CREATE_SUB_KEY)
	if err != nil {
		return false, err
	}
	defer eventLogKey.Close()

	pk, _, err := registry.CreateKey(eventLogKey, provider, registry.SET_VALUE)
	if err != nil {
		return false, err
	}
	defer pk.Close()

	sk, alreadyExist, err := registry.CreateKey(pk, src, registry.SET_VALUE)
	if err != nil {
		return false, err
	}
	defer sk.Close()
	if alreadyExist {
		return true, nil
	}

	err = sk.SetDWordValue("CustomSource", 1)
	if err != nil {
		return false, err
	}
	err = sk.SetExpandStringValue("EventMessageFile", msgFile)
	if err != nil {
		return false, err
	}
	err = sk.SetDWordValue("TypesSupported", eventsSupported)
	if err != nil {
		return false, err
	}
	return false, nil
}
