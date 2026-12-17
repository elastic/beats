// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package metricset

import (
	s "github.com/elastic/beats/v7/libbeat/common/schema"
)

// Row is one point: its metric, the values of the attributes of the metric, and
// the conversion of the value. The key of the conversion is the key of the value
// in the result of the schema. A conversion that is Required makes the key core.
type Row struct {
	Spec  *PointSpec
	Attrs []string
	Conv  s.Conv
}

// Points applies the rows to the decoded body of an endpoint and returns one
// point for each row, in the order of the rows. A core key that is missing, or a
// value that cannot be read, makes the payload incomplete: there are no points, and
// the disposition and reason say so.
func Points(data map[string]any, rows []Row) ([]Point, Disposition, Reason) {
	sch := make(s.Schema, len(rows))
	for _, row := range rows {
		sch[row.Conv.Key] = row.Conv
	}
	values, err := sch.Apply(data, s.FailOnRequired)
	if err != nil {
		return nil, DispositionIncompletePayload, ApplyReason(err)
	}

	pts := make([]Point, len(rows))
	for i, row := range rows {
		// A key that is not core and is missing is reported as zero.
		value, _ := values[row.Conv.Key].(float64)
		pts[i] = Point{Spec: row.Spec, Attrs: row.Attrs, Value: value}
	}
	return pts, "", ""
}
