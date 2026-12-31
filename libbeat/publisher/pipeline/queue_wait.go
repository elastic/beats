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

package pipeline

import (
	"time"

	"github.com/elastic/beats/v7/pkg/logp"
)

// defaultForceCloseGracePeriod is how long shutdown waits for a queue to finish
// after force-closing it. A force-close drops queued events right away, but the
// queue still waits for an ACK callback that is already running. Without this
// limit, a callback that never returns would block shutdown forever.
const defaultForceCloseGracePeriod = 5 * time.Second

// waitForForceClosedQueue waits for a force-closed queue's Done channel to
// close, but for no longer than gracePeriod. If the time runs out it logs a
// warning and returns, leaving the stuck callback behind. That callback, and
// any callbacks queued after it, may still run after shutdown has moved on.
func waitForForceClosedQueue(logger *logp.Logger, queueDone <-chan struct{}, gracePeriod time.Duration) {
	timer := time.NewTimer(gracePeriod)
	defer timer.Stop()

	select {
	case <-queueDone:
	case <-timer.C:
		logger.Warnf("Continue shutdown: the queue was still running an ACK callback %v after it was force-closed. "+
			"Some events may be sent again after restart.", gracePeriod)
	}
}
