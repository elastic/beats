#!/usr/bin/env bash
#
# Captures the OTLP metrics that Kibana's own OpenTelemetry exporter sends, for the AC-20
# contract test (contract_test.go of the metricsets). The fixture is written to
# native/kibana-<sha12>.otlp.json, where <sha12> is the first 12 characters of the build
# hash that Kibana reports, and replaces the fixture of any other commit.
#
# Usage: capture_native.sh
#   KIBANA_VERSION=9.7.0 RUN_SECONDS=240 capture_native.sh
#
# It starts an Elasticsearch, an OpenTelemetry Collector and a Kibana container, with
# names starting kibana-ech-e5- on a network of its own and the published ports
# 127.0.0.1:29200 (Elasticsearch) and 127.0.0.1:25601 (Kibana), and removes what it
# started. The script refuses to run when a container or network with those names already
# exists, so it only ever removes what it created itself.
#
# Kibana runs the snapshot of its main branch (<KIBANA_VERSION>-SNAPSHOT). Its exporter is
# configured as in src/platform/packages/private/opentelemetry/kbn-metrics/README.md: a gRPC
# exporter to the collector, with delta temporality (the default) and an export every 30 s.
# The collector writes every export to a file as one line of OTLP JSON and keeps only the
# metrics that the metricsets reuse by name (NATIVE below), which is what keeps the fixture
# small. Nothing else is edited.
#
# While it runs, the script gives Kibana work that makes every one of those metrics
# appear, including the ones that only exist after something happened:
# - an index-threshold rule that always fires and runs a server-log and a webhook action.
#   The webhook points at a closed port, so its tasks fail and are rescheduled
#   (error.type, rescheduled_failure.count);
# - an Elasticsearch query rule whose query takes about 1.7 s, run with a rule timeout
#   of 1 s, so its task times out (timeout.count).
#
# Requires docker, curl, jq and openssl. The passwords and keys are random for each
# run, are passed through the environment and are never written to disk.

set -euo pipefail

KIBANA_VERSION=${KIBANA_VERSION:-9.7.0}
RUN_SECONDS=${RUN_SECONDS:-240} # how long Kibana works after the rules were created
KIBANA_IMAGE=docker.elastic.co/kibana/kibana:$KIBANA_VERSION-SNAPSHOT
ES_IMAGE=docker.elastic.co/elasticsearch/elasticsearch:$KIBANA_VERSION-SNAPSHOT
COLLECTOR_IMAGE=otel/opentelemetry-collector-contrib:0.166.0

PREFIX=kibana-ech-e5
NETWORK=$PREFIX-net
ES=$PREFIX-es
COLLECTOR=$PREFIX-collector
KIBANA=$PREFIX-kibana
ES_PORT=29200
KIBANA_PORT=25601

# The metrics of the metricsets that are named after a Kibana instrument, which is every
# name without the prefix autoops. Add a name here when a metricset starts to reuse one.
NATIVE=(
  kibana.status.severity
  http.server.connections.usage
  nodejs.eventloop.utilization
  nodejs.eventloop.delay.mean
  nodejs.eventloop.delay.max
  process.memory.heap.used
  process.memory.heap.allocated
  process.memory.heap.limit
  process.uptime
  system.cpu.load
  elasticsearch.client.requests.queued
  kibana.task.execution.count
  kibana.task.execution.timeout.count
  kibana.task.execution.rescheduled_failure.count
  kibana.task_manager.claim.count
  kibana.task_manager.claim.duration
  kibana.task.overdue.count
  kibana.task.overdue.max_delay
)

OUT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/native
WORK=$(mktemp -d)
BODY=$WORK/body
OWNED=0 # set once the network exists, so only then is anything of ours removed

ELASTIC_PASSWORD=$(openssl rand -hex 16)
KIBANA_PASSWORD=$(openssl rand -hex 16)
ENCRYPTION_KEY=$(openssl rand -hex 32)
export ELASTIC_PASSWORD
trap cleanup EXIT

die() {
  echo "capture_native.sh: $*" >&2
  if [ "$OWNED" = 1 ]; then
    for c in "$ES" "$COLLECTOR" "$KIBANA"; do
      if docker container inspect "$c" >/dev/null 2>&1; then
        echo "--- last log lines of $c" >&2
        docker logs --tail 20 "$c" >&2 2>&1 || true
      fi
    done
  fi
  exit 1
}

cleanup() {
  if [ "$OWNED" = 1 ]; then
    docker rm -f -v "$KIBANA" "$COLLECTOR" "$ES" >/dev/null 2>&1 || true
    docker network rm "$NETWORK" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK"
}

# call <method> <port> <path> [<json-body>|@<file>]: one request as the user elastic; prints the
# HTTP status ("000" when there is no answer) and leaves the body in BODY.
call() {
  curl -sS --max-time 30 -K <(printf 'user = "elastic:%s"\n' "$ELASTIC_PASSWORD") \
    -X "$1" -H 'kbn-xsrf: true' -H 'Content-Type: application/json' ${4:+--data-binary "$4"} \
    -o "$BODY" -w '%{http_code}' "http://127.0.0.1:$2$3" 2>/dev/null || true
}

# wait_for <seconds> <what> <command...>
wait_for() {
  local deadline=$((SECONDS + $1)) what=$2
  shift 2
  until "$@"; do
    ((SECONDS < deadline)) || die "timed out waiting for $what"
    sleep 2
  done
}

es_ready() {
  [ "$(call GET "$ES_PORT" '/_cluster/health?wait_for_status=yellow&timeout=5s')" = 200 ]
}

kibana_available() {
  [ "$(call GET "$KIBANA_PORT" /api/status)" = 200 ] && jq -e '.status.overall.level == "available"' "$BODY" >/dev/null 2>&1
}

# create <port> <path> <json-body>: a POST that has to answer 200, retried for a minute.
create() {
  local deadline=$((SECONDS + 60))
  until [ "$(call POST "$1" "$2" "$3")" = 200 ]; do
    ((SECONDS < deadline)) || die "POST $2 did not answer 200: $(head -c 300 "$BODY")"
    sleep 3
  done
}

for tool in docker curl jq openssl; do
  command -v "$tool" >/dev/null || die "$tool is required"
done
for name in "$ES" "$COLLECTOR" "$KIBANA"; do
  ! docker container inspect "$name" >/dev/null 2>&1 || die "a container named $name exists: remove it first"
done
! docker network inspect "$NETWORK" >/dev/null 2>&1 || die "a network named $NETWORK exists: remove it first"

# The condition of the collector's filter: drop every metric that is not in NATIVE.
keep=$(printf ' or name == "%s"' "${NATIVE[@]}")
cat >"$WORK/collector.yml" <<EOF
receivers:
  otlp:
    protocols:
      grpc:
        endpoint: 0.0.0.0:4317
processors:
  filter/reused:
    error_mode: propagate
    metrics:
      metric:
        - 'not (${keep# or })'
exporters:
  file:
    path: /out/kibana.otlp.json
service:
  pipelines:
    metrics:
      receivers: [otlp]
      processors: [filter/reused]
      exporters: [file]
EOF

cat >"$WORK/kibana.yml" <<EOF
server.host: "0.0.0.0"
server.name: $KIBANA
telemetry.optIn: false
telemetry.metrics:
  enabled: true
  interval: 30s
  exporters:
    - grpc:
        url: http://$COLLECTOR:4317
        temporalityPreference: delta
xpack.alerting.rules.minimumScheduleInterval.value: 1s
xpack.alerting.rules.run.ruleTypeOverrides:
  - id: .es-query
    timeout: 1s
EOF
# the containers run as other users: the collector writes to OUT, Kibana reads its settings
mkdir "$WORK/out"
chmod 777 "$WORK/out"
chmod 644 "$WORK/kibana.yml"

docker network create "$NETWORK" >/dev/null
OWNED=1

docker run -d --name "$ES" --network "$NETWORK" -p "127.0.0.1:$ES_PORT:9200" --memory 2g \
  -e discovery.type=single-node \
  -e xpack.security.enabled=true \
  -e xpack.security.http.ssl.enabled=false \
  -e ingest.geoip.downloader.enabled=false \
  -e ES_JAVA_OPTS="-Xms1g -Xmx1g" \
  -e ELASTIC_PASSWORD \
  "$ES_IMAGE" >/dev/null
wait_for 300 "Elasticsearch" es_ready
[ "$(call POST "$ES_PORT" /_security/user/kibana_system/_password "{\"password\":\"$KIBANA_PASSWORD\"}")" = 200 ] || die "the password of kibana_system was not set"
# a trial license, as the webhook connector needs more than the basic one
[ "$(call POST "$ES_PORT" '/_license/start_trial?acknowledge=true')" = 200 ] || die "the trial license did not start"

docker run -d --name "$COLLECTOR" --network "$NETWORK" -v "$WORK/out:/out" \
  -e COLLECTOR_CONFIG="$(cat "$WORK/collector.yml")" \
  "$COLLECTOR_IMAGE" --config=env:COLLECTOR_CONFIG >/dev/null

ELASTICSEARCH_PASSWORD=$KIBANA_PASSWORD XPACK_ENCRYPTEDSAVEDOBJECTS_ENCRYPTIONKEY=$ENCRYPTION_KEY \
  XPACK_SECURITY_ENCRYPTIONKEY=$ENCRYPTION_KEY XPACK_REPORTING_ENCRYPTIONKEY=$ENCRYPTION_KEY \
  docker run -d --name "$KIBANA" --network "$NETWORK" -p "127.0.0.1:$KIBANA_PORT:5601" --memory 3g \
  -v "$WORK/kibana.yml:/usr/share/kibana/config/kibana.yml:ro" \
  -e ELASTICSEARCH_HOSTS="http://$ES:9200" \
  -e ELASTICSEARCH_USERNAME=kibana_system \
  -e ELASTICSEARCH_PASSWORD \
  -e XPACK_ENCRYPTEDSAVEDOBJECTS_ENCRYPTIONKEY \
  -e XPACK_SECURITY_ENCRYPTIONKEY \
  -e XPACK_REPORTING_ENCRYPTIONKEY \
  "$KIBANA_IMAGE" >/dev/null
wait_for 300 "Kibana to be available" kibana_available
BUILD_HASH=$(jq -r .version.build_hash "$BODY")
[[ $BUILD_HASH =~ ^[0-9a-f]{40}$ ]] || die "Kibana reports the build hash '$BUILD_HASH'"
[ "$(jq -r .version.number "$BODY")" = "$KIBANA_VERSION" ] || die "Kibana reports version $(jq -r .version.number "$BODY"), expected $KIBANA_VERSION"

# the work: 3000 documents for the rules to read, and the connectors and rules
awk -v ts="$(date -u +%Y-%m-%dT%H:%M:%SZ)" 'BEGIN { for (i = 0; i < 3000; i++) { print "{\"index\":{}}"; printf "{\"@timestamp\":\"%s\",\"n\":%d}\n", ts, i } }' >"$WORK/docs.ndjson"
[ "$(call POST "$ES_PORT" '/e5-docs/_bulk?refresh=true' "@$WORK/docs.ndjson")" = 200 ] && jq -e '.errors == false' "$BODY" >/dev/null || die "the documents were not indexed"

create "$KIBANA_PORT" /api/actions/connector '{"name":"e5-log","connector_type_id":".server-log"}'
LOG_ID=$(jq -r .id "$BODY")
create "$KIBANA_PORT" /api/actions/connector '{"name":"e5-hook","connector_type_id":".webhook","config":{"url":"http://127.0.0.1:9/hook","method":"post","hasAuth":false},"secrets":{}}'
HOOK_ID=$(jq -r .id "$BODY")

action() {
  printf '{"group":"threshold met","id":"%s","params":%s,"frequency":{"notify_when":"onActiveAlert","throttle":null,"summary":false}}' "$1" "$2"
}
create "$KIBANA_PORT" /api/alerting/rule "$(cat <<EOF
{"name":"e5-always-firing","rule_type_id":".index-threshold","consumer":"stackAlerts","schedule":{"interval":"3s"},
 "params":{"index":["e5-docs"],"timeField":"@timestamp","aggType":"count","groupBy":"all","timeWindowSize":5,"timeWindowUnit":"d","thresholdComparator":">","threshold":[0]},
 "actions":[$(action "$LOG_ID" '{"message":"e5","level":"info"}'),$(action "$HOOK_ID" '{"body":"e5"}')]}
EOF
)"
create "$KIBANA_PORT" /api/alerting/rule '{"name":"e5-slow-query","rule_type_id":".es-query","consumer":"stackAlerts","schedule":{"interval":"5s"},
 "params":{"searchType":"esQuery","index":["e5-docs"],"timeField":"@timestamp","timeWindowSize":5,"timeWindowUnit":"d","threshold":[0],"thresholdComparator":">","size":100,"excludeHitsFromPreviousRun":false,
  "esQuery":"{\"query\":{\"bool\":{\"filter\":{\"script\":{\"script\":\"long s = 0; for (int i = 0; i < 900000; i++) { s += i % 7; } return s > 0;\"}}}}}"},
 "actions":[]}'

echo "Kibana ${BUILD_HASH:0:12} works for ${RUN_SECONDS}s"
sleep "$RUN_SECONDS"

# stopping the collector writes what it still holds
docker stop "$COLLECTOR" >/dev/null
FIXTURE="kibana-${BUILD_HASH:0:12}.otlp.json"
[ -s "$WORK/out/kibana.otlp.json" ] || die "the collector received no metric"
while read -r secret; do
  ! grep -qF -- "$secret" "$WORK/out/kibana.otlp.json" || die "the metrics contain a generated secret: $FIXTURE not written"
done <<EOF
$ELASTIC_PASSWORD
$KIBANA_PASSWORD
$ENCRYPTION_KEY
EOF
jq -e . "$WORK/out/kibana.otlp.json" >/dev/null || die "the collector wrote invalid JSON: $FIXTURE not written"

mkdir -p "$OUT_DIR"
rm -f "$OUT_DIR"/kibana-*.otlp.json
cp "$WORK/out/kibana.otlp.json" "$OUT_DIR/$FIXTURE"
printf 'captured %s\t%s exports, %s bytes\tkibana %s (%s)\t%s\n' "$FIXTURE" "$(wc -l <"$OUT_DIR/$FIXTURE" | tr -d ' ')" "$(wc -c <"$OUT_DIR/$FIXTURE" | tr -d ' ')" \
  "$KIBANA_VERSION-SNAPSHOT" "$BUILD_HASH" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
for image in "$KIBANA_IMAGE" "$ES_IMAGE" "$COLLECTOR_IMAGE"; do
  printf 'image %s\t%s\n' "$image" "$(docker image inspect --format '{{index .RepoDigests 0}}' "$image")"
done
