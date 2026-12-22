# The AWS Emulator, which the aws-s3 input's integration tests run against
# (see integration_helpers_test.go). AWS does not publish it as an
# image. The RPM is pinned by VERSION and its signature is checked against
# AWS's signing key, whose full fingerprint is pinned below. The build fails if
# the downloaded key has another fingerprint, or the RPM is not signed by it.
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
ARG SIGNING_KEY_FINGERPRINT=98BCF336A3BE53B734E967C52E5BF49BD940F624
RUN --mount=type=bind,from=rpm,source=/aws-emulator.rpm,target=/tmp/aws-emulator.rpm \
    --mount=type=bind,from=key,source=/current.asc,target=/tmp/current.asc \
    [ "$(gpg --show-keys --with-colons /tmp/current.asc | awk -F: '$1 == "fpr" { print $10 }')" = "${SIGNING_KEY_FINGERPRINT}" ] \
    && rpmkeys --import /tmp/current.asc \
    && rpmkeys --checksig /tmp/aws-emulator.rpm | grep -q 'digests signatures OK' \
    && rpm -qp --qf '%{RSAHEADER:pgpsig}\n' /tmp/aws-emulator.rpm | grep -qi "key id $(echo "${SIGNING_KEY_FINGERPRINT}" | tail -c 17)" \
    && rpm -i /tmp/aws-emulator.rpm
EXPOSE 9297
ENTRYPOINT ["aws-emulator", "-b", "0.0.0.0"]
