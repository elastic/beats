# The AWS Emulator, which the aws-s3 input's emulator integration tests run
# against (see emulator_integration_test.go). AWS does not publish it as an
# image. The RPM is pinned by VERSION and its signature is checked against
# AWS's signing key, whose id is pinned below (fingerprint
# 98BCF336A3BE53B734E967C52E5BF49BD940F624). The build fails if the RPM is not
# signed by that key.
#
# VERSION is the package version: 1.0.341-1 is 1.0.341.1 in
# https://downloads.aws.com/aws-emulator/packages/aws-emulator/LTS/versions.json
ARG VERSION=1.0.341-1
ARG TARGETARCH

FROM scratch AS rpm-amd64
ARG VERSION
ADD https://downloads.aws.com/aws-emulator/packages/aws-emulator/LTS/aws-emulator-${VERSION}-x86_64.rpm /aws-emulator.rpm

FROM scratch AS rpm-arm64
ARG VERSION
ADD https://downloads.aws.com/aws-emulator/packages/aws-emulator/LTS/aws-emulator-${VERSION}-aarch64.rpm /aws-emulator.rpm

FROM rpm-${TARGETARCH} AS rpm

FROM scratch AS key
ADD https://downloads.aws.com/keys/gpg/current.asc /current.asc

FROM public.ecr.aws/amazonlinux/amazonlinux:2023-minimal
ARG SIGNING_KEY_ID=2e5bf49bd940f624
RUN --mount=type=bind,from=rpm,source=/aws-emulator.rpm,target=/tmp/aws-emulator.rpm \
    --mount=type=bind,from=key,source=/current.asc,target=/tmp/current.asc \
    rpmkeys --import /tmp/current.asc \
    && rpmkeys --checksig /tmp/aws-emulator.rpm | grep -q 'digests signatures OK' \
    && rpm -qp --qf '%{RSAHEADER:pgpsig}\n' /tmp/aws-emulator.rpm | grep -qi "key id ${SIGNING_KEY_ID}" \
    && rpm -i /tmp/aws-emulator.rpm
EXPOSE 9297
ENTRYPOINT ["aws-emulator", "-b", "0.0.0.0"]
