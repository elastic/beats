// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	"os"
	"time"

	"github.com/elastic/beats/v7/pkg/logp"
)

// fatalErrorDelay gives the agent time to log the error and send the error event before it exits.
const fatalErrorDelay = 5 * time.Second

// stopAgent logs an error the agent cannot recover from and exits with the given code.
//
// It blocks until the process exits, so call it in its own goroutine, and only once there is an
// error to handle: the fetch that found the error has to return for its error event to be sent.
func stopAgent(logger *logp.Logger, err error, errorCode int) {
	logger.Error(err)
	time.Sleep(fatalErrorDelay)
	os.Exit(errorCode)
}
