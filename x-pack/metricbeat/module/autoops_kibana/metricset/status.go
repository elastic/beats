// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	"errors"

	s "github.com/elastic/beats/v7/libbeat/common/schema"
)

// Disposition says why a metricset could not report its metrics.
type Disposition string

const (
	DispositionUnsupportedVersion     Disposition = "unsupported_version"
	DispositionUnauthorized           Disposition = "unauthorized"
	DispositionRoleNotApplicable      Disposition = "role_not_applicable"
	DispositionObservationUnavailable Disposition = "observation_unavailable"
	DispositionIncompletePayload      Disposition = "incomplete_payload"
)

// Reason refines a Disposition.
type Reason string

const (
	ReasonHTTP401           Reason = "http_401"
	ReasonHTTP403           Reason = "http_403"
	ReasonHTTP404           Reason = "http_404"
	ReasonHTTP4xx           Reason = "http_4xx"
	ReasonHTTP5xx           Reason = "http_5xx"
	ReasonTimeout           Reason = "timeout"
	ReasonConnectionRefused Reason = "connection_refused"
	ReasonDNS               Reason = "dns"
	ReasonTLS               Reason = "tls"
	ReasonMissingCoreKey    Reason = "missing_core_key"
	ReasonRedactedResponse  Reason = "redacted_response"
	ReasonDecodeError       Reason = "decode_error"
	ReasonResponseTooLarge  Reason = "response_too_large"
	ReasonVersionBelowFloor Reason = "version_below_floor"
	ReasonRoleSetting       Reason = "role_setting"
	ReasonECEComponent      Reason = "ece_component"
	ReasonPanic             Reason = "panic"
)

// ApplyReason returns the reason of a payload that schema.Apply rejected: missing_core_key
// when a core key is missing, decode_error when the keys are there but one holds a value
// the metricset cannot read, such as an unknown status level.
func ApplyReason(err error) Reason {
	var missing *s.KeyNotFoundError
	if errors.As(err, &missing) {
		return ReasonMissingCoreKey
	}
	return ReasonDecodeError
}

var statusSpec = PointSpec{
	Name: "autoops.kibana.collection.status",
	Unit: "1",
	Kind: Gauge,
	AttrKeys: []string{
		"autoops.kibana.collection.metricset",
		"autoops.kibana.collection.disposition",
		"autoops.kibana.collection.reason",
	},
}

// StatusPoint reports that the metricset could not report its metrics, and why.
// It is emitted at every boundary while the fault lasts.
func StatusPoint(metricset string, d Disposition, r Reason) Point {
	return Point{Spec: &statusSpec, Attrs: []string{metricset, string(d), string(r)}, Value: 1}
}
