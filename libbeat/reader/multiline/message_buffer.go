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

package multiline

import (
	"time"

	"github.com/elastic/beats/v7/libbeat/reader"
)

type messageBuffer struct {
	maxBytes       int // bytes stored in content
	maxLines       int
	separator      []byte
	skipNewline    bool
	last           []byte
	numLines       int
	processedLines int
	truncated      int
	err            error // last seen error
	message        reader.Message
	privates       []any

	// lastActivity is when a line was last added to the buffer. It is the base
	// for the multiline timeout of sources that never block (ErrWouldBlock),
	// where a deadline cannot be enforced inside a blocking read.
	lastActivity time.Time
}

func newMessageBuffer(maxBytes, maxLines int, separator []byte, skipNewline bool) *messageBuffer {
	return &messageBuffer{
		maxBytes:    maxBytes,
		maxLines:    maxLines,
		separator:   separator,
		skipNewline: skipNewline,
		message:     reader.Message{},
		err:         nil,
	}
}

func (b *messageBuffer) startNewMessage(msg reader.Message) {
	b.clear()
	b.load(msg)
}

// load loads the reader with the given message. It is recommended to either
// run clear or finalize before.
func (b *messageBuffer) load(m reader.Message) {
	b.addLine(m)
	// Timestamp of first message is taken as overall timestamp
	b.message.Ts = m.Ts
	b.message.AddFields(m.Fields)
}

// clearBuffer resets the reader buffer variables
func (b *messageBuffer) clear() {
	b.message = reader.Message{}
	b.last = nil
	b.numLines = 0
	b.processedLines = 0
	b.truncated = 0
	b.err = nil
	b.privates = nil
	b.lastActivity = time.Time{}
}

// addLine adds the read content to the message
// The content is only added if maxBytes and maxLines is not exceed. In case one of the
// two is exceeded, addLine keeps processing but does not add it to the content.
func (b *messageBuffer) addLine(m reader.Message) {
	if m.Bytes <= 0 {
		return
	}

	b.lastActivity = time.Now()

	sz := len(b.message.Content)
	addSeparator := len(b.message.Content) > 0 && len(b.separator) > 0 && !b.skipNewline
	if addSeparator {
		sz += len(b.separator)
	}

	space := b.maxBytes - sz

	maxBytesReached := (b.maxBytes <= 0 || space > 0)
	maxLinesReached := (b.maxLines <= 0 || b.numLines < b.maxLines)

	if maxBytesReached && maxLinesReached {
		if space < 0 || space > len(m.Content) {
			space = len(m.Content)
		}

		tmp := b.message.Content
		if addSeparator {
			tmp = append(tmp, b.separator...)
		}
		b.message.Content = append(tmp, m.Content[:space]...)
		b.numLines++

		// add number of truncated bytes to fields
		diff := len(m.Content) - space
		if diff > 0 {
			b.truncated += diff
		}
	} else {
		// increase the number of skipped bytes, if cannot add
		b.truncated += len(m.Content)

	}
	b.processedLines++

	b.last = m.Content
	b.message.Bytes += m.Bytes
	b.message.Offset += m.Offset
	b.message.AddFields(m.Fields)
	if m.Private != nil {
		b.privates = append(b.privates, m.Private)
	}
}

// finalize writes the existing content into the returned message and resets all reader variables.
func (b *messageBuffer) finalize() reader.Message {
	if b.truncated > 0 {
		b.message.AddFlagsWithKey("log.flags", "truncated") //nolint:errcheck // It is safe to ignore the error.
	}

	if b.numLines > 1 {
		b.message.AddFlagsWithKey("log.flags", "multiline") //nolint:errcheck // It is safe to ignore the error.
	}

	if len(b.privates) > 0 {
		// Preserve the message.Private if multiline contains a single source message
		if b.processedLines == 1 {
			b.message.Private = b.privates[0]
		} else {
			b.message.Private = append([]any(nil), b.privates...)
		}
	}

	// Copy message from existing content
	msg := b.message

	b.clear()
	return msg
}

func (b *messageBuffer) setErr(err error) {
	b.err = err
}

func (b *messageBuffer) isEmpty() bool {
	return b.numLines == 0
}

func (b *messageBuffer) isEmptyMessage() bool {
	return b.message.Bytes == 0
}

// hasPending reports whether the buffer holds at least one line that was read
// from the source but not yet returned, including lines dropped by the
// max_bytes/max_lines limits.
func (b *messageBuffer) hasPending() bool {
	return !b.isEmptyMessage()
}

// idleDeadline returns the time at which the buffered lines expire after the
// given timeout without new lines. A non-positive timeout never expires and
// yields the zero time.
func (b *messageBuffer) idleDeadline(timeout time.Duration) time.Time {
	if timeout <= 0 {
		return time.Time{}
	}
	return b.lastActivity.Add(timeout)
}
