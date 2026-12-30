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

package queue

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestScheduledACKsStopRace adds callbacks from several goroutines while the
// "ACK goroutine" runs them and then stops. Every callback that Add accepted
// must run exactly once, by the time Stop returns, and no other may run.
func TestScheduledACKsStopRace(t *testing.T) {
	for range 100 {
		s := NewScheduledACKs()
		var accepted, ran atomic.Int64
		cb := func(n int) {
			assert.Zero(t, n, "a scheduled callback must get a count of 0")
			ran.Add(1)
		}

		var adders sync.WaitGroup
		for range 4 {
			adders.Go(func() {
				for range 100 {
					if s.Add(cb) {
						accepted.Add(1)
					}
				}
			})
		}
		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			// Run a few times, then stop while the adders are still adding.
			for range 10 {
				select {
				case <-s.Wake():
					s.Run()
				default:
					runtime.Gosched()
				}
			}
			s.Stop()
		}()
		adders.Wait()
		<-loopDone

		assert.Equal(t, accepted.Load(), ran.Load(), "every accepted callback must run exactly once")
		assert.False(t, s.Add(cb), "Add must return false after Stop")
		assert.Equal(t, accepted.Load(), ran.Load(), "a refused callback must not run")
	}
}
