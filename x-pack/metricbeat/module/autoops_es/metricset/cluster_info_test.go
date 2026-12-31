// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

//go:build !integration

package metricset

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/elastic/beats/v7/metricbeat/module/elasticsearch"
	"github.com/elastic/beats/v7/pkg/logp"
	"github.com/elastic/beats/v7/pkg/logp/logptest"
	libversion "github.com/elastic/beats/v7/pkg/version"
	"github.com/elastic/beats/v7/x-pack/metricbeat/module/autoops_es/utils"
)

const unsupportedEsVersion = "7.16.3"

// maxNewGoroutines is how many goroutines the leak tests tolerate after their calls. It leaves room
// for the HTTP client and test server, and is far below one goroutine per call.
const maxNewGoroutines = 10

// requireNoGoroutineLeak fails when the number of goroutines stays more than maxNewGoroutines above
// the number before. It counts every goroutine, whatever it runs, so it does not depend on how a
// leak is written.
func requireNoGoroutineLeak(t *testing.T, before int, msg string) {
	t.Helper()

	require.Eventually(t, func() bool {
		return runtime.NumGoroutine()-before <= maxNewGoroutines
	}, 5*time.Second, 50*time.Millisecond, "%s: %d goroutines before, %d after", msg, before, runtime.NumGoroutine())
}

// fatalError is what a fatalErrorHandler received.
type fatalError struct {
	err  error
	code int
}

// captureFatalErrors replaces the handler that stops the agent with one that records what it was
// asked to handle, and lets the next test stop the agent again when this one ends.
func captureFatalErrors(t *testing.T) <-chan fatalError {
	t.Helper()

	captured := make(chan fatalError, 100)
	original := fatalErrorHandler

	fatalErrorHandler = func(_ *logp.Logger, err error, errorCode int) {
		captured <- fatalError{err: err, code: errorCode}
	}

	t.Cleanup(func() {
		fatalErrorHandler = original
		stopAgentOnce = sync.Once{}
	})

	return captured
}

// requireFatalError waits for the handler that stops the agent to be called.
func requireFatalError(t *testing.T, captured <-chan fatalError) fatalError {
	t.Helper()

	select {
	case fatal := <-captured:
		return fatal
	case <-time.After(5 * time.Second):
		t.Fatal("the agent was not stopped")
		return fatalError{}
	}
}

// requireNoFatalError fails when the handler that stops the agent is called. The handler runs in
// its own goroutine, so a call can arrive after the code under test has returned: wait for it.
func requireNoFatalError(t *testing.T, captured <-chan fatalError, msg string) {
	t.Helper()

	require.Never(t, func() bool { return len(captured) > 0 }, 200*time.Millisecond, 10*time.Millisecond, msg)
}

// elasticsearchMetricSet returns the elasticsearch.MetricSet behind the test metricset.
func elasticsearchMetricSet(t *testing.T, data FetcherData[testObjectType]) *elasticsearch.MetricSet {
	t.Helper()

	autoOpsMetricSet, ok := data.MetricSet.(*AutoOpsMetricSet[testObjectType])
	require.True(t, ok, "unexpected metricset type %T", data.MetricSet)

	return autoOpsMetricSet.MetricSet
}

// setupUnsupportedVersionServer ignores the cluster info from the test files and reports a version
// older than MinimumEsVersion.
func setupUnsupportedVersionServer(t *testing.T, _ []byte, data []byte, _ string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.RequestURI {
		case "/":
			_, _ = w.Write([]byte(`{"cluster_name":"my-cluster","cluster_uuid":"GZbSUUMQQI-A7UcGS6vCMa","version":{"number":"` + unsupportedEsVersion + `"}}`))
		case PATH:
			_, _ = w.Write(data)
		default:
			t.Errorf("Unrecognized request %v", r.RequestURI)
		}
	}))
}

// GetInfo runs on every Fetch of every metricset, so anything it leaves behind grows without bound.
// It used to start a goroutine on each call that waited for a version mismatch that never came.
func TestGetInfoDoesNotLeakGoroutines(t *testing.T) {
	const calls = 100

	RunTestsForMetricSetWithGlobFiles(t, "./_meta/test/success.*.json", setupSuccessfulServer, useTestMetricSet, func(t *testing.T, data FetcherData[testObjectType]) {
		m := elasticsearchMetricSet(t, data)
		before := runtime.NumGoroutine()

		for range calls {
			info, err := GetInfo(m)

			require.NoError(t, err, "the cluster info must be fetched")
			assert.Equal(t, data.ClusterInfo.ClusterID, info.ClusterID, "the cluster info must be the one the server returned")
		}

		requireNoGoroutineLeak(t, before, "GetInfo must not leave goroutines behind when the version is supported")
	})
}

// The same through Fetch, which is what the scheduler calls on every period.
func TestFetchDoesNotLeakGoroutines(t *testing.T) {
	const calls = 100

	RunTestsForMetricSetWithGlobFiles(t, "./_meta/test/success.*.json", setupSuccessfulServer, useTestMetricSet, func(t *testing.T, data FetcherData[testObjectType]) {
		before := runtime.NumGoroutine()

		for range calls {
			assert.NoError(t, data.MetricSet.Fetch(data.Reporter), "the fetch must succeed")
		}

		assert.Len(t, data.Reporter.GetEvents(), 2*calls, "each fetch must report its two events")
		requireNoGoroutineLeak(t, before, "Fetch must not leave goroutines behind when the version is supported")
	})
}

func TestCheckEsVersionSupported(t *testing.T) {
	captured := captureFatalErrors(t)
	logger := logptest.NewTestingLogger(t, "")

	for _, v := range []string{MinimumEsVersion, "7.17.29", "8.19.0", "9.5.5", "10.0.0"} {
		assert.NoError(t, checkEsVersion(logger, libversion.MustNew(v)), "version %s is supported", v)
	}

	requireNoFatalError(t, captured, "a supported version must not stop the agent")
}

func TestCheckEsVersionUnsupported(t *testing.T) {
	captured := captureFatalErrors(t)
	logger := logptest.NewTestingLogger(t, "")

	err := checkEsVersion(logger, libversion.MustNew(unsupportedEsVersion))

	var mismatch *utils.VersionMismatchError
	require.ErrorAs(t, err, &mismatch, "an unsupported version must be reported as a version mismatch")
	assert.Equal(t, MinimumEsVersion, mismatch.ExpectedVersion, "the error must name the minimum version")
	assert.Equal(t, unsupportedEsVersion, mismatch.ActualVersion, "the error must name the version found")

	fatal := requireFatalError(t, captured)
	assert.Same(t, mismatch, fatal.err, "the agent must be stopped with the version mismatch")
	assert.Equal(t, CLUSTER_INFO_INITIAL_ERROR, fatal.code, "a version mismatch must exit with the initial error code")

	// a second check still fails, but the agent is already stopping
	assert.Error(t, checkEsVersion(logger, libversion.MustNew(unsupportedEsVersion)), "the version must still be reported as unsupported")
	requireNoFatalError(t, captured, "the agent must be stopped only once")
}

// Metricsets are fetched concurrently, and each of them checks the version.
func TestCheckEsVersionUnsupportedConcurrently(t *testing.T) {
	const metricsets = 50

	captured := captureFatalErrors(t)
	logger := logptest.NewTestingLogger(t, "")

	var wg sync.WaitGroup

	for range metricsets {
		wg.Go(func() {
			assert.Error(t, checkEsVersion(logger, libversion.MustNew(unsupportedEsVersion)), "the version must not be supported")
		})
	}

	wg.Wait()

	requireFatalError(t, captured)
	requireNoFatalError(t, captured, "the agent must be stopped only once")
}

func TestGetInfoStopsTheAgentOnUnsupportedVersion(t *testing.T) {
	RunTestsForMetricSetWithGlobFiles(t, "./_meta/test/success.9.2.0.json", setupUnsupportedVersionServer, useTestMetricSet, func(t *testing.T, data FetcherData[testObjectType]) {
		captured := captureFatalErrors(t)
		m := elasticsearchMetricSet(t, data)

		info, err := GetInfo(m)

		var mismatch *utils.VersionMismatchError
		require.ErrorAs(t, err, &mismatch, "an unsupported version must be reported as a version mismatch")
		assert.Nil(t, info, "no cluster info must be returned for an unsupported version")
		assert.Equal(t, unsupportedEsVersion, mismatch.ActualVersion, "the error must name the version found")

		fatal := requireFatalError(t, captured)
		assert.Same(t, mismatch, fatal.err, "the agent must be stopped with the version mismatch")
		assert.Equal(t, CLUSTER_INFO_INITIAL_ERROR, fatal.code, "a version mismatch must exit with the initial error code")

		// while the agent is stopping, fetches keep failing but do not stop it again
		info, err = GetInfo(m)

		assert.ErrorAs(t, err, &mismatch, "the version must still be reported as unsupported")
		assert.Nil(t, info, "no cluster info must be returned while the agent is stopping")
		requireNoFatalError(t, captured, "the agent must be stopped only once")
	})
}

// A version mismatch and a terminal HTTP error are found by different code paths, and both can
// happen while the agent is stopping. Only the first one stops it, and decides the exit code.
func TestFatalErrorsFromDifferentPathsStopTheAgentOnce(t *testing.T) {
	unauthorized := &utils.HTTPResponse{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized", Err: errors.New("unauthorized")}

	versionMismatch := func(m *elasticsearch.MetricSet) {
		_ = checkEsVersion(m.Logger(), libversion.MustNew(unsupportedEsVersion))
	}
	httpError := func(m *elasticsearch.MetricSet) {
		handleClusterInfoError(m, unauthorized, nil)
	}

	testCases := []struct {
		name         string
		first        func(m *elasticsearch.MetricSet)
		second       func(m *elasticsearch.MetricSet)
		expectedCode int
	}{
		{name: "version mismatch first", first: versionMismatch, second: httpError, expectedCode: CLUSTER_INFO_INITIAL_ERROR},
		{name: "http error first", first: httpError, second: versionMismatch, expectedCode: CLUSTER_INFO_RUNTIME_ERROR},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			RunTestsForMetricSetWithGlobFiles(t, "./_meta/test/success.9.2.0.json", setupSuccessfulServer, useTestMetricSet, func(t *testing.T, data FetcherData[testObjectType]) {
				captured := captureFatalErrors(t)
				m := elasticsearchMetricSet(t, data)

				testCase.first(m)

				fatal := requireFatalError(t, captured)
				assert.Equal(t, testCase.expectedCode, fatal.code, "the first fatal error must decide the exit code")

				testCase.second(m)

				requireNoFatalError(t, captured, "the agent must be stopped only once")
			})
		})
	}
}

// Errors the agent can recover from must not stop it.
func TestHandleClusterInfoErrorIgnoresRecoverableErrors(t *testing.T) {
	RunTestsForMetricSetWithGlobFiles(t, "./_meta/test/success.9.2.0.json", setupSuccessfulServer, useTestMetricSet, func(t *testing.T, data FetcherData[testObjectType]) {
		captured := captureFatalErrors(t)
		m := elasticsearchMetricSet(t, data)

		handleClusterInfoError(m, &utils.HTTPResponse{StatusCode: http.StatusServiceUnavailable, Status: "503 Service Unavailable", Err: errors.New("unavailable")}, nil)
		handleClusterInfoError(m, errors.New("connection refused"), nil)

		requireNoFatalError(t, captured, "a recoverable error must not stop the agent")
	})
}
