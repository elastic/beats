// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awscloudwatch

import (
	"errors"
	"fmt"
	"time"

	"github.com/elastic/beats/v7/filebeat/harvester"
	awscommon "github.com/elastic/beats/v7/x-pack/libbeat/common/aws"
)

const (
	beginning = "beginning"
	end       = "end"
	lastSync  = "lastSync"
)

type config struct {
	harvester.ForwarderConfig          `config:",inline"`
	LogGroupARN                        string              `config:"log_group_arn"`
	LogGroupName                       string              `config:"log_group_name"`
	LogGroupNamePrefix                 string              `config:"log_group_name_prefix"`
	IncludeLinkedAccountsForPrefixMode bool                `config:"include_linked_accounts_for_prefix_mode"`
	RegionName                         string              `config:"region_name"`
	LogStreams                         []*string           `config:"log_streams"`
	LogStreamPrefix                    string              `config:"log_stream_prefix"`
	StartPosition                      string              `config:"start_position" default:"beginning"`
	ScanFrequency                      time.Duration       `config:"scan_frequency" validate:"min=0,nonzero"`
	APITimeout                         time.Duration       `config:"api_timeout" validate:"min=0,nonzero"`
	APISleep                           time.Duration       `config:"api_sleep" validate:"min=0,nonzero"`
	Latency                            time.Duration       `config:"latency"`
	NumberOfWorkers                    int                 `config:"number_of_workers"`
	AWSConfig                          awscommon.ConfigAWS `config:",inline"`
}

func defaultConfig() config {
	return config{
		ForwarderConfig: harvester.ForwarderConfig{
			Type: "aws-cloudwatch",
		},
		StartPosition:   beginning,
		ScanFrequency:   60 * time.Second,
		APITimeout:      120 * time.Second,
		APISleep:        200 * time.Millisecond, // FilterLogEvents has a limit of 5 transactions per second (TPS)/account/Region: 1s / 5 = 200 ms
		NumberOfWorkers: 1,
	}
}

func (c *config) Validate() error {
	switch c.StartPosition {
	case beginning, end, lastSync:
	default:
		if _, err := parseStartTimestamp(c.StartPosition); err != nil {
			return err
		}
	}

	if c.LogGroupARN == "" && c.LogGroupName == "" && c.LogGroupNamePrefix == "" {
		return errors.New("log_group_arn, log_group_name and log_group_name_prefix config parameter " +
			"cannot all be empty")
	}

	if c.LogGroupName != "" && c.LogGroupNamePrefix != "" {
		return errors.New("log_group_name and log_group_name_prefix cannot be given at the same time")
	}

	if (c.LogGroupName != "" || c.LogGroupNamePrefix != "") && c.RegionName == "" {
		return errors.New("region_name is required when log_group_name or log_group_name_prefix " +
			"config parameter is given")
	}
	return nil
}

func parseStartTimestamp(position string) (time.Time, error) {
	start, err := time.Parse(time.RFC3339, position)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid start_position %q: expected %q, %q, %q, or an RFC 3339 timestamp: %w",
			position, beginning, end, lastSync, err)
	}
	if start.Before(time.Unix(0, 0)) {
		return time.Time{}, fmt.Errorf("invalid start_position %q: timestamp must be at or after the Unix epoch", position)
	}

	// CloudWatch uses inclusive millisecond bounds. Round up so an event
	// before a sub-millisecond start timestamp is excluded.
	millisecond := start.Truncate(time.Millisecond)
	if start.After(millisecond) {
		start = millisecond.Add(time.Millisecond)
	}
	return start.UTC(), nil
}
