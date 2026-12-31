// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	"os"
	"sync"
	"time"

	"github.com/elastic/beats/v7/pkg/logp"
)

// fatalErrorDelay gives the agent time to log the error and send the error event before it exits.
const fatalErrorDelay = 5 * time.Second

// stopAgentOnce makes sure the agent is stopped only once, by the first fatal error from any metricset.
var stopAgentOnce sync.Once

// fatalErrorHandler stops the agent. It is a variable so that tests can replace it.
var fatalErrorHandler = stopAgent

// requestAgentStop stops the agent in the background, so the fetch that found the error can return
// and send its error event. Only the first call has an effect, and its error code is the exit code.
//
// Call it only once there is an error to handle: it must not leave anything behind on a healthy fetch.
func requestAgentStop(logger *logp.Logger, err error, errorCode int) {
	stopAgentOnce.Do(func() { go fatalErrorHandler(logger, err, errorCode) })
}

// stopAgent logs an error the agent cannot recover from and exits with the given code. It blocks
// until the process exits.
func stopAgent(logger *logp.Logger, err error, errorCode int) {
	logger.Error(err)
	time.Sleep(fatalErrorDelay)
	os.Exit(errorCode)
}
