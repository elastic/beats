# autoops_kibana test fixtures

Real responses of the Kibana HTTP API, captured from Kibana and Elasticsearch
containers by [`capture.sh`](capture.sh). Tests are to read them with the glob runner of
`autoops_es/auto_ops_testing` (`RunTestsForGlobFiles`), for example
`./_meta/test/status.healthy.*.json`.

Nothing in these files is invented, edited, redacted or reformatted. Each file is the
response body byte for byte, on one line as Kibana sent it (read it with `jq .`). No
secret appears in them, and the script rejects a body that contains one of the
passwords or keys it generated for the run. They do contain the throwaway container's
host name and the random UUIDs of that Kibana and cluster.

## File names

`<metricset|status>.<state>.<x.y.z>.json`, where `x.y.z` is the Kibana version that
answered and there is exactly one per name. `status` is the identity request
`GET /api/status`; `stats` is the `kibana_stats` request; `alerting_health` is the
`kibana_alerting_health` request, `node_rules` and `node_actions` are the two requests of
`kibana_node_rules_actions`, and `cluster_rules` and `cluster_actions` the two of
`kibana_cluster_rules_actions`; `task_manager_btu` is the `kibana_task_manager_btu` request and
`task_manager_metrics` the `kibana_task_manager_metrics` request.

The body is the whole fixture: like the `autoops_es` fixtures, the file does not store
the HTTP status. The test server answers with the status given in the table below for
the state. The glob runner takes the version from the first `x.y.z` found in the
path (`ExtractVersionFromFile`), so a state name must not end in a digit: a name such as
`degraded503` would be read as version `503.8.0`. The status is therefore not part of
the name.

## Fixtures

All captured on 2026-12-09 (UTC) on Docker Desktop (linux/arm64) with the images
`docker.elastic.co/elasticsearch/elasticsearch:<v>` and
`docker.elastic.co/kibana/kibana:<v>`. Each Kibana ran against an Elasticsearch of the
same version, with security on and TLS off on the HTTP layer, one node, as
`kibana_system`. Requests used the built-in `elastic` user; the response shape was not
compared with a lower-privileged user. The state is how the response was provoked.

| file | request | HTTP | state, how it was produced |
|---|---|---|---|
| `status.healthy.<v>.json` | `GET /api/status` | 200 | Kibana reported available, then 15 s of settling |
| `stats.healthy.<v>.json` | `GET /api/stats?extended=true&exclude_usage=true` | 200 | same moment |
| `stats.unauthorized.<v>.json` | same as `stats.healthy` | 401 | a wrong password |
| `status.unauthorized.<v>.json` | `GET /api/status` | 401 | a wrong password (8.x only, see below) |
| `status.redacted.<v>.json` | `GET /api/status` | 200 | a wrong password (9.x only, see below) |
| `status.degraded.<v>.json` | `GET /api/status` | 503 | the Elasticsearch container stopped, valid credentials, polled until the answer was 503 |
| `alerting_health.healthy.<v>.json` | `GET /api/alerting/_health` | 200 | Kibana reported available, then 15 s of settling; no rules defined |
| `node_rules.healthy.<v>.json`, `node_actions.healthy.<v>.json` | `GET /api/monitoring_collection/node_rules`, `/node_actions` | 200 | same, from 8.3; every counter is 0 |
| `cluster_rules.healthy.<v>.json`, `cluster_actions.healthy.<v>.json` | `GET /api/monitoring_collection/cluster_rules`, `/cluster_actions` | 200 | same, from 8.3; no overdue task, so count and both delays are 0 |
| `<endpoint>.unauthorized.<v>.json` | each of the five endpoints above | 401 | a wrong password |
| `task_manager_btu.healthy.<v>.json` | `GET /api/task_manager/_background_task_utilization` | 200 | a Kibana with every node role, reported available, then 15 s of settling; from 8.9. The `elastic` user gets the snapshot (`stats.value.load`), with no redaction and no setting needed |
| `task_manager_btu.unauthorized.<v>.json` | same | 401 | a wrong password |
| `task_manager_metrics.healthy.<v>.json` | `GET /api/task_manager/metrics?reset=true` | 200 | a Kibana with every node role, as the `elastic` user, 15 s after it reported available, from 8.10 |
| `task_manager_metrics.unauthorized.<v>.json` | same | 401 | a wrong password |
| `task_manager_metrics.redacted.<v>.json` | same | 200 | 9.6.0 only: a user with no role that can read the metrics, see below |
| `task_manager_btu.ui.<v>.json`, `task_manager_metrics.ui.<v>.json` | same, and `GET /api/task_manager/metrics?reset=true` (from 8.10) | 200 | a Kibana with `node.roles: ["ui"]`, see below |
| `task_manager_btu.background_tasks.<v>.json`, `task_manager_metrics.background_tasks.<v>.json` | same | 200 | a Kibana with `node.roles: ["background_tasks"]` |

| Kibana and Elasticsearch | files | captured (UTC) | command |
|---|---|---|---|
| 8.0.1 | `status.healthy`, `stats.healthy`, `stats.unauthorized` | 07:35:08 | `./capture.sh 8.0.1:healthy,unauthorized,degraded` |
| 8.0.1 | `status.unauthorized` | 07:35:09 | same |
| 8.0.1 | `status.degraded` | 07:35:13 | same |
| 8.7.1 | `status.healthy`, `stats.healthy`, `stats.unauthorized`, `status.unauthorized` | 07:35:52 | `./capture.sh 8.7.1:healthy,unauthorized,degraded` |
| 8.7.1 | `status.degraded` | 07:35:57 | same |
| 9.6.0 | `status.healthy`, `stats.healthy`, `stats.unauthorized`, `status.redacted` | 07:36:39 | `./capture.sh 9.6.0:healthy,unauthorized,degraded` |
| 9.6.0 | `status.degraded` | 07:37:19 | same |
| 8.8.2 | `status.healthy`, `stats.healthy` | 08:13:45 | `./capture.sh 8.8.2:healthy` |
| 8.0.1 | `alerting_health.healthy`, `alerting_health.unauthorized` | 08:51:18 | `./capture.sh 8.0.1:alerting` |
| 8.3.3 | the five `.healthy` and five `.unauthorized` files of the alerting state | 08:52:36 | `./capture.sh 8.3.3:alerting` |
| 8.7.1 | same | 08:53:15 | `./capture.sh 8.7.1:alerting` |
| 9.6.0 | same | 08:54:00 | `./capture.sh 9.6.0:alerting` |
| 9.6.0 | `task_manager_btu.healthy`, `task_manager_btu.unauthorized` | 09:08:42 | `./capture.sh 9.6.0:task_manager_btu,roles` (the `roles` part of this run failed, see below, and was run again) |
| 8.9.2 | `task_manager_btu.healthy`, `task_manager_btu.unauthorized` | 09:18:35 | `./capture.sh 8.9.2:task_manager_btu,roles 9.6.0:roles` |
| 8.9.2 | `task_manager_btu.ui` | 09:19:59 | same |
| 8.9.2 | `task_manager_btu.background_tasks` | 09:20:29 | same |
| 9.6.0 | `task_manager_btu.ui`, `task_manager_metrics.ui` | 09:21:37 | same |
| 9.6.0 | `task_manager_btu.background_tasks`, `task_manager_metrics.background_tasks` | 09:22:04 | same |
| 9.6.0 | `task_manager_metrics.healthy`, `task_manager_metrics.unauthorized`, `task_manager_metrics.redacted` | 21:06:51 | `./capture.sh 9.6.0:task_manager_metrics,redacted` |
| 8.10.4 | `task_manager_metrics.healthy`, `task_manager_metrics.unauthorized` | 21:10:39 | `./capture.sh 8.10.4:task_manager_metrics,redacted,roles` |
| 8.10.4 | `task_manager_metrics.ui` | 21:12:04 | same |
| 8.10.4 | `task_manager_metrics.background_tasks` | 21:12:35 | same |
| 8.19.9 | `task_manager_metrics.healthy`, `task_manager_metrics.unauthorized` | 21:13:19 | `./capture.sh 8.19.9:task_manager_metrics` |

8.0.1 and 8.7.1 are the last patch of their minor, 8.9.2 is the newest 8.9 patch there is, 8.10.4 is the newest 8.10 and 8.19.9 the newest 8.19. 9.6.0 was the newest 9.x release
when the files were captured. The `alerting` captures ran in containers of their own, so they
are not from the same moment as the `status` and `stats` files of the version. 8.0.1 has only the alerting health files: the
`monitoring_collection` endpoints are asked for from 8.3, the floor of their metricsets, and were
not requested on 8.0.1.

## What the states look like

- **Wrong credentials.** `/api/stats` answers 401 on every captured version. `/api/status`
  answers 401 on 8.0.1 and 8.7.1, but on 9.6.0 it answers **200** with a body reduced to
  `{"status":{"overall":{"level":"available"}}}`, with a wrong password, no
  credentials and an invalid API key alike (observed in an exploratory run, not
  stored). The 200 answer is stored as `status.redacted.9.6.0.json`.
- **Elasticsearch stopped.** `/api/status` answers 503 and the body carries no `uuid`
  or `version`: on 8.0.1 and 8.7.1 it is `{"statusCode":503,"error":"Service
  Unavailable","message":"License is not available."}`, on 9.6.0
  `{"status":{"overall":{"level":"critical"}}}` (it took about 40 s after the stop
  before 9.6.0 answered 503).

- **Alerting health.** The 200 answer has `is_sufficiently_secure`,
  `has_permanent_encryption_key` and `alerting_framework_health` with `decryption_health`,
  `execution_health` and `read_health`, each `{status, timestamp}`. Kibana 8.0.1, 8.3.3 and
  8.7.1 send the same object a second time under the misspelled key `alerting_framework_heath`,
  with a `_deprecated` note; 9.6.0 sends only the correct key.
- **Monitoring collection.** Each answer holds the metric under the name of the type
  (`node_rules`: `failures`, `executions`, `timeouts`; `cluster_rules`: `overdue.count` and
  `overdue.delay.p50`, `.p99`) next to `cluster_uuid` and `kibana`. They are served with no
  setting on 8.3.3, 8.7.1 and 9.6.0. The captures hold zeros: no rule ran and nothing was
  overdue, so the unit of the delay is not in them (Kibana's source computes it in
  milliseconds).
- **Wrong credentials** answer 401 on all five endpoints, on every captured version.

## Node roles

`capture.sh <v>:roles` replaces the Kibana of the run with one that has `node.roles: ["ui"]`,
then one with `["background_tasks"]`, on the Elasticsearch of the run (a Kibana with every role
has run before them, so the saved objects are migrated). The Docker image takes the setting from
`NODE_ROLES` as a JSON array: a bare `ui` stops Kibana with `could not parse array value from json
input`. Every endpoint below was requested as `elastic` after the Kibana reported available and 15 s
of settling. HTTP status:

| request | `ui` 8.9.2 | `ui` 9.6.0 | `background_tasks` 8.9.2 | `background_tasks` 9.6.0 |
|---|---|---|---|---|
| `GET /api/task_manager/_background_task_utilization` | 200 | 200 | 200 | 200 |
| `GET /api/task_manager/metrics?reset=true` | not asked (from 8.10) | 200 | not asked | 200 |
| `/api/alerting/_health`, the four `monitoring_collection` endpoints | 200 | 200 | 200 | 200 |
| `/api/status`, `/api/stats?extended=true&exclude_usage=true` | 200 | 200 | 200 | 200 |

The `roles` run of 8.10.4 also stored `task_manager_btu.ui.8.10.4.json` and `task_manager_btu.background_tasks.8.10.4.json`, which
the metrics row does not use; they were dropped, and the metrics files of 8.10.4 answer 200 on both roles like the 9.6.0 ones.

**A `ui` process answers 200, with no snapshot, on the Task Manager endpoints.** The utilization
has `"stats":null` (`last_update` is set) and the metrics have `"metrics":{}`. A `ui` process
whose role the module does not know is therefore polled and reports `incomplete_payload`
(`task_manager_btu.ui.*` are those answers). The `background_tasks` process answers with data:
`stats.value.load` (and `es_backpressure_active` from 9.x) and the metric groups
`task_backpressure`, `task_claim`, `task_overdue` and `task_run`, whose `by_type` lists the task
types. This is by design in Kibana: the plugin registers its routes in `setup()` for every node
role (`task_manager/server/plugin.ts`, `elastic/kibana@f034acec558a`).

The `background_tasks` process serves all of these endpoints, and `/api/status` and `/api/stats`,
on its port, which had not been verified before.

## Task Manager metrics

`GET /api/task_manager/metrics?reset=true` answers with `process_uuid`, `timestamp`, `last_update` and
`metrics`, which holds a snapshot per group, each with its own `timestamp` and a `value`. The reset happens before
the snapshot is returned, and a snapshot changes only on the next task event, so two requests with no event between them
return the same data (the same `timestamp`).

| Kibana | groups in `metrics` | `task_claim.value` | `task_run.value` |
|---|---|---|---|
| 8.10.4 | `task_claim`, `task_run` | `success`, `total`, `duration` | `overall` with only `success` and `total`, and `by_type` (27 entries) |
| 8.19.9 | `task_claim`, `task_overdue`, `task_run` | adds `total_errors`, `duration_values` | `overall` adds `not_timed_out`, `user_errors`, `framework_errors`, `total_errors`, `delay`, `delay_values` (45 entries) |
| 9.6.0 | adds `task_backpressure` | same | adds `rescheduled_failures` (71 entries) |

The 8.10.4 body has no `task_overdue`, no `task_backpressure`, no `total_errors` on a claim and no error or timeout
counters on a run. The `delay` histogram of `task_run` has 10 s buckets in seconds, the claim `duration` histogram 100 ms buckets in milliseconds.

**Redaction.** On 9.6.0 a caller without the `monitor` cluster privilege (or `manage_taskManager`) gets 200 with the whole
answer but `by_type` empty while `overall.total` is above 0 (`task_manager_metrics.redacted.9.6.0.json`). `capture.sh`'s
`redacted` state creates four users and prints what each gets (`by_type` entries, `overall.total`):

| user | roles | 8.10.4 | 9.6.0 |
|---|---|---|---|
| no role | none | 27 entries, 29 | 0 entries, 82 (redacted) |
| `rmc` | `remote_monitoring_collector` | 27, 29 | 71, 82 |
| `mu` | `monitoring_user` | 27, 29 | 0, 82 (redacted) |
| `both` | both roles | 27, 29 | 71, 82 |

Redaction therefore exists from 9.6.0 only: the 8.10.4 answer is complete for a user with no role at all, so no
`redacted` file was stored for it. The `elastic` user is not redacted.

## Where a field first appears

`process.event_loop_utilization` of `/api/stats` is absent from the 8.0.1 and 8.7.1
captures and present in 8.8.2 and 9.6.0. `elasticsearch_client.total_queued_requests` is
absent from 8.0.1 and present from 8.7.1.

## Missing

- **`status.unauthorized` on 9.x** (`/api/status` answering 401). It cannot be
  produced: on 9.6.0 every unauthenticated or badly authenticated request gets the 200
  answer above. The 401 of 9.x is `stats.unauthorized.9.6.0.json`.
- **A 503 `/api/status` that carries the full status document** (`uuid`, `version`,
  plugins). Not produced: stopping Elasticsearch gives the bodies above, and a poll of
  `/api/status` from the start of each Kibana found none either (8.x answered 503 with the
  plain text `Kibana server is not ready yet` before the first 200, 9.6.0 with
  `{"status":{"overall":{"level":"unavailable"}}}`). A 503 caused by another
  unavailable service while the license is still readable was not tried.
- **Kibana 8.3 and other 9.x minors.** This slice captures 8.0, 8.7, 8.8
  (healthy only), 8.9.2 (the utilization only), 8.10.4 and 8.19.9 (the metrics only) and one 9.x; add versions with `capture.sh`.
- **`/api/stats` with Elasticsearch stopped.** Not stored.
- **Non-JSON answers**, such as the plain text above. The script stores JSON only.
- **`monitoring_collection` on 8.0.1.** Not requested: the metricsets that read it start at
  8.3.
- **Non-zero rule, action and overdue values.** Every capture is from a Kibana with no rules.
- **A Task Manager metrics answer with a rollup type, a type with a `.` (written `__`), errors or timeouts.** Every
  capture is from a Kibana that ran only its own housekeeping tasks, with no rule and no error. Tests derive such bodies
  from the real ones in memory.
- **A redacted metrics answer on 8.x**: redaction exists from 9.6.0 (see above).
- **More than one `ui` body for the metrics**, and an answer from a Kibana 8.11 to 8.14, 8.15 to 9.1 or 9.2 to 9.5.
  Only 8.10.4, 8.19.9 and 9.6.0 are stored for `healthy`.
- **The `ece.component` of a real deployment.** The role captures set `node.roles` only.

## Adding or refreshing a capture

Needs `docker`, `curl`, `jq` and `openssl`. From this directory:

```
./capture.sh 9.6.0:healthy,unauthorized,degraded,alerting,task_manager_btu
./capture.sh 9.6.0:roles   # not together with degraded
./capture.sh 9.6.0:task_manager_metrics,redacted
```

`capture.sh` starts an Elasticsearch and a Kibana container of the version, with names
starting `kibana-ech-e0-` on a network of its own and the ports 127.0.0.1:19200 and
127.0.0.1:15601, writes the files next to itself and removes what it started. The
state list defaults to `healthy,degraded`. `alerting` and `task_manager_btu` store the endpoints of
the `ENDPOINTS` table of the script with that state, each from the first version that serves it,
and are states of their own so that they can be run on a version whose other files already exist:
running a state again rewrites its files, so a new endpoint gets a state of its own. `task_manager_metrics`
stores the metrics files of the `ENDPOINTS` table, `redacted` creates users `kibana-ech-e0-norole`, `-rmc`, `-mu` and `-both` (random passwords, never written down), prints what each gets and stores `task_manager_metrics.redacted.<v>.json` only when the user with no role gets an empty `by_type`, and `roles`
writes the Task Manager files of the two node roles. The passwords and keys are random for each
run and never written down. A state that does not answer with its expected HTTP status
fails the run and writes no file for it. Add the new lines to the tables above.
