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

package http

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/elastic/beats/v7/heartbeat/reason"
	"github.com/elastic/beats/v7/libbeat/mime"
	"github.com/elastic/beats/v7/pkg/mapstr"
)

const (
	// minBufferBytes is the lower bound on how much of the body content we actually read. In order to do
	// do mime type detection of the response body, we always need a small read buffer.
	minBufferBodyBytes = 128
)

func processBody(resp *http.Response, config responseConfig, validator multiValidator) (mapstr.M, string, reason.Reason) {
	// Determine how much of the body to actually buffer in memory
	var bufferBodyBytes int
	if validator.wantsBody() {
		bufferBodyBytes = config.CheckBodyMaxBytes
	}

	if (config.IncludeBody == "always" || config.IncludeBody == "on_error") && config.IncludeBodyMaxBytes > bufferBodyBytes {
		// If the user has asked for bodies to be recorded we only need to buffer that much
		bufferBodyBytes = config.IncludeBodyMaxBytes
	}

	validationBodyBytes := bufferBodyBytes
	if bufferBodyBytes < minBufferBodyBytes {
		bufferBodyBytes = minBufferBodyBytes
	}

	respBody, bodyLenBytes, bodyHash, respErr := readBody(resp, bufferBodyBytes)
	// If we encounter an error while reading the body just fail early
	if respErr != nil {
		return nil, "", reason.IOFailed(fmt.Errorf("failed reading HTTP response body: %w", respErr))
	}

	// Run any validations
	validationBody := respBody
	if validator.wantsBody() && config.CheckBodyMaxBytes > 0 {
		// MIME detection may need more bytes than the configured validation limit.
		validationBody = respBody[:min(len(respBody), validationBodyBytes)]
	}
	errReason := validator.validate(resp, validationBody)

	bodyFields := mapstr.M{
		"hash":  bodyHash,
		"bytes": bodyLenBytes,
	}
	if config.IncludeBody == "always" ||
		(config.IncludeBody == "on_error" && errReason != nil) {

		// Do not store more bytes than the config specifies. We may
		// have read extra bytes for the validators
		sampleNumBytes := min(config.IncludeBodyMaxBytes, min(bodyLenBytes, len(respBody)))

		bodyFields["content"] = respBody[0:sampleNumBytes]
	}

	return bodyFields, mime.Detect(respBody), errReason
}

// readBody reads the first sampleSize bytes from the httpResponse,
// then closes the body (which closes the connection). It doesn't return any errors
// but does log them. During an error case the return values will be (nil, -1).
// The maxBytes params controls how many bytes will be returned in a string, not how many will be read.
// We always read the full response here since we want to time downloading the full thing.
// This may return a nil body if the response is not valid UTF-8
func readBody(resp *http.Response, maxSampleBytes int) (bodySample string, bodySize int, hashStr string, err error) {
	defer resp.Body.Close()

	respSize, bodySample, hash, err := readPrefixAndHash(resp.Body, maxSampleBytes)

	return bodySample, respSize, hash, err
}

// copyBufSize is the buffer size io.Copy uses when it is not given one. The
// standard library does not export that default (io.copyBuffer hardcodes
// 32 * 1024), so it is repeated here to keep the same read granularity as
// before pooling. io.Copy only shrinks its buffer when the source is a
// *io.LimitedReader itself; here the first copy reads from an io.TeeReader
// wrapping one, so it always allocated the full size.
const copyBufSize = 32 * 1024

// copyBufPool holds the buffers readPrefixAndHash copies the body with.
var copyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, copyBufSize)
		return &buf
	},
}

func readPrefixAndHash(body io.ReadCloser, maxPrefixSize int) (respSize int, prefix string, hashStr string, err error) {
	hash := sha256.New()

	var prefixBuf strings.Builder

	bufp, _ := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufp)

	n, err := io.CopyBuffer(&prefixBuf, io.TeeReader(io.LimitReader(body, int64(maxPrefixSize)), hash), *bufp)
	if err == nil {
		// finish streaming into hash if the body has not been fully consumed yet
		var m int64
		m, err = io.CopyBuffer(hash, body, *bufp)
		n += m
	}

	// The ErrUnexpectedEOF message can be confusing to users, so we clarify it here
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return 0, "", "", fmt.Errorf("connection closed unexpectedly: %w", err)
	}

	// Note that io.EOF is distinct from io.ErrUnexpectedEOF
	if errors.Is(err, io.EOF) {
		return 0, "", "", err
	}

	return int(n), prefixBuf.String(), hex.EncodeToString(hash.Sum(nil)), nil
}
