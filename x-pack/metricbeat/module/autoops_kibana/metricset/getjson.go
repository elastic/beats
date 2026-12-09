// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	"context"
	"encoding/json"
	"net/http"
)

// GetJSON requests the path of the host of the metricset and decodes the JSON
// object it answers with. For a Spec.Fetch to call. A failure comes back as the
// disposition and reason to report.
func (m *MetricSet) GetJSON(ctx context.Context, path, rawQuery string) (map[string]any, Disposition, Reason) {
	body, status, err := m.client.Get(ctx, path, rawQuery)
	if err != nil || status != http.StatusOK {
		d, r := Classify(err, status)
		return nil, d, r
	}
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil || data == nil {
		return nil, DispositionObservationUnavailable, ReasonDecodeError
	}
	return data, "", ""
}
