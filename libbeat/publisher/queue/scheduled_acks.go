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

import "sync"

// ScheduledACKs helps a queue implement Producer.ScheduleACK. ScheduleACK
// calls Add with the producer's ACK callback. The queue's ACK goroutine waits
// on Wake alongside its other work, calls Run when woken, and calls Stop just
// before it exits.
type ScheduledACKs struct {
	mu      sync.Mutex
	pending []func(int)
	stopped bool
	wake    chan struct{}
}

func NewScheduledACKs() *ScheduledACKs {
	return &ScheduledACKs{wake: make(chan struct{}, 1)}
}

// Add schedules cb to be called with a count of 0. It returns false, and
// doesn't schedule cb, if Stop has been called.
func (s *ScheduledACKs) Add(cb func(int)) bool {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return false
	}
	s.pending = append(s.pending, cb)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default: // a wake-up is already due
	}
	return true
}

// Wake returns a channel that receives a value after Add.
func (s *ScheduledACKs) Wake() <-chan struct{} { return s.wake }

// Run calls the scheduled callbacks. Call it only from the queue's ACK
// goroutine.
func (s *ScheduledACKs) Run() { s.drain(false) }

// Stop calls any callbacks still scheduled, then makes Add return false. Call
// it from the queue's ACK goroutine, after its last ACK callback, as it exits.
func (s *ScheduledACKs) Stop() { s.drain(true) }

func (s *ScheduledACKs) drain(stop bool) {
	for {
		s.mu.Lock()
		cbs := s.pending
		s.pending = nil
		if len(cbs) == 0 && stop {
			// Set in the same critical section that found nothing, so a
			// callback is either run here or refused by Add.
			s.stopped = true
		}
		s.mu.Unlock()
		if len(cbs) == 0 {
			return
		}
		for _, cb := range cbs {
			cb(0)
		}
	}
}
