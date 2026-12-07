## 9.6.0 [beats-release-notes-9.6.0]

_This release also includes: [Breaking changes](/release-notes/breaking-changes.md#beats-9.6.0-breaking-changes)._


### Features and enhancements [beats-9.6.0-features-enhancements]


**All**

* Introduce idempotent producer support for Kafka output via `idempotent` config.  
* Add workload-identity-issuer mTLS token exchange for agentless identity federation.  

  Beats running in agentless deployments with `use_cloud_connectors` enabled now exchange a controller-provisioned mTLS client certificate for a short-lived JWT at the workload-identity-issuer `POST /token` endpoint and present it directly to the customer&#39;s AWS role via `sts:AssumeRoleWithWebIdentity`, replacing the legacy cloud-connector token-file flow. The new path activates when the `WORKLOAD_IDENTITY_ISSUER_URL` environment variable is set; the legacy IRSA and OIDC paths are retained as fallbacks during rollout. AWS only — Azure and GCP identity federation keep their existing flows.
  
* Add the Elastic Agent tags to the tags field of events.  

  Beats that run under Elastic Agent now add the agent tags to the tags field of every event.
* Add `image_metadata_source` option to `add_kubernetes_metadata` to report the container image from the pod spec instead of the container status.  
* Add max_object_depth to decode_json_fields to keep deeply nested JSON as strings.  

  The max_depth option of decode_json_fields only limits how many times JSON-encoded strings are decoded; it never limited nested objects. The new max_object_depth option stores objects and arrays nested deeper than the given level as JSON strings, which prevents mapping explosions from deeply nested input. The documentation for max_depth now describes its behaviour.
  
* Stop beat receivers from collecting process-wide system metrics once per receiver.  
* Coalesce bursts of input status changes in beat receivers into one status report.  

  Every status change of an input made a beat receiver report the status of all its inputs to the collector, so starting many inputs in one receiver, like thousands of Heartbeat monitors, took time quadratic in the number of inputs. A change after a quiet period of 500ms is still reported right away, and changes within that period are reported together at its end.
  
* Allocate output send-latency reservoirs lazily to reduce per-instance memory.  

  The write.latency and write.latency_delta reservoirs are now allocated on the first reported latency instead of when the output stats are created.

**Filebeat**

* Add sticky partition rebalance strategy to Kafka input. [#50900](https://github.com/elastic/beats/pull/50900) 
* Filestream uses less memory and fewer goroutines when harvesting many files.  
* Make file scanning in the filestream input faster and lighter on memory.  [#48686](https://github.com/elastic/beats/issues/48686)

  The filestream input now finds the files matching your &#34;paths&#34; by walking each directory only once and skipping excluded files as it goes, instead of first listing every match and applying &#34;exclude_files&#34; afterwards. When the paths match many files — for example a broad &#34;**&#34; pattern, or an &#34;exclude_files&#34; list that drops most of the matches — each scan uses roughly 60-90% less time and memory. The set of files that get ingested does not change.
  
* Remove the multiline timeout read-ahead goroutine in favor of a synchronous read deadline.  

  The multiline TimeoutReader no longer spawns a background read-ahead goroutine to enforce multiline.timeout. It now bounds the wait synchronously via a new reader.DeadlineSetter capability that delegates down the reader/parser chain to the source (the log input, journald, and kafka), which bounds its own blocking read and returns reader.ErrReadDeadline when the deadline elapses. Sources whose reads never block indefinitely are read directly, as there is no unbounded wait to bound: the filestream reader yields at end of data, and awss3&#39;s object reads are finite. This removes a lock-step goroutine ping-pong that spent ~82% of multiline CPU parking and waking threads, cutting multiline read-path CPU and latency with no change in behavior. Per-source deadline timers are reused to keep the read path allocation-free.
  
* Reduce allocations per event in filestream by normalizing event fields in place.  
* Reduce memory usage when multiple Filestream inputs run in the same process by sharing one harvester scheduler.  
* Open a cursor input&#39;s registry store only when an input of that type runs.  

  Filebeat opened a registry store and started a registry cleanup goroutine for every registered cursor input type at startup, whether or not any input of that type was configured. A Beat collecting a single input therefore carried nine open stores and nine idle goroutines for input types it never ran. Both are now created when the first input of that type is configured.
  A registry that cannot be opened is now reported when the input starts rather than when Filebeat starts, so it fails only the inputs that need it instead of the whole Beat.
  
* Add multi-record coalescing mode to auditd filestream parser.  

  The auditd filestream parser now supports a &#34;coalesce&#34; mode that groups related audit records by sequence number using go-libaudit&#39;s Reassembler and produces compound events via aucoalesce.CoalesceMessages. The output uses the auditd.data.* namespace (matching the auditd_manager integration) and populates ECS root fields (process.*, user.*, event.*, file.*). This enables detection rules that require compound-event fields to target the auditd integration alongside auditd_manager.
  
* Reduce the allocations Filebeat makes per file when scanning with fingerprint file identity.  
* Add Box JWT server authentication as an auth.oauth2.provider option for the CEL input.  
* Cache directory listings across filestream inputs sharing the same base directory.  [#53130](https://github.com/elastic/beats/issues/53130)
* Upgrade CEL mito extensions to version v1.28.0.  
* Lower filestream CPU and memory overhead by removing three goroutines per input, most noticeable with many inputs or large first scans.  
* Filebeat no longer reads the registry or runs the registrar when only filestream and other non-legacy inputs are configured, reducing startup work and resource use.  

**Filebeat, packetbeat, winlogbeat**

* Respect setup.pipelines.enabled when loading ingest pipelines during normal Beat publishing.  

**Heartbeat**

* Add new `api` monitor type for synthetics multi-step API journeys.  

  Heartbeat now recognizes `monitor.type: api`, a new synthetics-driven
  monitor type that runs multi-step API checks via Playwright&#39;s
  `APIRequestContext` without launching Chromium. API monitors share the
  synthexec runtime with browser monitors but skip browser-only CLI
  flags (`--sandbox`, `--screenshots`, `--throttling`) and emit network
  events to a dedicated `synthetics.api.network` dataset. Requires
  `@elastic/synthetics &gt;= 1.25.0`, which introduces the `apiJourney(...)`
  DSL.
  
* Add Kerberos (SPNEGO/Negotiate) and NTLM authentication to Heartbeat HTTP monitors.  

  Lightweight HTTP monitors can now authenticate against endpoints protected by Integrated Windows Authentication. Configure a `kerberos` block or an `ntlm` block (username/password/domain, and an optional `workstation`). Either block may also be a base64-encoded YAML/JSON string of the same object, which Heartbeat decodes. Only one of basic, kerberos, or ntlm may be enabled per monitor. Kerberos needs an agent that can reach the KDC. Neither scheme is available in FIPS builds.
  
* Resolve HashiCorp Vault secret references in Heartbeat monitor configurations.  [#52677](https://github.com/elastic/beats/issues/52677)

  Monitors can reference secrets as `vault://&lt;path&gt;#&lt;field&gt;`, with the Vault connection set in the new `secret_stores` setting (token or AppRole auth). Secrets are resolved on each run and cached for up to 5 minutes, so rotated secrets are picked up automatically. If Vault is unavailable, the monitor is reported down.
  
* Pass synthetics monitor context to the runner for APM cross-linking.  [#595](https://github.com/elastic/synthetics/pull/595)

  Inject the monitor id, type, location and execution trace id as environment variables (ELASTIC_SYNTHETICS_*) when spawning the @elastic/synthetics runner, so its APM plugin can cross-link synthetics journey executions with the APM data of the traced application. The trace id is the monitor.check_group of the current attempt, so it matches the value published on the heartbeat documents.
  
* Allow browser monitors to bypass certificate errors for configured SPKIs.  
* Let heartbeat receivers share a scheduler via the `scheduler_group` setting.  [#16283](https://github.com/elastic/elastic-agent/issues/16283)

  A Heartbeat process has exactly one scheduler, so `heartbeat.scheduler.limit`,
  `heartbeat.jobs.&lt;type&gt;.limit` and the `SYNTHETICS_LIMIT_&lt;TYPE&gt;` environment
  variables bound the concurrency of every monitor it runs. A collector, on the
  other hand, hosts one Heartbeat instance per heartbeat receiver, and each of
  them builds its own scheduler, so those settings only bound a single receiver.
  
  Heartbeat receivers now share one scheduler, and therefore one set of
  concurrency limits, per `scheduler_group`. The new setting defaults to the
  empty group, shared by every heartbeat receiver in the collector, which
  lets a set of receivers reproduce the limits of the single Heartbeat process
  they were split out of. Receivers can be given different groups to keep their
  limits separate.
  
  The scheduler of a group is configured by the first receiver of the group to
  start. Conflicting scheduler and job limits of later receivers are logged and
  ignored.
  
  `heartbeat.run_once` is not supported by the heartbeat receiver, and is now
  rejected when the collector configuration is loaded.
  
* Support named connections in Heartbeat secret stores.  [#53868](https://github.com/elastic/beats/issues/53868)

  Each `secret_stores` entry has a required `name`, and references select it as `vault://&lt;name&gt;@&lt;path&gt;#&lt;field&gt;`. This allows several Vault connections in one monitor.
  
* Remove resolved secret store values from Heartbeat monitor events, errors and logs.  [#52677](https://github.com/elastic/beats/issues/52677)

  Secrets that Heartbeat resolves from secret stores, such as HashiCorp Vault, are replaced with `&lt;hidden&gt;` in the events and errors of the monitor, for example in `url.full`, `error.message` or `error.stack_trace`, and in the log lines the monitor writes, including the output of the browser runner. Common percent-encoded and JSON-escaped forms, and each line of multi-line values, are replaced too. Event fields whose whole value is a secret, such as `monitor.ip`, are left out.
  
* Add allowed_hosts to restrict where Heartbeat secret store connections send secrets.  [#53903](https://github.com/elastic/beats/issues/53903)

  A `secret_stores` entry with `allowed_hosts` can only be used by http, tcp, and icmp monitors whose targets and proxies are all on the list, and that don&#39;t follow redirects. Other monitors that reference the connection don&#39;t run and report down.
  
* Let the Heartbeat receiver take its monitors from Elastic Agent over the control protocol, so monitor changes don&#39;t recreate the receiver.  
* Reduce memory allocated by each Heartbeat HTTP check.  

  Reading the response body of an HTTP check allocated two 32 KiB copy buffers
  on every run, however small the body was. Heartbeat now reuses a pooled
  buffer, which cuts the memory allocated by an HTTP check by more than half
  and lowers garbage collection pressure when many monitors run, for example
  when each monitor runs as its own Elastic Agent stream.
  
* Reduce Heartbeat idle resource usage by not spawning a goroutine to wait for shutdown.  

  Outside of run_once mode Heartbeat waited for shutdown through a helper that
  spawned a goroutine and a channel per instance. It now blocks directly on the
  shutdown channel, lowering the idle footprint of each Heartbeat instance, which
  matters when many are run as receivers in the Elastic Agent OTel collector.
  

**Libbeat**

* Wire shutdown_timeout to the publisher pipeline drain deadline on beat shutdown.  

  Previously the shutdown_timeout config key was only used to bound the beater
  watchdog; the publisher pipeline always drained with a fixed 1s deadline
  regardless. The pipeline now uses shutdown_timeout as the Disconnect deadline,
  so beats that read a bounded input (e.g. packetbeat replaying a pcap file) can
  ensure the last batch is delivered before the process exits.
  
* Enable Kafka SASL SCRAM-SHA-256/512 in FIPS builds.  

  github.com/xdg-go/scram v1.2.0 uses the Go standard library crypto/pbkdf2
  package on Go 1.24&#43;, which is inside the certified Go Cryptographic Module
  boundary (GOFIPS140=v1.0.0, CMVP #5247). The custom PBKDF2 implementation
  that originally required disabling SCRAM in FIPS builds (PR #43062) is no
  longer used when building with Go 1.24 or later, which is the minimum required
  version for this module.
  

**Metricbeat**

* Identify each azure/billing fetch and the queried scope on every event.  [#36500](https://github.com/elastic/beats/issues/36500)

  The azure/billing metricset re-fetches whole days on every run, and the Azure Usage Details API does not give individual rows a unique identifier, so consumers that want the latest complete snapshot of a day could not tell one run&#39;s rows apart from the previous run&#39;s. Every usage detail and forecast event of a run now carries the same `azure.billing.fetch_id` and the same `@timestamp` (the run&#39;s reference time, instead of a per-event clock reading), so a run can be identified exactly. Every event also carries `azure.billing.scope`, the subscription, department, or billing account the data was queried for; forecast events previously only carried the configured subscription ID, which is the same for policies that query different departments or billing accounts.
  
* Add system.process.memory.footprint on macOS, matching the memory value shown by top and Activity Monitor.  [#20924](https://github.com/elastic/integrations/issues/20924)
* Exclude version conflicts from index_failed in the AutoOps ES module.  [#54950](https://github.com/elastic/beats/issues/54950)

  Elasticsearch 8.18&#43; reports indexing.index_failed_due_to_version_conflict as a subset of indexing.index_failed.
  The node_stats and cat_shards metricsets now report index_failed minus that subset, so expected optimistic-concurrency conflicts are no longer counted as indexing failures.
  Older versions, which do not report the subset, are unchanged.
  
* Collect cluster.routing.use_adaptive_replica_selection in the autoops_es cluster_settings metricset.  

**Osquerybeat**

* Add support for loading customer-managed osquery extensions via `elastic_options.extensions`.  

  osquerybeat can now autoload customer-managed osquery extensions configured through `osquery.elastic_options.extensions.paths`. Each entry may be a directory (scanned for extension binaries), a specific extension binary file, or a glob pattern; resolved binaries on the endpoint (never copied into the Elastic Agent install directory) are appended to the runtime autoload file after the mandatory Elastic extension. Symlinks are rejected for security. Missing, non-executable, or unsafe binaries are skipped and logged without aborting osqueryd. Optional `timeout` and `require` settings map to osquery&#39;s `extensions_timeout` and `extensions_require`. Discovered/loaded extensions are reported in the `osquery_extensions` agent diagnostics and in the `osqueryd.extensions.loaded`/`osqueryd.extensions.skipped` monitoring metrics. These extensions are not supported by Elastic.
  

**Winlogbeat, filebeat**

* Apply ignore_older, event_id, level and provider filters to Windows events before rendering the event data and message.  

  Winlogbeat event logs and the Filebeat winlog input render only the system
  properties of an event before applying the ignore_older, event_id, level and
  provider filters. Events that do not match skip the rendering of event data
  and message formatting, which roughly quarters the time spent on them. This
  mainly speeds up the first read of a large channel when ignore_older is set,
  and channels where most events are filtered out. Checkpointing is unchanged;
  filtered events still advance the bookmark.
  


### Fixes [beats-9.6.0-fixes]


**All**

* Fix excessive memory usage when many inputs use the same processor configuration.  [#50376](https://github.com/elastic/beats/issues/50376)

  Memory usage and goroutine count no longer grow with the number of log files when inputs use processors such as add_kubernetes_metadata, for example filestream collecting container logs.
  
* Fix beat receivers keeping the status of inputs that were removed from their configuration.  
* Fix &#34;specify and additional path&#34; typo in the shipped config comments.  

**Auditbeat**

* Restore executable import file parser fields that do not use MD5 in FIPS builds of the file_integrity module.  

  The imports, imports_names_entropy, imports_names_var_entropy, go_imports,
  go_imports_names_entropy and go_imports_names_var_entropy file_parsers fields
  are now available in FIPS builds. The MD5-based import_hash, imphash, symhash
  and go_import_hash fields remain unavailable in FIPS builds.
  
* Fix go_imports_names_var_entropy not being populated when requested in file_integrity file_parsers.  
* Fix go_stripped not being populated for non-Go executables when Go symbol fields are also requested.  
* Fix the file_integrity reference configuration and docs for FIPS builds.  

  The reference configuration and the module docs set hash_types to sha1,
  which FIPS builds do not support, so using them in a FIPS build stopped
  the module from starting. hash_types is now commented out in the
  reference configuration and the docs example, and the docs state that
  the default is sha1 in standard builds and sha256 in FIPS builds. The
  default itself does not change.
  
* Fix the executable file parsers for Windows executables built with Go 1.26 or later.  

  Analysing a Windows executable built with Go 1.26 or later when the
  go_stripped field was requested caused a panic in the executable file
  parser, which was reported as an error and left go_stripped unset. The
  toutoumomoma library is updated to a version that handles these files.
  

**Beats**

* Bump google.golang.org/grpc to v1.83.2 to remediate CVE-2026-84445 (DoS via missing :authority and Host headers in gRPC requests).  

**Filebeat**

* Prevent filestream from re-ingesting files when the scanner cannot read paths. [#51694](https://github.com/elastic/beats/pull/51694) [#51766](https://github.com/elastic/beats/issues/51766)

  When the filestream scanner could not read a directory or open a file because of file-descriptor exhaustion or a permission error, those were treated as deleted. With clean_removed enabled (the default) their registry state was removed, so once file descriptors freed up the files were rediscovered and re-ingested from the beginning, duplicating data. The scanner now distinguishes &#34;could not observe this path&#34; from &#34;this path is gone&#34;: removal detection is postponed for files under paths it could not read, so their offsets are  preserved and they resume instead of being re-ingested. A new scan_errors metric reports how many paths a scan could not observe.
  
* Include log.file.fingerprint when growing files reach the fingerprint threshold.  [#51807](https://github.com/elastic/beats/issues/51807)

  With `file_identity.fingerprint.growing` and `include_file_fingerprint` enabled, events
  include `log.file.fingerprint` after the scanner completes the fingerprint.
  Previously, a file opened below the threshold omitted the field until its reader
  restarted.
  
* Reduce memory usage when running inputs with state (cel, httpjson, gcs, azureblobstorage, and others) as Beat receiver.  [#52793](https://github.com/elastic/beats/issues/52793)

  When Elastic Agent runs in OTel mode it starts one Beat receiver per input stream. Cursor-based inputs (cel, httpjson, gcs, azureblobstorage, and others) each opened their own copy of the registry state table and their own cleanup goroutine, even when multiple receivers shared the same registry backend. This caused the full cursor state to be loaded into memory once per receiver, with memory use growing linearly with the number of streams.
  Cursor inputs now share a single in-memory state table and cleaner per registry backend, the same approach already used by filestream since #52326. Memory use is now constant with respect to the number of receivers sharing a backend.
  
* Prevent filestream re-ingesting a file renamed while a scan is in progress.  [#53193](https://github.com/elastic/beats/issues/53193)
* Fix Log input file re-ingestion after restart when multiple inputs run in Otel mode.  

  When multiple Log inputs used the same registry, each registrar loaded every log input state and rewrote all of them on every flush. A registrar could therefore persist a stale offset for a file harvested by another Log input, causing events to be ingested again after restart. Log inputs that use the same registry now share a single registrar. Overlapping Log input paths remain unsupported and still duplicate events, and a warning is now logged when receivers sharing a registry read the same file.
* Fix CEL input requests failing when a followed redirect response has a body, and add redirect.follow.  [#133](https://github.com/elastic/mito/issues/133)

  Following a redirect caused the request to fail with &#34;http: read on closed response body&#34; because the CEL library tried to read the body of the intermediate redirect response, which the HTTP client had already closed. The library no longer reads it. A new resource.redirect.follow option, which defaults to true, can be set to false to return redirect responses to the CEL program instead of following them.
  
* Update mito to v1.28.2, fixing lost errors in the CEL lazy stream decoders.  
* Fix entity analytics minimal-state enrichment, retries, timeouts and config checks.  

  With use_minimal_state, Entra ID MFA and sign-in activity are published
  under azure_ad.mfa and azure_ad.signInActivity, where the integration
  reads them. Okta retries transient request failures, and a sync that
  could not collect some enrichment is kept and reported as degraded.
  Active Directory LDAP requests time out after three minutes, and
  searches are paged with 500 records by default. Invalid Okta, Jamf and
  Active Directory settings are rejected at startup, and okta_domain may
  start with https://.
  
* Fix Filebeat Kafka input panic when expand_event_list_from_field yields no events.  [#36684](https://github.com/elastic/beats/issues/36684)

  When `expand_event_list_from_field` was configured and a Kafka message
  expanded to zero events (for example, an empty list, a missing or non-array
  field, or invalid JSON), Filebeat panicked and failed to advance past the
  message, causing a crash loop on restart. Filebeat now skips these messages so
  ingestion continues normally.
  
* Retry failed full syncs and recover sync panics in legacy entity analytics providers.  
* Fix the CEL input cutting HTTP header values longer than 1024 bytes.  

  The CEL input&#39;s OpenTelemetry tracing cuts HTTP header values longer than
  1024 bytes to record them as span attributes, but it also cut them in the
  real request and response. This happened even when trace export was not
  enabled. Requests were sent with those headers cut, CEL programs saw cut
  response headers, and redirects to a URL longer than 1024 bytes were
  followed to the cut URL. For example, a pre-signed download URL lost the end
  of its token and the download failed with a 403 error. Header values are now
  cut only in the span attributes.
  

**Heartbeat**

* Require verified HTTPS for remote Heartbeat Vault secret stores.  [#54397](https://github.com/elastic/beats/issues/54397)

  Heartbeat now enforces the same HTTPS requirement as Kibana for non-loopback Vault secret store addresses. Remote connections must use HTTPS with certificate and hostname verification. To trust a private CA, configure `ssl.certificate_authorities` instead of weakening verification.
  
* Evict unused Heartbeat secret stores and revoke Vault AppRole tokens on removal or shutdown.  [#54400](https://github.com/elastic/beats/issues/54400)

  Heartbeat now reference-counts cached secret store connections and evicts them when no configured monitor references them anymore, clearing cached secrets and credentials from memory. For HashiCorp Vault AppRole connections, Heartbeat also revokes the acquired client token via `auth/token/revoke-self` on eviction and shutdown. User-supplied static tokens are not revoked.
  
* Preserve dotted keys in browser monitor params.  [#51685](https://github.com/elastic/beats/issues/51685)
* Prevent Synthetics monitor state from resetting after Elastic Agent restarts in Otel mode.  [#16284](https://github.com/elastic/elastic-agent/issues/16284)
* Heartbeat otel receiver: preserve literal dotted keys in browser monitor params.  [#16285](https://github.com/elastic/elastic-agent/issues/16285)
* Keep the Heartbeat OTel receiver running the valid monitors when one monitor config is invalid.  
* Update browser monitors in place when only their params change in the Heartbeat OTel receiver.  
* Let the Heartbeat OTel receiver recover once a failed monitor is fixed or removed.  

  A monitor that couldn&#39;t be created made the Heartbeat receiver report a permanent error, which the collector never lets a component leave. When the monitor was then fixed or removed through heartbeat.config.monitors, the receiver kept reporting the old error and stale monitor statuses. A failed monitor is now reported as a recoverable error of the receiver; the monitor itself is still reported as failed.
  
* Fix the Heartbeat BEAT_SETUID_AS errors to report the requested user name on lookup failure and the GID on GID parse failure.  

**Libbeat**

* Redact list values under sensitive keys, such as `tokens`, in diagnostics.  

  `pkg/redact` replaced string values under keys like `token` or `password` with
  `REDACTED`, but for list values it only removed credentials embedded in URLs.
  A setting such as `bearertokenauth.tokens: [a, b]` was therefore written to
  diagnostics in plain text. Every non-map item of a list under a sensitive key
  is now redacted, and map items are still redacted recursively. `[]string`
  values, which were previously skipped entirely, are handled the same way.
  
* Fix UID/GID name resolution and user field key mapping in filestream auditd coalescing parser.  
* Populate auditd.messages and message field in filestream auditd coalescing parser so preserve_original_event works.  

**Metricbeat**

* Fix a slice bounds panic in the openmetrics label key prefix remover when the prefix is shorter than six characters.  [#51183](https://github.com/elastic/beats/issues/51183)
* Stop the system and linux modules from setting HOST_PROC, HOST_SYS and HOST_ETC process-wide when hostfs is set.  [#17936](https://github.com/elastic/elastic-agent/issues/17936)

**Osquerybeat**

* Bound the osqueryd startup check and report startup failures through Elastic Agent.  

  osquerybeat now bounds the osqueryd --version startup check (default 15s) so a hung validation cannot leave the unit stuck in STARTING. The deadline is configurable via `osquery.elastic_options.check_timeout` (Go duration, for example `30s`).
  
* Stop scheduled query profiling from stalling osquery scheduled results.  [#53697](https://github.com/elastic/beats/issues/53697)

  Scheduled query profiles are now collected outside osqueryd&#39;s logger callback, so the osquery_schedule query no longer deadlocks on osqueryd&#39;s schedule mutex. Profiles are published best effort through the scheduled results queue, which drops queued profiles before results when it is full. Scheduled query profile documents are now actually published, so ingest volume rises where profiling is enabled. Scheduled profiles carry the new fields schedule_id and schedule_execution_count. Profiles can be published before or after their result, and their @timestamp is the collection time. New counters under osquerybeat.scheduled_query_profiles report collected, failed and dropped profiles.
* Publish RRULE-scheduled osquery results and scheduled profiles through the scheduled queue.  

  RRULE-scheduled query runs and scheduled query profiles are now published through the bounded scheduled results queue, like native scheduled results, so a slow output no longer blocks the RRULE scheduler and profiles are dropped before results when the queue is full. A queued RRULE run is published only while the policy still routes its query to the same namespace with the same SQL. An RRULE query that the active policy does not route is no longer run and published to the default namespace; it is skipped and counted as stale under osquerybeat.publishing.scheduled.
* Bound how long an osquery live query waits for a slow output.  

  Osquerybeat now publishes live query results from its own worker and clients. A live query waits up to osquery.elastic_options.publishing.live.timeout (default 60s), counted from when the query returns, for its rows to be handed to the output; rows not handed over by then are skipped and the action reports the partial count with an error, instead of holding the action, and osqueryd re-registration, until the output recovers. Action responses are published by the same worker after the action&#39;s rows. Drops are counted under osquerybeat.publishing.live. See x-pack/osquerybeat/docs/publishing.md.
* Fix a table in both disable_tables and enable_tables staying disabled in osquerybeat.  

  When osquerybeat combined the disable_tables and enable_tables flags with its
  default disabled tables, a comparison typo let the raw disable_tables value
  through. It was normally replaced afterwards, but it stayed when every disabled
  table was also enabled, so a table named in both flags remained disabled.
  enable_tables now takes precedence in that case, as it already did in the others.
  

**Packetbeat**

* Limit nesting depth in the Packetbeat Thrift parser.  

  The Thrift parser followed nested structs, lists, sets and maps without
  limit. A stream with very deep nesting could overflow the stack,
  which is a fatal error that terminated Packetbeat. Messages containing
  values nested more than 64 levels deep are now dropped.
  
* Limit array nesting depth in the Packetbeat Redis parser.  

  The Redis parser recurred once for each level of array nesting with no limit.
  A stream of deeply nested arrays could overflow the stack, which is a fatal
  error that stops the whole Packetbeat process. The parser now rejects
  messages that nest arrays more than 32 levels deep.
  

