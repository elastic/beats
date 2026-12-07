## 9.6.0 [beats-release-notes-9.6.0]

_This release also includes: [Breaking changes](/release-notes/breaking-changes.md#beats-9.6.0-breaking-changes)._


### Features and enhancements [beats-9.6.0-features-enhancements]


**All**

* Introduce idempotent producer support for the Kafka output through the `idempotent` configuration option. 
* Add workload-identity-issuer mTLS token exchange for AWS identity federation in managed integration deployments. 
* Add the Elastic Agent tags to the `tags` field of events when Beats run under Elastic Agent. 
* Add `image_metadata_source` option to `add_kubernetes_metadata` to report the container image from the pod spec instead of the container status. 
* Add `max_object_depth` to `decode_json_fields` to keep deeply nested JSON as strings and prevent mapping explosions. 
* Stop Beat receivers from collecting process-wide system metrics once per receiver. 
* Coalesce bursts of input status changes in Beat receivers into one status report. 
* Allocate the output send-latency reservoirs lazily to reduce per-instance memory. 

**Filebeat**

* Add the sticky partition rebalance strategy to the Kafka input. 
* Reduce memory usage and goroutine count in the filestream input when harvesting many files. 
* Make file scanning in the filestream input faster and lighter on memory by walking each directory only once and applying `exclude_files` during the walk. [#48686](https://github.com/elastic/beats/issues/48686)
* Remove the multiline timeout read-ahead goroutine in favor of a synchronous read deadline, which reduces CPU usage and latency when reading multiline events. 
* Reduce allocations per event in the filestream input by normalizing event fields in place. 
* Reduce memory usage when multiple filestream inputs run in the same process by sharing one harvester scheduler. 
* Open the registry store of a cursor input only when an input of that type runs, so a registry that can't be opened fails only the inputs that need it instead of the whole Beat. 
* Add a multi-record coalescing mode to the filestream `auditd` parser that groups related audit records into compound events. 
* Reduce the allocations Filebeat makes per file when scanning with the `fingerprint` file identity. 
* Add Box JWT server authentication as an `auth.oauth2.provider` option for the CEL input. 
* Cache directory listings across filestream inputs that share the same base directory. [#53130](https://github.com/elastic/beats/issues/53130)
* Upgrade the CEL mito extensions to v1.28.0. 
* Lower the CPU and memory overhead of the filestream input by removing three goroutines per input, most noticeable with many inputs or large first scans. 
* Stop reading the registry and running the registrar when only filestream and other non-legacy inputs are configured, which reduces startup work and resource use. 

**Filebeat, Packetbeat, Winlogbeat**

* Respect `setup.pipelines.enabled` when loading ingest pipelines during normal Beat publishing. 

**Heartbeat**

* Add a new `api` monitor type for synthetics multi-step API journeys that runs without launching Chromium. Requires `@elastic/synthetics` 1.25.0 or later. 
* Add Kerberos (SPNEGO/Negotiate) and NTLM authentication to Heartbeat HTTP monitors. Neither is available in FIPS builds. 
* Resolve HashiCorp Vault secret references, such as `vault://<path>#<field>`, in Heartbeat monitor configurations. Configure the Vault connection in the new `secret_stores` setting. [#52677](https://github.com/elastic/beats/issues/52677)
* Pass the synthetics monitor context to the runner as `ELASTIC_SYNTHETICS_*` environment variables for APM cross-linking. [#595](https://github.com/elastic/synthetics/pull/595)
* Allow browser monitors to bypass certificate errors for configured SPKIs. 
* Let Heartbeat receivers share a scheduler, and its concurrency limits, through the `scheduler_group` setting. The Heartbeat receiver now rejects `heartbeat.run_once` when the collector configuration is loaded. [#16283](https://github.com/elastic/elastic-agent/issues/16283)
* Support named connections in Heartbeat secret stores, referenced as `vault://<name>@<path>#<field>`. [#53868](https://github.com/elastic/beats/issues/53868)
* Remove resolved secret store values from Heartbeat monitor events, errors and logs.  [#52677](https://github.com/elastic/beats/issues/52677)

  Secrets that Heartbeat resolves from secret stores, such as HashiCorp Vault, are replaced with `&lt;hidden&gt;` in the events and errors of the monitor, for example in `url.full`, `error.message` or `error.stack_trace`, and in the log lines the monitor writes, including the output of the browser runner. Common percent-encoded and JSON-escaped forms, and each line of multi-line values, are replaced too. Event fields whose whole value is a secret, such as `monitor.ip`, are left out.
* Add `allowed_hosts` to restrict where Heartbeat secret store connections send secrets. [#53903](https://github.com/elastic/beats/issues/53903)
* Let the Heartbeat receiver take its monitors from Elastic Agent over the control protocol, so monitor changes don't recreate the receiver. 
* Reduce memory allocated by each Heartbeat HTTP check by reusing a pooled buffer when reading the response body. 
* Reduce Heartbeat idle resource usage by not spawning a goroutine to wait for shutdown.  

  Outside of run_once mode Heartbeat waited for shutdown through a helper that
  spawned a goroutine and a channel per instance. It now blocks directly on the
  shutdown channel, lowering the idle footprint of each Heartbeat instance, which
  matters when many are run as receivers in the Elastic Agent OTel collector.

**Libbeat**

* Use `shutdown_timeout` as the publisher pipeline drain deadline when a Beat shuts down, instead of a fixed 1 second, so Beats that read a bounded input, for example Packetbeat replaying a pcap file, deliver the last batch before the process exits. 
* Enable Kafka SASL SCRAM-SHA-256/512 in FIPS builds. 

**Metricbeat**

* Add the `azure.billing.fetch_id` and `azure.billing.scope` fields to every `azure/billing` event to identify each fetch and the scope that was queried, and use one shared `@timestamp` for all events of a fetch. [#36500](https://github.com/elastic/beats/issues/36500)
* Add `system.process.memory.footprint` on macOS, matching the memory value shown by `top` and Activity Monitor. [#20924](https://github.com/elastic/integrations/issues/20924)
* Exclude version conflicts from index_failed in the AutoOps ES module.  [#54950](https://github.com/elastic/beats/issues/54950)

  Elasticsearch 8.18&#43; reports indexing.index_failed_due_to_version_conflict as a subset of indexing.index_failed.
  The node_stats and cat_shards metricsets now report index_failed minus that subset, so expected optimistic-concurrency conflicts are no longer counted as indexing failures.
  Older versions, which do not report the subset, are unchanged.
* Collect cluster.routing.use_adaptive_replica_selection in the autoops_es cluster_settings metricset.  

**Osquerybeat**

* Add support for loading customer-managed Osquery extensions through `osquery.elastic_options.extensions`. Elastic doesn't support these extensions. 

**Winlogbeat, Filebeat**

* Apply the `ignore_older`, `event_id`, `level`, and `provider` filters to Windows events before rendering the event data and message, which speeds up reading channels where most events are filtered out. 


### Fixes [beats-9.6.0-fixes]


**All**

* Fix excessive memory usage when many inputs use the same processor configuration. [#50376](https://github.com/elastic/beats/issues/50376)
* Fix Beat receivers keeping the status of inputs that were removed from their configuration. 
* Fix &#34;specify and additional path&#34; typo in the shipped config comments.  
* Update `google.golang.org/grpc` to v1.83.2 to fix a denial-of-service vulnerability caused by gRPC requests that are missing the :authority or Host header. 

**Auditbeat**

* Restore the executable import file parser fields that don't use MD5 in FIPS builds of the `file_integrity` module. 
* Fix `go_imports_names_var_entropy` not being populated when requested in `file_integrity` `file_parsers`. 
* Fix `go_stripped` not being populated for non-Go executables when Go symbol fields are also requested. 
* Fix the `file_integrity` reference configuration and docs for FIPS builds, where setting `hash_types` to `sha1` stopped the module from starting. 
* Fix the executable file parsers for Windows executables built with Go 1.26 or later, which caused a panic when `go_stripped` was requested. 

**Filebeat**

* Prevent the filestream input from re-ingesting files when the scanner cannot read a path, for example because of file-descriptor exhaustion or permission errors, and add a `scan_errors` metric. [#51766](https://github.com/elastic/beats/issues/51766)
* Include `log.file.fingerprint` when growing files reach the fingerprint threshold. [#51807](https://github.com/elastic/beats/issues/51807)
* Reduce memory usage when running inputs with state (`cel`, `httpjson`, `gcs`, `azure-blob-storage`, and others) as Beat receivers by sharing one in-memory state table and cleaner per registry backend. [#52793](https://github.com/elastic/beats/issues/52793)
* Prevent the filestream input from re-ingesting a file that is renamed while a scan is in progress. [#53193](https://github.com/elastic/beats/issues/53193)
* Fix `log` input file re-ingestion after restart when multiple inputs run in OTel mode. Log inputs that use the same registry now share a single registrar. 
* Fix CEL input requests failing when a followed redirect response has a body, and add the `resource.redirect.follow` option. [#133](https://github.com/elastic/mito/issues/133)
* Update mito to v1.28.2 to fix lost errors in the CEL lazy stream decoders. 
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
* Fix UID/GID name resolution and user field key mapping in the filestream `auditd` coalescing parser. Add the `resolve_ids` option to turn name resolution off when reading logs from another host. 
* Add the `include_raw_message` option to the filestream `auditd` coalescing parser to populate the `auditd.messages` and `message` fields, so `preserve_original_event` works. 

**Heartbeat**

* Require verified HTTPS for remote Heartbeat Vault secret stores. To trust a private CA, configure `ssl.certificate_authorities`. [#54397](https://github.com/elastic/beats/issues/54397)
* Evict unused Heartbeat secret stores and revoke Vault AppRole tokens on removal or shutdown.  [#54400](https://github.com/elastic/beats/issues/54400)

  Heartbeat now reference-counts cached secret store connections and evicts them when no configured monitor references them anymore, clearing cached secrets and credentials from memory. For HashiCorp Vault AppRole connections, Heartbeat also revokes the acquired client token via `auth/token/revoke-self` on eviction and shutdown. User-supplied static tokens are not revoked.
* Preserve dotted keys in browser monitor params. [#51685](https://github.com/elastic/beats/issues/51685)
* Prevent Synthetics monitor state from resetting after Elastic Agent restarts in OTel mode. [#16284](https://github.com/elastic/elastic-agent/issues/16284)
* Preserve literal dotted keys in browser monitor params in the Heartbeat OTel receiver. [#16285](https://github.com/elastic/elastic-agent/issues/16285)
* Keep the Heartbeat OTel receiver running the valid monitors when one monitor configuration is invalid. 
* Update browser monitors in place when only their params change in the Heartbeat OTel receiver. 
* Let the Heartbeat OTel receiver recover once a failed monitor is fixed or removed. 
* Fix the Heartbeat BEAT_SETUID_AS errors to report the requested user name on lookup failure and the GID on GID parse failure.  

**Libbeat**

* Redact list values under sensitive keys, such as `tokens`, in diagnostics.  

  `pkg/redact` replaced string values under keys like `token` or `password` with
  `REDACTED`, but for list values it only removed credentials embedded in URLs.
  A setting such as `bearertokenauth.tokens: [a, b]` was therefore written to
  diagnostics in plain text. Every non-map item of a list under a sensitive key
  is now redacted, and map items are still redacted recursively. `[]string`
  values, which were previously skipped entirely, are handled the same way.

**Metricbeat**

* Fix a slice bounds panic in the OpenMetrics label key prefix remover when the prefix is shorter than six characters. [#51183](https://github.com/elastic/beats/issues/51183)
* Stop the `system` and `linux` modules from setting `HOST_PROC`, `HOST_SYS`, and `HOST_ETC` process-wide when `hostfs` is set. [#17936](https://github.com/elastic/elastic-agent/issues/17936)

**Osquerybeat**

* Bound the `osqueryd` startup check (15s by default, configurable through `osquery.elastic_options.check_timeout`) and report startup failures through Elastic Agent. 
* Stop scheduled query profiling from stalling Osquery scheduled results. Scheduled query profile documents are now published, which increases ingest volume where profiling is enabled. [#53697](https://github.com/elastic/beats/issues/53697)
* Publish RRULE-scheduled Osquery results and scheduled profiles through the scheduled queue, so a slow output no longer blocks the RRULE scheduler. An RRULE query that the active policy doesn't route is no longer run and published to the default namespace. 
* Bound how long an Osquery live query waits for a slow output (60s by default, configurable through `osquery.elastic_options.publishing.live.timeout`). 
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

