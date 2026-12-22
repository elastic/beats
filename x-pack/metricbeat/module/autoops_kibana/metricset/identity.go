// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/elastic/beats/v7/pkg/version"
)

const statusPath = "/api/status"

var errNoIdentity = errors.New("response has no uuid or version")

// InstanceInfo identifies one Kibana process and carries the status levels of
// the same response, so a metricset that reports them needs no second request.
type InstanceInfo struct {
	UUID    string
	Name    string
	Version *version.V
	// Levels are the names of the status levels of Kibana as a whole and of its
	// Elasticsearch service. They are empty when the response has none.
	OverallLevel       string
	ElasticsearchLevel string
}

// IdentityError is the failure of the identity request, with the disposition
// and reason to report for it.
type IdentityError struct {
	Disposition Disposition
	Reason      Reason
	Err         error
}

func (e *IdentityError) Error() string { return "kibana identity: " + e.Err.Error() }
func (e *IdentityError) Unwrap() error { return e.Err }

// HostState is shared by the metricsets that poll one host:port. It holds the
// identity of the host for the boundary being emitted.
type HostState struct {
	mu       sync.Mutex
	boundary time.Time
	info     InstanceInfo
	err      error
	known    InstanceInfo // the last identity requested successfully
}

// Identity requests GET /api/status once for each boundary. Callers of the same
// boundary wait for that request and share its result, a failure included. The
// request runs under the context of the caller that makes it.
func (s *HostState) Identity(ctx context.Context, c *Client, boundary time.Time) (InstanceInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !boundary.Equal(s.boundary) {
		s.boundary = boundary
		s.info, s.err = requestIdentity(ctx, c)
		if s.err == nil {
			s.known = s.info
		}
	}
	return s.info, s.err
}

// Resource returns the resource of the payloads of the host. It describes the
// process of the last successful identity request, so a payload that reports
// a failed request still belongs to the series of its process. While no request
// has succeeded, it is the configured host.
func (s *HostState) Resource(host string, role Role) Resource {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.known.UUID == "" {
		return Resource{InstanceID: host, NodeRoles: role.NodeRoles()}
	}
	return Resource{
		InstanceID: s.known.UUID,
		Version:    s.known.Version.String(),
		Name:       s.known.Name,
		NodeRoles:  role.NodeRoles(),
	}
}

func requestIdentity(ctx context.Context, c *Client) (InstanceInfo, error) {
	body, status, err := c.Get(ctx, statusPath, "")
	if err != nil {
		d, r := Classify(err, 0)
		return identityFailure(d, r, err)
	}
	// An unavailable Kibana answers 503 and may still say who it is.
	if status != http.StatusOK && status != http.StatusServiceUnavailable {
		d, r := Classify(nil, status)
		return identityFailure(d, r, fmt.Errorf("GET %s: HTTP %d", statusPath, status))
	}

	info, err := decodeIdentity(body)
	switch {
	case err == nil:
		return info, nil
	case status == http.StatusServiceUnavailable:
		return identityFailure(DispositionObservationUnavailable, ReasonHTTP5xx, err)
	case errors.Is(err, errNoIdentity):
		// Kibana 9.x answers a request without valid credentials with a 200
		// that has no identity, instead of a 401.
		return identityFailure(DispositionUnauthorized, ReasonRedactedResponse, err)
	}
	return identityFailure(DispositionObservationUnavailable, ReasonDecodeError, err)
}

func identityFailure(d Disposition, r Reason, err error) (InstanceInfo, error) {
	return InstanceInfo{}, &IdentityError{Disposition: d, Reason: r, Err: err}
}

func decodeIdentity(body []byte) (InstanceInfo, error) {
	type service struct {
		Level string `json:"level"`
	}
	var doc struct {
		Name    string `json:"name"`
		UUID    string `json:"uuid"`
		Version struct {
			Number string `json:"number"`
		} `json:"version"`
		Status struct {
			Overall service `json:"overall"`
			Core    struct {
				Elasticsearch service `json:"elasticsearch"`
			} `json:"core"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return InstanceInfo{}, err
	}
	if doc.UUID == "" || doc.Version.Number == "" {
		return InstanceInfo{}, errNoIdentity
	}
	v, err := version.New(doc.Version.Number)
	if err != nil {
		return InstanceInfo{}, err
	}
	return InstanceInfo{
		UUID:               doc.UUID,
		Name:               doc.Name,
		Version:            v,
		OverallLevel:       doc.Status.Overall.Level,
		ElasticsearchLevel: doc.Status.Core.Elasticsearch.Level,
	}, nil
}
