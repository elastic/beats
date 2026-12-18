# Terraform setup for AWS S3 Input Integration Tests

These are the integration tests that run against real AWS resources. They are
tagged `aws`, and CI runs them only for pull requests labelled `aws`.

Most of the input's integration tests need no AWS account: they run against the
[AWS Emulator](https://docs.aws.amazon.com/emulator/latest/userguide/what-is-service.html)
in Docker, with the other integration tests (`mage goIntegTest`), on every
x-pack/filebeat build. To run only the aws-s3 input's integration tests, run
`mage goAWSS3IntegTest` in `x-pack/filebeat`; add `TEST_TAGS=aws` to include
the tests against real AWS. See `emulator_integration_test.go`.

This directory contains a Terraform module that creates the AWS resources needed
for executing the integration tests for the `aws-s3` Filebeat input. It creates
an S3 bucket and SQS queue and configures S3 `ObjectCreated:*` notifications to
be delivered to SQS. It also creates a second S3 bucket, SNS topic, SQS queue and configures S3 `ObjectCreated:*` notifications to be delivered to SNS and also creates a subscription for this SNS topic to SQS queue to automatically place messages sent to SNS topic in SQS queue.

## Cloud AWS environment

It outputs configuration information that is consumed by the tests to
`outputs.yml`. The AWS resources are randomly named to prevent name collisions
between multiple users.

### Usage

You must have the appropriate AWS environment variables for authentication set
before running Terraform or the integration tests. The AWS key must be
authorized to create and destroy S3 buckets and SQS queues.

1. Execute terraform in this directory to create the resources. This will also
write the `outputs.yml`. You can use `export TF_VAR_aws_region=NNNNN` in order
to match the AWS region of the profile you are using.

    `terraform apply`


2. (Optional) View the output configuration.

   ```yaml
   "aws_region": "us-east-1"
   "bucket_name": "filebeat-s3-integtest-8iok1h"
   "queue_url": "https://sqs.us-east-1.amazonaws.com/144492464627/filebeat-s3-integtest-8iok1h"
   ```

4. Execute the integration test.

    ```
    cd x-pack/filebeat/input/awss3
    go test -tags aws,integration -run 'Test(V2)?InputRun.+' -v .
    ```

5. Cleanup AWS resources. Execute terraform to remove the SQS queue and delete
the S3 bucket and its contents.

    `terraform destroy`
