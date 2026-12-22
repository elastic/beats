// Copyright Elasticsearch B.V. and/or licensed to Elasticsearch B.V. under one
// or more contributor license agreements. Licensed under the Elastic License;
// you may not use this file except in compliance with the Elastic License.

// The aws-s3 input's integration tests run against the AWS Emulator in Docker
// (see the awsemulator package), and need no AWS account or credentials. They
// run with the other integration tests (mage goIntegTest); to run only the
// aws-s3 input's:
//
//	cd x-pack/filebeat
//	go test -tags integration ./input/awss3/
//
// The tests against real AWS resources skip unless the Terraform module in
// _meta/terraform has been applied; see _meta/terraform/README.md.

//go:build integration

package awss3

import (
	"os"
	"testing"

	"github.com/elastic/beats/v7/x-pack/filebeat/input/awss3/awsemulator"
)

const emulatorRegion = awsemulator.Region

type (
	awsEmulator            = awsemulator.Emulator
	emulatorBucketAndQueue = awsemulator.BucketAndQueue
)

func TestMain(m *testing.M) {
	code := m.Run()
	awsemulator.StopShared()
	os.Exit(code)
}

// emulatorForTest returns the emulator of the run, and starts it on the
// first call.
func emulatorForTest(t *testing.T) *awsEmulator {
	t.Helper()
	return awsemulator.ForTest(t)
}
