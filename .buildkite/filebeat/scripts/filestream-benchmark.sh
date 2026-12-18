#!/usr/bin/env bash
# Runs the filestream scale benchmark on a Buildkite agent.
#   build         build filebeat and the harness once for all jobs
#   run ARGS...   run one configuration as root; ARGS go to "filestream-bench run"
#   report        annotate the build with every job's results
#
# run exits with the harness's code: 0 pass, 1 benchmark failed, 2 harness
# error, 3 goal missed. Goal jobs soft-fail on 3 only, so a failure of this
# script exits 2.
set -Eeuo pipefail

BIN_DIR="build/filestreambench-bin"
OUT_DIR="build/filestreambench"

build() {
  (cd filebeat && mage build)
  mkdir -p "${BIN_DIR}"
  cp filebeat/filebeat "${BIN_DIR}/filebeat"
  go build -o "${BIN_DIR}/filestream-bench" ./filebeat/testing/filestreambench/cmd/filestream-bench
  "${BIN_DIR}/filebeat" version
}

# fetch_binaries downloads what the build step built: "${BIN_DIR}/*" by default.
fetch_binaries() {
  buildkite-agent artifact download "${1:-${BIN_DIR}/*}" . --step build
  chmod +x "${BIN_DIR}"/*
}

run() {
  trap 'echo "filestream-benchmark.sh: setup failed" >&2; exit 2' ERR
  fetch_binaries
  local machine
  machine="$(curl -sf -H 'Metadata-Flavor: Google' \
    http://metadata.google.internal/computeMetadata/v1/instance/machine-type || true)"
  # Filestream keeps one descriptor per file; the images allow 500,000.
  sudo sysctl -q -w fs.nr_open=4194304 fs.file-max=4194304
  # The harness needs root here: there is no user systemd to delegate a
  # cgroup. Its results go back to the agent's user for upload, under the
  # job's ID so that jobs never overwrite each other's results.
  local status=0 out="${OUT_DIR}/${BUILDKITE_JOB_ID:-local}"
  mkdir -p "${out}"
  sudo env BUILDKITE_BUILD_URL="${BUILDKITE_BUILD_URL:-}" FILESTREAMBENCH_MACHINE_TYPE="${machine##*/}" \
    FILESTREAMBENCH_IMAGE="${IMAGE_UBUNTU_X86_64:-}" \
    prlimit --nofile=2097152:2097152 -- \
    "${BIN_DIR}/filestream-bench" run --filebeat "${BIN_DIR}/filebeat" --cpus "$(($(nproc) / 2))" \
    --out "${out}" "$@" || status=$?
  sudo chown -R "$(id -u):$(id -g)" "${OUT_DIR}"
  "${BIN_DIR}/filestream-bench" report "${out}" || true
  trap - ERR
  return "${status}"
}

report() {
  fetch_binaries "${BIN_DIR}/filestream-bench"
  echo error > build/filestreambench-style
  {
    echo "### Filestream scale benchmark"
    echo
    echo "✅ passed · ⚠️ goal not met yet: soft-fails the job · ❌ failed: fails the build"
    echo
    if ! buildkite-agent artifact download "${OUT_DIR}/**/results.json" .; then
      echo "No job uploaded results."
    elif ! "${BIN_DIR}/filestream-bench" report --expect "${FILESTREAMBENCH_EXPECTED_RUNS:-0}" \
      --style-file build/filestreambench-style "${OUT_DIR}"; then
      echo "The report failed; see the job log."
    fi
  } > build/filestreambench-report.md
  buildkite-agent annotate --context filestreambench --style "$(cat build/filestreambench-style)" \
    < build/filestreambench-report.md
}

case "${1:-}" in
  build) build ;;
  run) shift; run "$@" ;;
  report) report ;;
  *) echo "usage: $0 build | run ARGS... | report" >&2; exit 2 ;;
esac
