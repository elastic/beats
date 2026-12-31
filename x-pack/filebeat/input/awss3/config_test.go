// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

package awss3

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/dustin/go-humanize"
	"github.com/stretchr/testify/assert"

	"github.com/elastic/beats/v7/libbeat/common/match"
	"github.com/elastic/beats/v7/libbeat/reader/parser"
	"github.com/elastic/beats/v7/libbeat/reader/readfile"
	conf "github.com/elastic/beats/v7/pkg/config"
	"github.com/elastic/beats/v7/pkg/mapstr"
)

func TestConfig(t *testing.T) {
	const queueURL = "https://example.com"
	const s3Bucket = "arn:aws:s3:::aBucket"
	const s3AccessPoint = "arn:aws:s3:us-east-2:123456789:accesspoint/test-accesspoint"
	const nonAWSS3Bucket = "minio-bucket"
	makeConfig := func(quequeURL, s3Bucket string, s3AccessPoint string, nonAWSS3Bucket string) config {
		// Have a separate copy of defaults in the test to make it clear when
		// anyone changes the defaults.
		parserConf := parser.Config{}
		require.NoError(t, parserConf.Unpack(conf.MustNewConfigFrom("")))
		return config{
			QueueURL:                    quequeURL,
			BucketARN:                   s3Bucket,
			AccessPointARN:              s3AccessPoint,
			NonAWSBucketName:            nonAWSS3Bucket,
			APITimeout:                  120 * time.Second,
			VisibilityTimeout:           300 * time.Second,
			SQSMaxReceiveCount:          5,
			SQSWaitTime:                 20 * time.Second,
			SQSGraceTime:                20 * time.Second,
			BucketListInterval:          120 * time.Second,
			BucketListPrefix:            "",
			LexicographicalLookbackKeys: 100,
			PathStyle:                   false,
			NumberOfWorkers:             5,
			ReaderConfig: readerConfig{
				BufferSize:     16 * humanize.KiByte,
				MaxBytes:       10 * humanize.MiByte,
				LineTerminator: readfile.AutoLineTerminator,
				Parsers:        parserConf,
			},
		}
	}

	testCases := []struct {
		name           string
		queueURL       string
		s3Bucket       string
		s3AccessPoint  string
		nonAWSS3Bucket string
		config         mapstr.M
		expectedErr    string
		expectedCfg    func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config
	}{
		{
			name:           "input with defaults for queueURL",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url": queueURL,
			},
			expectedErr: "",
			expectedCfg: makeConfig,
		},
		{
			name:           "input with defaults for s3Bucket",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"bucket_arn":        s3Bucket,
				"number_of_workers": 5,
			},
			expectedErr: "",
			expectedCfg: func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config {
				c := makeConfig("", s3Bucket, "", "")
				c.NumberOfWorkers = 5
				return c
			},
		},
		{
			name:           "input with file_selectors",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url": queueURL,
				"file_selectors": []mapstr.M{
					{
						"regex": "/CloudTrail/",
					},
				},
			},
			expectedErr: "",
			expectedCfg: func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config {
				c := makeConfig(queueURL, "", "", "")
				regex := match.MustCompile("/CloudTrail/")
				c.FileSelectors = []fileSelectorConfig{
					{
						Regex:        &regex,
						ReaderConfig: c.ReaderConfig,
					},
				}
				return c
			},
		},
		{
			name:           "non-AWS_endpoint_with_explicit_region",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url": queueURL,
				"region":    "region",
				"endpoint":  "ep",
			},
			expectedErr: "",
			expectedCfg: func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config {
				c := makeConfig(queueURL, "", "", "")
				c.RegionName = "region"
				c.AWSConfig.Endpoint = "ep"
				return c
			},
		},
		{
			name:           "explicit_AWS_endpoint_with_explicit_region",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url": "https://sqs.us-east-1.amazonaws.com/627959692251/test-s3-logs",
				"region":    "region",
				"endpoint":  "amazonaws.com",
			},
			expectedErr: "",
			expectedCfg: func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config {
				c := makeConfig(queueURL, "", "", "")
				c.QueueURL = "https://sqs.us-east-1.amazonaws.com/627959692251/test-s3-logs"
				c.AWSConfig.Endpoint = "amazonaws.com"
				c.RegionName = "region"
				return c
			},
		},
		{
			name:           "inferred_AWS_endpoint_with_explicit_region",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url": "https://sqs.us-east-1.amazonaws.com/627959692251/test-s3-logs",
				"region":    "region",
			},
			expectedErr: "",
			expectedCfg: func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config {
				c := makeConfig(queueURL, "", "", "")
				c.QueueURL = "https://sqs.us-east-1.amazonaws.com/627959692251/test-s3-logs"
				c.RegionName = "region"
				return c
			},
		},
		{
			name:           "localstack_with_region_name",
			queueURL:       "http://localhost:4566/000000000000/sample-queue",
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url": "http://localhost:4566/000000000000/sample-queue",
				"region":    "myregion",
			},
			expectedErr: "",
			expectedCfg: func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config {
				c := makeConfig(queueURL, "", "", "")
				c.RegionName = "myregion"
				return c
			},
		},
		{
			name:           "error on no queueURL, s3Bucket, s3AccessPoint, and nonAWSS3Bucket",
			queueURL:       "",
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url":           "",
				"bucket_arn":          "",
				"access_point_arn":    "",
				"non_aws_bucket_name": "",
			},
			expectedErr: "neither queue_url, bucket_arn, access_point_arn, nor non_aws_bucket_name were provided",
			expectedCfg: nil,
		},
		{
			name:           "error on both queueURL and s3Bucket",
			queueURL:       queueURL,
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url":  queueURL,
				"bucket_arn": s3Bucket,
			},
			expectedErr: "queue_url <https://example.com>, bucket_arn <arn:aws:s3:::aBucket>, access_point_arn <>, non_aws_bucket_name <> cannot be set at the same time",
			expectedCfg: nil,
		},
		{
			name:           "error on both queueURL and NonAWSS3Bucket",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"queue_url":           queueURL,
				"non_aws_bucket_name": nonAWSS3Bucket,
			},
			expectedErr: "queue_url <https://example.com>, bucket_arn <>, access_point_arn <>, non_aws_bucket_name <minio-bucket> cannot be set at the same time",
			expectedCfg: nil,
		},
		{
			name:           "error on both s3Bucket and NonAWSS3Bucket",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"bucket_arn":          s3Bucket,
				"non_aws_bucket_name": nonAWSS3Bucket,
			},
			expectedErr: "queue_url <>, bucket_arn <arn:aws:s3:::aBucket>, access_point_arn <>, non_aws_bucket_name <minio-bucket> cannot be set at the same time",
			expectedCfg: nil,
		},
		{
			name:           "error on queueURL, s3Bucket, and NonAWSS3Bucket",
			queueURL:       queueURL,
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"queue_url":           queueURL,
				"bucket_arn":          s3Bucket,
				"non_aws_bucket_name": nonAWSS3Bucket,
			},
			expectedErr: "queue_url <https://example.com>, bucket_arn <arn:aws:s3:::aBucket>, access_point_arn <>, non_aws_bucket_name <minio-bucket> cannot be set at the same time",
			expectedCfg: nil,
		},
		{
			name:           "error on both s3Bucket and s3AccessPoint",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  s3AccessPoint,
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"bucket_arn":       s3Bucket,
				"access_point_arn": s3AccessPoint,
			},
			expectedErr: "queue_url <>, bucket_arn <arn:aws:s3:::aBucket>, access_point_arn <arn:aws:s3:us-east-2:123456789:accesspoint/test-accesspoint>, non_aws_bucket_name <> cannot be set at the same time",
			expectedCfg: nil,
		},
		{
			name:           "error on api_timeout == 0",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url":   queueURL,
				"api_timeout": "0",
			},
			expectedErr: "api_timeout <0s> must be greater than the sqs.wait_time <20s>",
			expectedCfg: nil,
		},
		{
			name:           "error on visibility_timeout == 0",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url":          queueURL,
				"visibility_timeout": "0",
			},
			expectedErr: "visibility_timeout <0s> must be greater than 0 and less than or equal to 12h",
			expectedCfg: nil,
		},
		{
			name:           "error on visibility_timeout > 12h",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url":          queueURL,
				"visibility_timeout": "12h1ns",
			},
			expectedErr: "visibility_timeout <12h0m0.000000001s> must be greater than 0 and less than or equal to 12h",
			expectedCfg: nil,
		},
		{
			name:           "error on bucket_list_interval == 0",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"bucket_arn":           s3Bucket,
				"bucket_list_interval": "0",
			},
			expectedErr: "bucket_list_interval <0s> must be greater than 0",
			expectedCfg: nil,
		},
		{
			name:           "error on number_of_workers == 0",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"bucket_arn":        s3Bucket,
				"number_of_workers": "0",
			},
			expectedErr: "number_of_workers <0> must be greater than 0",
			expectedCfg: nil,
		},
		{
			name:           "error on buffer_size == 0 ",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url":   queueURL,
				"buffer_size": "0",
			},
			expectedErr: "buffer_size <0> must be greater than 0",
			expectedCfg: nil,
		},
		{
			name:           "error on max_bytes == 0 ",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url": queueURL,
				"max_bytes": "0",
			},
			expectedErr: "max_bytes <0> must be greater than 0",
			expectedCfg: nil,
		},
		{
			name:           "error on expand_event_list_from_field and content_type != application/json ",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url":                    queueURL,
				"expand_event_list_from_field": "Records",
				"content_type":                 "text/plain",
			},
			expectedErr: "content_type must be `application/json` when expand_event_list_from_field is used",
			expectedCfg: nil,
		},
		{
			name:           "error on expand_event_list_from_field and content_type != application/json ",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"bucket_arn":                   s3Bucket,
				"expand_event_list_from_field": "Records",
				"content_type":                 "text/plain",
			},
			expectedErr: "content_type must be `application/json` when expand_event_list_from_field is used",
			expectedCfg: nil,
		},
		{
			name:           "input for non-AWS S3 Bucket without region specified",
			queueURL:       "",
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"non_aws_bucket_name": nonAWSS3Bucket,
				"number_of_workers":   5,
			},
			expectedErr: "region or default_region must be configured when using non_aws_bucket_name",
			expectedCfg: nil,
		},
		{
			name:           "input for non-AWS S3 Bucket with region specified",
			queueURL:       "",
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"non_aws_bucket_name": nonAWSS3Bucket,
				"region":              "region",
				"number_of_workers":   5,
			},
			expectedErr: "",
			expectedCfg: func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config {
				c := makeConfig("", "", "", nonAWSS3Bucket)
				c.NumberOfWorkers = 5
				c.RegionName = "region"
				return c
			},
		},
		{
			name:           "input for non-AWS S3 Bucket with default_region specified",
			queueURL:       "",
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"non_aws_bucket_name": nonAWSS3Bucket,
				"default_region":      "auto",
				"number_of_workers":   5,
			},
			expectedErr: "",
			expectedCfg: func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config {
				c := makeConfig("", "", "", nonAWSS3Bucket)
				c.NumberOfWorkers = 5
				c.AWSConfig.DefaultRegion = "auto"
				return c
			},
		},
		{
			name:           "error on FIPS with non-AWS S3 Bucket",
			queueURL:       "",
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"non_aws_bucket_name": nonAWSS3Bucket,
				"number_of_workers":   5,
				"fips_enabled":        true,
			},
			expectedErr: "fips_enabled cannot be used with a non-AWS S3 bucket",
			expectedCfg: nil,
		},
		{
			name:           "error on path_style with AWS native S3 Bucket",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"bucket_arn":        s3Bucket,
				"number_of_workers": 5,
				"path_style":        true,
			},
			expectedErr: "path_style can only be used when polling non-AWS S3 services",
			expectedCfg: nil,
		},
		{
			name:           "error on provider with AWS native S3 Bucket",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"bucket_arn":        s3Bucket,
				"number_of_workers": 5,
				"provider":          "asdf",
			},
			expectedErr: "provider can only be overridden when polling non-AWS S3 services",
			expectedCfg: nil,
		},
		{
			name:           "error on provider with AWS SQS Queue",
			queueURL:       queueURL,
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"queue_url":         queueURL,
				"number_of_workers": 5,
				"provider":          "asdf",
			},
			expectedErr: "provider can only be overridden when polling non-AWS S3 services",
			expectedCfg: nil,
		},
		{
			name:           "backup_to_bucket with AWS",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"bucket_arn":              s3Bucket,
				"backup_to_bucket_arn":    "arn:aws:s3:::bBucket",
				"backup_to_bucket_prefix": "backup",
				"number_of_workers":       5,
			},
			expectedErr: "",
			expectedCfg: func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config {
				c := makeConfig("", s3Bucket, "", "")
				c.BackupConfig.BackupToBucketArn = "arn:aws:s3:::bBucket"
				c.BackupConfig.BackupToBucketPrefix = "backup"
				c.NumberOfWorkers = 5
				return c
			},
		},
		{
			name:           "backup_to_bucket with non-AWS",
			queueURL:       "",
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"non_aws_bucket_name":           nonAWSS3Bucket,
				"region":                        "region",
				"non_aws_backup_to_bucket_name": "bBucket",
				"backup_to_bucket_prefix":       "backup",
				"number_of_workers":             5,
			},
			expectedErr: "",
			expectedCfg: func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config {
				c := makeConfig("", "", "", nonAWSS3Bucket)
				c.NonAWSBucketName = nonAWSS3Bucket
				c.BackupConfig.NonAWSBackupToBucketName = "bBucket"
				c.BackupConfig.BackupToBucketPrefix = "backup"
				c.NumberOfWorkers = 5
				c.RegionName = "region"
				return c
			},
		},
		{
			name:           "error with non-AWS backup and AWS source",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"bucket_arn":                    s3Bucket,
				"non_aws_backup_to_bucket_name": "bBucket",
				"number_of_workers":             5,
			},
			expectedErr: "backup to non-AWS bucket can only be used for non-AWS sources",
			expectedCfg: nil,
		},
		{
			name:           "error with AWS backup and non-AWS source",
			queueURL:       "",
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"non_aws_bucket_name":  nonAWSS3Bucket,
				"backup_to_bucket_arn": "arn:aws:s3:::bBucket",
				"number_of_workers":    5,
			},
			expectedErr: "backup to AWS bucket can only be used for AWS sources",
			expectedCfg: nil,
		},
		{
			name:           "error with same bucket backup and empty backup prefix",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"bucket_arn":           s3Bucket,
				"backup_to_bucket_arn": s3Bucket,
				"number_of_workers":    5,
			},
			expectedErr: "backup_to_bucket_prefix is a required property when source and backup bucket are the same",
			expectedCfg: nil,
		},
		{
			name:           "error with same bucket backup (non-AWS) and empty backup prefix",
			queueURL:       "",
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"non_aws_bucket_name":           nonAWSS3Bucket,
				"non_aws_backup_to_bucket_name": nonAWSS3Bucket,
				"number_of_workers":             5,
			},
			expectedErr: "backup_to_bucket_prefix is a required property when source and backup bucket are the same",
			expectedCfg: nil,
		},
		{
			name:           "error with same bucket backup and backup prefix equal to list prefix",
			queueURL:       "",
			s3Bucket:       s3Bucket,
			s3AccessPoint:  "",
			nonAWSS3Bucket: "",
			config: mapstr.M{
				"bucket_arn":              s3Bucket,
				"backup_to_bucket_arn":    s3Bucket,
				"number_of_workers":       5,
				"backup_to_bucket_prefix": "processed_",
				"bucket_list_prefix":      "processed_",
			},
			expectedErr: "backup_to_bucket_prefix cannot be the same as bucket_list_prefix, this will create an infinite loop",
			expectedCfg: nil,
		},
		{
			name:           "error with same bucket backup (non-AWS) and backup prefix equal to list prefix",
			queueURL:       "",
			s3Bucket:       "",
			s3AccessPoint:  "",
			nonAWSS3Bucket: nonAWSS3Bucket,
			config: mapstr.M{
				"non_aws_bucket_name":           nonAWSS3Bucket,
				"non_aws_backup_to_bucket_name": nonAWSS3Bucket,
				"number_of_workers":             5,
				"backup_to_bucket_prefix":       "processed_",
				"bucket_list_prefix":            "processed_",
			},
			expectedErr: "backup_to_bucket_prefix cannot be the same as bucket_list_prefix, this will create an infinite loop",
			expectedCfg: nil,
		},
		{
			name:     "validate ignore_older and start_timestamp configurations",
			s3Bucket: s3Bucket,
			config: mapstr.M{
				"bucket_arn":      s3Bucket,
				"ignore_older":    "24h",
				"start_timestamp": "2024-11-20T20:00:00Z",
			},
			expectedCfg: func(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket string) config {
				c := makeConfig(queueURL, s3Bucket, s3AccessPoint, nonAWSS3Bucket)
				c.IgnoreOlder = 24 * time.Hour
				c.StartTimestamp = "2024-11-20T20:00:00Z"
				return c
			},
		},
		{
			name:     "ignore_older only accepts valid duration - unit valid with ParseDuration",
			s3Bucket: s3Bucket,
			config: mapstr.M{
				"bucket_arn":   s3Bucket,
				"ignore_older": "24D",
			},
			expectedErr: "time: unknown unit \"D\" in duration \"24D\" accessing 'ignore_older'",
		},
		{
			name:     "start_timestamp accepts a valid timestamp of format - YYYY-MM-DDTHH:MM:SSZ",
			s3Bucket: s3Bucket,
			config: mapstr.M{
				"bucket_arn":      s3Bucket,
				"start_timestamp": "2024-11-20 20:20:00",
			},
			expectedErr: "invalid input for start_timestamp: parsing time \"2024-11-20 20:20:00\" as \"2006-01-02T15:04:05Z07:00\": cannot parse \" 20:20:00\" as \"T\" accessing config",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			in := conf.MustNewConfigFrom(tc.config)

			c := defaultConfig()
			if err := in.Unpack(&c); err != nil {
				if tc.expectedErr != "" {
					assert.Contains(t, err.Error(), tc.expectedErr)
					return
				}
				t.Fatal(err)
			}

			if tc.expectedCfg == nil {
				t.Fatal("missing expected config in test case")
			}
			assert.Equal(t, tc.expectedCfg(tc.queueURL, tc.s3Bucket, tc.s3AccessPoint, tc.nonAWSS3Bucket), c)
		})
	}
}

// TestIsValidAccessPointARN tests the isValidAccessPointARN function
func TestIsValidAccessPointARN(t *testing.T) {
	testCases := []struct {
		name     string
		arn      string
		expected bool
	}{
		{
			name:     "Valid Access Point ARN",
			arn:      "arn:aws:s3:us-east-1:123456789:accesspoint/my-access-point",
			expected: true,
		},
		{
			name:     "Valid Access Point ARN with another region",
			arn:      "arn:aws:s3:us-west-2:123456789:accesspoint/my-access-point",
			expected: true,
		},
		{
			name:     "Invalid ARN with missing parts",
			arn:      "arn:aws:s3:123456789:accesspoint",
			expected: false,
		},
		{
			name:     "Invalid ARN without accesspoint keyword",
			arn:      "arn:aws:s3:us-east-1:123456789:bucket/my-bucket",
			expected: false,
		},
		{
			name:     "Invalid ARN with wrong format",
			arn:      "arn:aws:s3:us-east-1:123456789:my-access-point",
			expected: false,
		},
		{
			name:     "Empty ARN",
			arn:      "",
			expected: false,
		},
		{
			name:     "ARN with extra parts but valid access point format",
			arn:      "arn:aws:s3:us-east-1:123456789:accesspoint/my-access-point/extra",
			expected: true,
		},
		{
			name:     "ARN with empty name",
			arn:      "arn:aws:s3:us-east-1:123456789:accesspoint/",
			expected: false,
		},
	}

	// Run test cases
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := isValidAccessPointARN(tc.arn)
			if result != tc.expected {
				t.Errorf("expected %v, got %v for ARN: %s", tc.expected, result, tc.arn)
			}
		})
	}
}

func TestS3ConfigModifierHostnameImmutable(t *testing.T) {
	const endpoint = "https://obs.example.com"

	testCases := []struct {
		name             string
		config           config
		pathStyle        bool
		wantImmutable    bool
		wantUsePathStyle bool
	}{
		{
			// Non-AWS S3-compatible storage with the default path_style: false
			// must keep the hostname mutable so the SDK can use virtual-hosted
			// addressing.
			name:             "non-AWS bucket keeps hostname mutable",
			config:           config{NonAWSBucketName: "my-non-aws-bucket", RegionName: "us-east-1"},
			pathStyle:        false,
			wantImmutable:    false,
			wantUsePathStyle: false,
		},
		{
			// Non-AWS bucket with path_style: true still ends up path-style,
			// but the decision is delegated to UsePathStyle rather than forced
			// via HostnameImmutable.
			name:             "non-AWS bucket with path_style true",
			config:           config{NonAWSBucketName: "my-non-aws-bucket", RegionName: "us-east-1"},
			pathStyle:        true,
			wantImmutable:    false,
			wantUsePathStyle: true,
		},
		{
			name:             "AWS bucket ARN keeps hostname immutable",
			config:           config{BucketARN: "arn:aws:s3:::my-bucket"},
			pathStyle:        false,
			wantImmutable:    true,
			wantUsePathStyle: false,
		},
		{
			name:             "access point ARN keeps hostname immutable",
			config:           config{AccessPointARN: "arn:aws:s3:us-east-1:123456789012:accesspoint/my-ap"},
			pathStyle:        false,
			wantImmutable:    true,
			wantUsePathStyle: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.config
			c.AWSConfig.Endpoint = endpoint
			c.PathStyle = tc.pathStyle

			var o s3.Options
			c.s3ConfigModifier(&o)

			//nolint:staticcheck // s3ConfigModifier uses the deprecated EndpointResolver; test it as configured
			require.NotNil(t, o.EndpointResolver, "endpoint resolver should be set when endpoint is configured")
			//nolint:staticcheck // s3ConfigModifier uses the deprecated EndpointResolver; test it as configured
			ep, err := o.EndpointResolver.ResolveEndpoint("us-east-1", s3.EndpointResolverOptions{})
			require.NoError(t, err)

			assert.Equal(t, tc.wantImmutable, ep.HostnameImmutable, "HostnameImmutable")
			assert.Equal(t, tc.wantUsePathStyle, o.UsePathStyle, "UsePathStyle")
		})
	}
}

// TestConfigModifierEndpointConcurrent resolves the configured endpoint from
// many goroutines at once, as concurrent requests do. Run with -race, it
// fails if a resolver writes shared state, as the SDK's
// EndpointResolverFromURL does.
func TestConfigModifierEndpointConcurrent(t *testing.T) {
	const endpoint = "https://storage.example.com"
	c := config{BucketARN: "arn:aws:s3:::my-bucket"}
	c.AWSConfig.Endpoint = endpoint

	var s3Opts s3.Options
	c.s3ConfigModifier(&s3Opts)
	var sqsOpts sqs.Options
	c.sqsConfigModifier(&sqsOpts)

	//nolint:staticcheck // the deprecated EndpointResolver interface returns aws.Endpoint
	want := awssdk.Endpoint{URL: endpoint, Source: awssdk.EndpointSourceCustom, SigningRegion: "eu-west-1"}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			//nolint:staticcheck // the modifiers set the deprecated EndpointResolver; test it as configured
			ep, err := s3Opts.EndpointResolver.ResolveEndpoint("eu-west-1", s3.EndpointResolverOptions{})
			assert.NoError(t, err, "resolve the S3 endpoint")
			s3Want := want
			s3Want.HostnameImmutable = true
			assert.Equal(t, s3Want, ep, "S3 endpoint")

			//nolint:staticcheck // the modifiers set the deprecated EndpointResolver; test it as configured
			ep, err = sqsOpts.EndpointResolver.ResolveEndpoint("eu-west-1", sqs.EndpointResolverOptions{})
			assert.NoError(t, err, "resolve the SQS endpoint")
			assert.Equal(t, want, ep, "SQS endpoint")
		})
	}
	wg.Wait()
}

func TestBackupPrefixToExclude(t *testing.T) {
	tests := []struct {
		name string
		cfg  config
		want string
	}{
		{
			name: "no backup configured",
			cfg: config{
				BucketARN:        "arn:aws:s3:::my-bucket",
				BucketListPrefix: "",
			},
			want: "",
		},
		{
			name: "different bucket",
			cfg: config{
				BucketARN:        "arn:aws:s3:::my-bucket",
				BucketListPrefix: "",
				BackupConfig: backupConfig{
					BackupToBucketArn:    "arn:aws:s3:::other-bucket",
					BackupToBucketPrefix: "processed/",
				},
			},
			want: "",
		},
		{
			name: "same bucket, empty list prefix",
			cfg: config{
				BucketARN:        "arn:aws:s3:::my-bucket",
				BucketListPrefix: "",
				BackupConfig: backupConfig{
					BackupToBucketArn:    "arn:aws:s3:::my-bucket",
					BackupToBucketPrefix: "processed/",
				},
			},
			want: "processed/",
		},
		{
			name: "same bucket, backup prefix within list prefix scope",
			cfg: config{
				BucketARN:        "arn:aws:s3:::my-bucket",
				BucketListPrefix: "logs/",
				BackupConfig: backupConfig{
					BackupToBucketArn:    "arn:aws:s3:::my-bucket",
					BackupToBucketPrefix: "logs/processed/",
				},
			},
			want: "logs/processed/logs/",
		},
		{
			name: "same bucket, backup prefix outside list prefix scope",
			cfg: config{
				BucketARN:        "arn:aws:s3:::my-bucket",
				BucketListPrefix: "logs/",
				BackupConfig: backupConfig{
					BackupToBucketArn:    "arn:aws:s3:::my-bucket",
					BackupToBucketPrefix: "archived/",
				},
			},
			want: "",
		},
		{
			name: "same bucket via access point ARN",
			cfg: config{
				AccessPointARN:   "arn:aws:s3:us-east-1:123456789:accesspoint/ap",
				BucketListPrefix: "",
				BackupConfig: backupConfig{
					BackupToBucketArn:    "arn:aws:s3:us-east-1:123456789:accesspoint/ap",
					BackupToBucketPrefix: "done/",
				},
			},
			want: "done/",
		},
		{
			name: "same non-AWS bucket",
			cfg: config{
				NonAWSBucketName: "minio-bucket",
				BucketListPrefix: "",
				BackupConfig: backupConfig{
					NonAWSBackupToBucketName: "minio-bucket",
					BackupToBucketPrefix:     "backup/",
				},
			},
			want: "backup/",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cfg.backupPrefixToExclude()
			assert.Equal(t, tt.want, got, "backupPrefixToExclude() mismatch")
		})
	}
}
