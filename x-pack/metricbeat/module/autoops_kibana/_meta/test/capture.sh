#!/usr/bin/env bash
#
# Captures real Kibana responses for the autoops_kibana fixtures next to this script.
#
# Usage: capture.sh <kibana-version>[:<state>[,<state>...]] ...
#   capture.sh 8.0.1
#   capture.sh 9.6.0:healthy,unauthorized,degraded
#
# For each version it starts an Elasticsearch and a Kibana container of that
# version, captures the requested states, and removes what it started. Docker
# names start with kibana-ech-e0- and the published ports are 127.0.0.1:19200
# (Elasticsearch) and 127.0.0.1:15601 (Kibana). The script refuses to run when
# a container or network with those names already exists, so it only ever
# removes what it created itself.
#
# States (default: healthy,degraded), run in this order:
#   healthy       status.healthy.<v>.json       GET /api/status                                  HTTP 200
#                 stats.healthy.<v>.json        GET /api/stats?extended=true&exclude_usage=true  HTTP 200
#   unauthorized  requests with a wrong password:
#                 stats.unauthorized.<v>.json   GET /api/stats?extended=true&exclude_usage=true  HTTP 401
#                 status.unauthorized.<v>.json  GET /api/status, when Kibana answers 401        (8.x)
#                 status.redacted.<v>.json      GET /api/status, when Kibana answers 200        (9.x)
#   degraded      status.degraded.<v>.json      GET /api/status with Elasticsearch stopped      HTTP 503
#   alerting, task_manager_btu, task_manager_metrics
#                 the endpoints of the ENDPOINTS table below with that state, each from the first
#                 version that serves it:
#                 <name>.healthy.<v>.json       the path of the table                           HTTP 200
#                 <name>.unauthorized.<v>.json  the same with a wrong password                  HTTP 401
#                 A state of the table is a state of its own, so that adding endpoints to a version that
#                 is already captured does not overwrite its other files: give a new endpoint a new state.
#   redacted      the task_manager_metrics request made by callers that Kibana may not give the per-task-type
#                 data to: a user with no role at all, and users with the roles Cloud gives, or plans to
#                 give, its Metricbeat (remote_monitoring_collector, monitoring_user, both). The HTTP status
#                 and what each got is printed. The only file written is the answer to the user with no
#                 role, when it is redacted (task_manager_metrics.redacted.<v>.json: by_type is empty,
#                 overall.total is above 0), which only the newest Kibana versions do. It runs on the
#                 Kibana with every role, before roles replaces it.
#   roles         Kibana processes of one node role each, on the Elasticsearch of the run: the Kibana of
#                 the run is replaced by one with node.roles ui, then by one with background_tasks. Every
#                 endpoint of the ENDPOINTS and ROLE_ENDPOINTS tables is requested on each, and the
#                 HTTP status of each request is printed. The only files written are the bodies of the
#                 two Task Manager endpoints, when they answer 200: <name>.ui.<v>.json and
#                 <name>.background_tasks.<v>.json. It cannot be combined with degraded.
#
# A fixture is the response body byte for byte: nothing is edited, redacted or
# reformatted. A state that does not answer with its expected HTTP status
# within the timeout fails the run and writes no file. A body that is not JSON
# or that contains one of the run's generated passwords or keys is rejected too.
#
# Requires docker, curl, jq and openssl. The passwords and keys are random for
# each run, are passed through the environment and are never written to disk.

set -euo pipefail

PREFIX=kibana-ech-e0
NETWORK=$PREFIX-net
ES=$PREFIX-es
KIBANA=$PREFIX-kibana
ES_PORT=19200
KIBANA_PORT=15601
SETTLE_SECONDS=15

# The endpoints that are stored whole: <state> <name in the file names> <path> <first Kibana version that serves it>.
ENDPOINTS=(
  "alerting alerting_health /api/alerting/_health 8.0.0"
  "alerting node_rules /api/monitoring_collection/node_rules 8.3.0"
  "alerting node_actions /api/monitoring_collection/node_actions 8.3.0"
  "alerting cluster_rules /api/monitoring_collection/cluster_rules 8.3.0"
  "alerting cluster_actions /api/monitoring_collection/cluster_actions 8.3.0"
  "task_manager_btu task_manager_btu /api/task_manager/_background_task_utilization 8.9.0"
  "task_manager_metrics task_manager_metrics /api/task_manager/metrics?reset=true 8.10.0"
)

# What the roles state requests besides the ENDPOINTS: <name> <path> <first Kibana version that serves it>.
ROLE_ENDPOINTS=(
  "status /api/status 8.0.0"
  "stats /api/stats?extended=true&exclude_usage=true 8.0.0"
)

OUT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
WORK=$(mktemp -d)
BODY=$WORK/body
OWNED=0 # set once the network exists, so only then is anything of ours removed

ELASTIC_PASSWORD=$(openssl rand -hex 16)
KIBANA_PASSWORD=$(openssl rand -hex 16)
WRONG_PASSWORD=$(openssl rand -hex 16)
USER_PASSWORD=$(openssl rand -hex 16) # of the users of the redacted state
ENCRYPTION_KEY=$(openssl rand -hex 32)
export ELASTIC_PASSWORD
trap cleanup EXIT

die() {
  echo "capture.sh: $*" >&2
  if [ "$OWNED" = 1 ]; then
    for c in "$ES" "$KIBANA"; do
      if docker container inspect "$c" >/dev/null 2>&1; then
        echo "--- last log lines of $c" >&2
        docker logs --tail 20 "$c" >&2 2>&1 || true
      fi
    done
  fi
  exit 1
}

remove_containers() {
  docker rm -f -v "$KIBANA" "$ES" >/dev/null 2>&1 || true
}

cleanup() {
  if [ "$OWNED" = 1 ]; then
    remove_containers
    docker network rm "$NETWORK" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK"
}

# http <user> <password> <port> <path> <body-file>: prints the HTTP status ("000" when there is no answer).
http() {
  curl -sS --max-time 30 -K <(printf 'user = "%s:%s"\n' "$1" "$2") \
    -o "$5" -w '%{http_code}' "http://127.0.0.1:$3$4" 2>/dev/null || true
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
  [ "$(http elastic "$ELASTIC_PASSWORD" "$ES_PORT" '/_cluster/health?wait_for_status=yellow&timeout=5s' /dev/null)" = 200 ]
}

kibana_available() {
  [ "$(http elastic "$ELASTIC_PASSWORD" "$KIBANA_PORT" /api/status "$WORK/ready")" = 200 ] &&
    jq -e '.status.overall.level == "available"' "$WORK/ready" >/dev/null 2>&1
}

start_es() {
  local version=$1
  docker run -d --name "$ES" --network "$NETWORK" -p "127.0.0.1:$ES_PORT:9200" \
    -e discovery.type=single-node \
    -e xpack.security.enabled=true \
    -e xpack.security.http.ssl.enabled=false \
    -e ingest.geoip.downloader.enabled=false \
    -e ES_JAVA_OPTS="-Xms512m -Xmx512m" \
    -e ELASTIC_PASSWORD \
    "docker.elastic.co/elasticsearch/elasticsearch:$version" >/dev/null
  wait_for 300 "Elasticsearch $version" es_ready

  curl -sS -f -o /dev/null -K <(printf 'user = "elastic:%s"\n' "$ELASTIC_PASSWORD") \
    -X POST -H 'Content-Type: application/json' --data-binary @- \
    "http://127.0.0.1:$ES_PORT/_security/user/kibana_system/_password" <<EOF
{"password":"$KIBANA_PASSWORD"}
EOF
}

# start_kibana <version> [<node.roles>]: a Kibana with the node roles it has by default, or with the given
# ones, as a JSON array: the setting does not parse a bare name.
start_kibana() {
  local version=$1
  NODE_ROLES=${2:-} ELASTICSEARCH_PASSWORD=$KIBANA_PASSWORD XPACK_ENCRYPTEDSAVEDOBJECTS_ENCRYPTIONKEY=$ENCRYPTION_KEY \
    XPACK_SECURITY_ENCRYPTIONKEY=$ENCRYPTION_KEY XPACK_REPORTING_ENCRYPTIONKEY=$ENCRYPTION_KEY \
    docker run -d --name "$KIBANA" --network "$NETWORK" -p "127.0.0.1:$KIBANA_PORT:5601" \
    -e ELASTICSEARCH_HOSTS="http://$ES:9200" \
    -e ELASTICSEARCH_USERNAME=kibana_system \
    -e ELASTICSEARCH_PASSWORD \
    -e XPACK_ENCRYPTEDSAVEDOBJECTS_ENCRYPTIONKEY \
    -e XPACK_SECURITY_ENCRYPTIONKEY \
    -e XPACK_REPORTING_ENCRYPTIONKEY \
    ${2:+-e NODE_ROLES} \
    -e TELEMETRY_OPTIN=false \
    "docker.elastic.co/kibana/kibana:$version" >/dev/null
  wait_for 300 "Kibana $version to be available" kibana_available
  # let the ops metrics collect a few intervals, so /api/stats is not a cold start
  sleep "$SETTLE_SECONDS"
}

# fetch <user> <password> <path>: one request; leaves the status in CODE and the body in BODY.
fetch() {
  : >"$BODY"
  CODE=$(http "$1" "$2" "$KIBANA_PORT" "$3" "$BODY")
}

# poll <expected-http-status> <timeout-seconds> <user> <password> <path>: repeats the request until it answers with that status.
poll() {
  local want=$1 deadline=$((SECONDS + $2))
  while :; do
    fetch "$3" "$4" "$5"
    [ "$CODE" = "$want" ] && return
    ((SECONDS < deadline)) || die "GET $5 answered HTTP $CODE, expected $want"
    sleep 2
  done
}

# store <file> <path>: keeps the last response as the fixture, as it is.
store() {
  local file=$1 path=$2
  jq -e . "$BODY" >/dev/null 2>&1 || die "GET $path body is not JSON: $file not written"
  for secret in "$ELASTIC_PASSWORD" "$KIBANA_PASSWORD" "$WRONG_PASSWORD" "$USER_PASSWORD" "$ENCRYPTION_KEY"; do
    ! grep -qF -- "$secret" "$BODY" || die "GET $path body contains a generated secret: $file not written"
  done
  cp "$BODY" "$OUT_DIR/$file"
  printf 'captured %s\tGET %s\tHTTP %s\tkibana %s\telasticsearch %s\t%s\n' \
    "$file" "$path" "$CODE" "$VERSION" "$ES_VERSION" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
}

# check_version <file> <jq-path>: the Kibana that answered is the one that was asked for.
check_version() {
  [ "$(jq -r "$2" "$OUT_DIR/$1")" = "$VERSION" ] || die "$1 reports Kibana $(jq -r "$2" "$OUT_DIR/$1"), expected $VERSION"
}

# version_at_least <x.y.z>: whether the Kibana version being captured is that version or later.
version_at_least() {
  [ "$(printf '%s\n%s\n' "$1" "$VERSION" | sort -V | head -n1)" = "$1" ]
}

# capture_endpoints <table-state> <fixture-state> <expected-http-status> <user> <password>: stores the endpoints of the table state that this Kibana version serves.
capture_endpoints() {
  local endpoint state name path since
  for endpoint in "${ENDPOINTS[@]}"; do
    read -r state name path since <<<"$endpoint"
    [ "$state" = "$1" ] || continue
    version_at_least "$since" || continue
    poll "$3" 60 "$4" "$5" "$path"
    store "$name.$2.$VERSION.json" "$path"
  done
}

# table_states: the states of the ENDPOINTS table.
table_states() {
  printf '%s\n' "${ENDPOINTS[@]}" | cut -d' ' -f1 | sort -u
}

# capture_roles: replaces the Kibana of the run with one of each node role and prints the HTTP status of
# the endpoints on it. The Task Manager endpoints are also stored when they answer 200.
capture_roles() {
  local role endpoint name path since endpoints=("${ROLE_ENDPOINTS[@]}")
  for endpoint in "${ENDPOINTS[@]}"; do
    endpoints+=("${endpoint#* }")
  done

  for role in ui background_tasks; do
    docker rm -f -v "$KIBANA" >/dev/null
    start_kibana "$VERSION" "[\"$role\"]"
    for endpoint in "${endpoints[@]}"; do
      read -r name path since <<<"$endpoint"
      version_at_least "$since" || continue
      fetch elastic "$ELASTIC_PASSWORD" "$path"
      printf 'observed node.roles=%s\tGET %s\tHTTP %s\tkibana %s\t%s\n' "$role" "$path" "$CODE" "$VERSION" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
      [[ $name == task_manager_* ]] || continue
      printf 'body\t%s\n' "$(head -c 300 "$BODY")"
      if [ "$CODE" = 200 ]; then
        store "$name.$role.$VERSION.json" "$path"
      fi
    done
  done
}

# create_user <name> <role>...: a user of the Elasticsearch of the run, with the password USER_PASSWORD.
create_user() {
  local name=$1 roles
  shift
  roles=$(jq -nc '$ARGS.positional' --args -- "$@")
  curl -sS -f -o /dev/null -K <(printf 'user = "elastic:%s"\n' "$ELASTIC_PASSWORD") \
    -X PUT -H 'Content-Type: application/json' --data-binary @- \
    "http://127.0.0.1:$ES_PORT/_security/user/$name" <<EOF
{"password":"$USER_PASSWORD","roles":$roles}
EOF
}

# capture_redacted: requests the Task Manager metrics as a user that has no role, which gets the answer
# without the per-task-type data, and as users with the roles of Cloud's Metricbeat. Prints the status and
# what each got. Stores the first answer when it is redacted: the run waits until a task has run, so that
# overall.total is above 0.
capture_redacted() {
  local path='/api/task_manager/metrics?reset=true' deadline=$((SECONDS + 120)) user
  create_user kibana-ech-e0-norole
  create_user kibana-ech-e0-rmc remote_monitoring_collector
  create_user kibana-ech-e0-mu monitoring_user
  create_user kibana-ech-e0-both remote_monitoring_collector monitoring_user

  until fetch kibana-ech-e0-norole "$USER_PASSWORD" "$path" &&
    [ "$CODE" = 200 ] && jq -e '.metrics.task_run.value.overall.total > 0' "$BODY" >/dev/null 2>&1; do
    ((SECONDS < deadline)) || die "GET $path as a user with no role answered HTTP $CODE and no task had run"
    sleep 2
  done
  if jq -e '.metrics.task_run.value.by_type == {}' "$BODY" >/dev/null; then
    store "task_manager_metrics.redacted.$VERSION.json" "$path"
  fi

  for user in kibana-ech-e0-norole kibana-ech-e0-rmc kibana-ech-e0-mu kibana-ech-e0-both; do
    fetch "$user" "$USER_PASSWORD" "$path"
    printf 'observed user=%s\tGET %s\tHTTP %s\tby_type entries %s\toverall.total %s\tkibana %s\t%s\n' \
      "${user#kibana-ech-e0-}" "$path" "$CODE" "$(jq -r '.metrics.task_run.value.by_type | length' "$BODY")" \
      "$(jq -r '.metrics.task_run.value.overall.total' "$BODY")" "$VERSION" "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  done
}

capture_version() {
  VERSION=$1
  local states=",$2," state
  local stats_path='/api/stats?extended=true&exclude_usage=true'

  start_es "$VERSION"
  start_kibana "$VERSION"
  ES_VERSION=$(curl -sS -K <(printf 'user = "elastic:%s"\n' "$ELASTIC_PASSWORD") "http://127.0.0.1:$ES_PORT/" | jq -r .version.number)

  if [[ $states == *,healthy,* ]]; then
    poll 200 60 elastic "$ELASTIC_PASSWORD" /api/status
    store "status.healthy.$VERSION.json" /api/status
    check_version "status.healthy.$VERSION.json" .version.number
    poll 200 60 elastic "$ELASTIC_PASSWORD" "$stats_path"
    store "stats.healthy.$VERSION.json" "$stats_path"
    check_version "stats.healthy.$VERSION.json" .kibana.version
  fi
  if [[ $states == *,unauthorized,* ]]; then
    poll 401 60 elastic "$WRONG_PASSWORD" "$stats_path"
    store "stats.unauthorized.$VERSION.json" "$stats_path"
    fetch elastic "$WRONG_PASSWORD" /api/status
    case $CODE in
      401) store "status.unauthorized.$VERSION.json" /api/status ;;
      200) store "status.redacted.$VERSION.json" /api/status ;;
      *) die "GET /api/status with a wrong password answered HTTP $CODE, expected 401 or 200" ;;
    esac
  fi
  for state in $(table_states); do
    if [[ $states == *,$state,* ]]; then
      capture_endpoints "$state" healthy 200 elastic "$ELASTIC_PASSWORD"
      capture_endpoints "$state" unauthorized 401 elastic "$WRONG_PASSWORD"
    fi
  done
  if [[ $states == *,redacted,* ]]; then
    capture_redacted
  fi
  if [[ $states == *,roles,* ]]; then
    capture_roles
  fi
  if [[ $states == *,degraded,* ]]; then
    docker stop "$ES" >/dev/null
    poll 503 300 elastic "$ELASTIC_PASSWORD" /api/status
    store "status.degraded.$VERSION.json" /api/status
  fi

  remove_containers
}

[ $# -gt 0 ] || die "usage: capture.sh <kibana-version>[:<state>[,<state>...]] ..."

for tool in docker curl jq openssl; do
  command -v "$tool" >/dev/null || die "$tool is required"
done
docker info >/dev/null 2>&1 || die "the Docker daemon is not running"

# validate every argument before anything is started
for arg in "$@"; do
  [[ ${arg%%:*} =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "not a x.y.z version: ${arg%%:*}"
  if [[ $arg == *:* ]]; then
    for state in $(tr ',' ' ' <<<"${arg#*:}"); do
      case $state in
        healthy | unauthorized | degraded | roles | redacted) ;;
        *) [[ " $(table_states | tr '\n' ' ') " == *" $state "* ]] || die "unknown state: $state" ;;
      esac
    done
    [[ ,${arg#*:}, != *,roles,* || ,${arg#*:}, != *,degraded,* ]] || die "roles replaces the Kibana of the run, so it cannot be combined with degraded"
  fi
done

for name in "$ES" "$KIBANA"; do
  ! docker container inspect "$name" >/dev/null 2>&1 || die "container $name already exists, not touching it"
done
! docker network inspect "$NETWORK" >/dev/null 2>&1 || die "network $NETWORK already exists, not touching it"

docker network create "$NETWORK" >/dev/null
OWNED=1

for arg in "$@"; do
  states=healthy,degraded
  [[ $arg == *:* ]] && states=${arg#*:}
  capture_version "${arg%%:*}" "$states"
done
