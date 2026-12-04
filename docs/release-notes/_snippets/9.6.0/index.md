## 9.6.0 [beats-release-notes-9.6.0]

_This release also includes: [Breaking changes](/release-notes/breaking-changes.md#beats-9.6.0-breaking-changes)._


### Features and enhancements [beats-9.6.0-features-enhancements]


**All**

* Introduce idempotent producer support for the Kafka output through the `idempotent` configuration option. [#52382](https://github.com/elastic/beats/pull/52382) 
* Add workload-identity-issuer mTLS token exchange for AWS identity federation in managed integration deployments. [#52487](https://github.com/elastic/beats/pull/52487) 
* Add the Elastic Agent tags to the `tags` field of events when Beats run under Elastic Agent. [#54004](https://github.com/elastic/beats/pull/54004) 
* Add `image_metadata_source` option to `add_kubernetes_metadata` to report the container image from the pod spec instead of the container status. [#54492](https://github.com/elastic/beats/pull/54492) 
* Add `max_object_depth` to `decode_json_fields` to keep deeply nested JSON as strings and prevent mapping explosions. [#53692](https://github.com/elastic/beats/pull/53692) 
* Stop Beat receivers from collecting process-wide system metrics once per receiver. [#54517](https://github.com/elastic/beats/pull/54517) 
* Coalesce bursts of input status changes in Beat receivers into one status report. [#54265](https://github.com/elastic/beats/pull/54265) 
* Allocate the output send-latency reservoirs lazily to reduce per-instance memory. [#54726](https://github.com/elastic/beats/pull/54726) 

**Filebeat**

* Add the sticky partition rebalance strategy to the Kafka input. [#50900](https://github.com/elastic/beats/pull/50900) 
* Reduce memory usage and goroutine count in the filestream input when harvesting many files. [#51278](https://github.com/elastic/beats/pull/51278) 
* Make file scanning in the filestream input faster and lighter on memory by walking each directory only once and applying `exclude_files` during the walk. [#51694](https://github.com/elastic/beats/pull/51694) [#48686](https://github.com/elastic/beats/issues/48686)
* Remove the multiline timeout read-ahead goroutine in favor of a synchronous read deadline, which reduces CPU usage and latency when reading multiline events. [#52103](https://github.com/elastic/beats/pull/52103) 
* Reduce allocations per event in the filestream input by normalizing event fields in place. [#52476](https://github.com/elastic/beats/pull/52476) 
* Reduce memory usage when multiple filestream inputs run in the same process by sharing one harvester scheduler. [#52384](https://github.com/elastic/beats/pull/52384) 
* Open the registry store of a cursor input only when an input of that type runs, so a registry that can't be opened fails only the inputs that need it instead of the whole Beat. [#52385](https://github.com/elastic/beats/pull/52385) 
* Add a multi-record coalescing mode to the filestream `auditd` parser that groups related audit records into compound events. [#52648](https://github.com/elastic/beats/pull/52648) 
* Reduce the allocations Filebeat makes per file when scanning with the `fingerprint` file identity. [#52700](https://github.com/elastic/beats/pull/52700) 
* Add Box JWT server authentication as an `auth.oauth2.provider` option for the CEL input. [#52955](https://github.com/elastic/beats/pull/52955) 
* Cache directory listings across filestream inputs that share the same base directory. [#53136](https://github.com/elastic/beats/pull/53136) [#53130](https://github.com/elastic/beats/issues/53130)
* Upgrade the CEL mito extensions to v1.28.0. [#53222](https://github.com/elastic/beats/pull/53222) 
* Lower the CPU and memory overhead of the filestream input by removing three goroutines per input, most noticeable with many inputs or large first scans. [#53603](https://github.com/elastic/beats/pull/53603) 
* Stop reading the registry and running the registrar when only filestream and other non-legacy inputs are configured, which reduces startup work and resource use. [#52646](https://github.com/elastic/beats/pull/52646) 

**Filebeat, Packetbeat, Winlogbeat**

* Respect `setup.pipelines.enabled` when loading ingest pipelines during normal Beat publishing. [#51060](https://github.com/elastic/beats/pull/51060) 

**Heartbeat**

* Add a new `api` monitor type for synthetics multi-step API journeys that runs without launching Chromium. Requires `@elastic/synthetics` 1.25.0 or later. [#50802](https://github.com/elastic/beats/pull/50802) 
* Add Kerberos (SPNEGO/Negotiate) and NTLM authentication to Heartbeat HTTP monitors. Neither is available in FIPS builds. [#51223](https://github.com/elastic/beats/pull/51223) 
* Resolve HashiCorp Vault secret references, such as `vault://<path>#<field>`, in Heartbeat monitor configurations. Configure the Vault connection in the new `secret_stores` setting. [#53686](https://github.com/elastic/beats/pull/53686) [#52677](https://github.com/elastic/beats/issues/52677)
* Pass the synthetics monitor context to the runner as `ELASTIC_SYNTHETICS_*` environment variables for APM cross-linking. [#51083](https://github.com/elastic/beats/pull/51083) [#595](https://github.com/elastic/synthetics/pull/595)
* Allow browser monitors to bypass certificate errors for configured SPKIs. [#52554](https://github.com/elastic/beats/pull/52554) 
* Let Heartbeat receivers share a scheduler, and its concurrency limits, through the `scheduler_group` setting. The Heartbeat receiver now rejects `heartbeat.run_once` when the collector configuration is loaded. [#52836](https://github.com/elastic/beats/pull/52836) [#16283](https://github.com/elastic/elastic-agent/issues/16283)
* Support named connections in Heartbeat secret stores, referenced as `vault://<name>@<path>#<field>`. [#53950](https://github.com/elastic/beats/pull/53950) [#53868](https://github.com/elastic/beats/issues/53868)
* Add `allowed_hosts` to restrict where Heartbeat secret store connections send secrets. [#54069](https://github.com/elastic/beats/pull/54069) [#53903](https://github.com/elastic/beats/issues/53903)
* Let the Heartbeat receiver take its monitors from Elastic Agent over the control protocol, so monitor changes don't recreate the receiver. [#54833](https://github.com/elastic/beats/pull/54833) 
* Reduce memory allocated by each Heartbeat HTTP check by reusing a pooled buffer when reading the response body. [#54787](https://github.com/elastic/beats/pull/54787) 

**Libbeat**

* Use `shutdown_timeout` as the publisher pipeline drain deadline when a Beat shuts down, instead of a fixed 1 second, so Beats that read a bounded input, for example Packetbeat replaying a pcap file, deliver the last batch before the process exits. [#52799](https://github.com/elastic/beats/pull/52799) 
* Enable Kafka SASL SCRAM-SHA-256/512 in FIPS builds. [#53203](https://github.com/elastic/beats/pull/53203) 

**Metricbeat**

* Add the `azure.billing.fetch_id` and `azure.billing.scope` fields to every `azure/billing` event to identify each fetch and the scope that was queried, and use one shared `@timestamp` for all events of a fetch. [#53932](https://github.com/elastic/beats/pull/53932) [#36500](https://github.com/elastic/beats/issues/36500)
* Add `system.process.memory.footprint` on macOS, matching the memory value shown by `top` and Activity Monitor. [#53728](https://github.com/elastic/beats/pull/53728) [#20924](https://github.com/elastic/integrations/issues/20924)

**Osquerybeat**

* Add support for loading customer-managed Osquery extensions through `osquery.elastic_options.extensions`. Elastic doesn't support these extensions. [#51777](https://github.com/elastic/beats/pull/51777) 

**Winlogbeat, Filebeat**

* Apply the `ignore_older`, `event_id`, `level`, and `provider` filters to Windows events before rendering the event data and message, which speeds up reading channels where most events are filtered out. [#53735](https://github.com/elastic/beats/pull/53735) 


### Fixes [beats-9.6.0-fixes]


**All**

* Fix excessive memory usage when many inputs use the same processor configuration. [#52277](https://github.com/elastic/beats/pull/52277) [#50376](https://github.com/elastic/beats/issues/50376)
* Fix Beat receivers keeping the status of inputs that were removed from their configuration. [#54869](https://github.com/elastic/beats/pull/54869) 
* Update `google.golang.org/grpc` to v1.83.2 to fix a denial-of-service vulnerability caused by gRPC requests that are missing the :authority or Host header. [#53124](https://github.com/elastic/beats/pull/53124) 

**Auditbeat**

* Restore the executable import file parser fields that don't use MD5 in FIPS builds of the `file_integrity` module. [#54825](https://github.com/elastic/beats/pull/54825) 
* Fix `go_imports_names_var_entropy` not being populated when requested in `file_integrity` `file_parsers`. [#54825](https://github.com/elastic/beats/pull/54825) 
* Fix `go_stripped` not being populated for non-Go executables when Go symbol fields are also requested. [#54825](https://github.com/elastic/beats/pull/54825) 
* Fix the `file_integrity` reference configuration and docs for FIPS builds, where setting `hash_types` to `sha1` stopped the module from starting. [#54822](https://github.com/elastic/beats/pull/54822) 
* Fix the executable file parsers for Windows executables built with Go 1.26 or later, which caused a panic when `go_stripped` was requested. [#54825](https://github.com/elastic/beats/pull/54825) 

**Filebeat**

* Prevent the filestream input from re-ingesting files when the scanner cannot read a path, for example because of file-descriptor exhaustion or permission errors, and add a `scan_errors` metric. [#51694](https://github.com/elastic/beats/pull/51694) [#51766](https://github.com/elastic/beats/issues/51766)
* Include `log.file.fingerprint` when growing files reach the fingerprint threshold. [#53449](https://github.com/elastic/beats/pull/53449) [#51807](https://github.com/elastic/beats/issues/51807)
* Reduce memory usage when running inputs with state (`cel`, `httpjson`, `gcs`, `azure-blob-storage`, and others) as Beat receivers by sharing one in-memory state table and cleaner per registry backend. [#52797](https://github.com/elastic/beats/pull/52797) [#52793](https://github.com/elastic/beats/issues/52793)
* Prevent the filestream input from re-ingesting a file that is renamed while a scan is in progress. [#53280](https://github.com/elastic/beats/pull/53280) [#53193](https://github.com/elastic/beats/issues/53193)
* Fix `log` input file re-ingestion after restart when multiple inputs run in OTel mode. Log inputs that use the same registry now share a single registrar. [#54490](https://github.com/elastic/beats/pull/54490) 
* Fix CEL input requests failing when a followed redirect response has a body, and add the `resource.redirect.follow` option. [#54388](https://github.com/elastic/beats/pull/54388) [#133](https://github.com/elastic/mito/issues/133)
* Update mito to v1.28.2 to fix lost errors in the CEL lazy stream decoders. [#54444](https://github.com/elastic/beats/pull/54444) 
* Fix UID/GID name resolution and user field key mapping in the filestream `auditd` coalescing parser. Add the `resolve_ids` option to turn name resolution off when reading logs from another host. [#53052](https://github.com/elastic/beats/pull/53052) 
* Add the `include_raw_message` option to the filestream `auditd` coalescing parser to populate the `auditd.messages` and `message` fields, so `preserve_original_event` works. [#53054](https://github.com/elastic/beats/pull/53054) 

**Heartbeat**

* Require verified HTTPS for remote Heartbeat Vault secret stores. To trust a private CA, configure `ssl.certificate_authorities`. [#54529](https://github.com/elastic/beats/pull/54529) [#54397](https://github.com/elastic/beats/issues/54397)
* Preserve dotted keys in browser monitor params. [#51806](https://github.com/elastic/beats/pull/51806) [#51685](https://github.com/elastic/beats/issues/51685)
* Prevent Synthetics monitor state from resetting after Elastic Agent restarts in OTel mode. [#53183](https://github.com/elastic/beats/pull/53183) [#16284](https://github.com/elastic/elastic-agent/issues/16284)
* Preserve literal dotted keys in browser monitor params in the Heartbeat OTel receiver. [#53314](https://github.com/elastic/beats/pull/53314) [#16285](https://github.com/elastic/elastic-agent/issues/16285)
* Keep the Heartbeat OTel receiver running the valid monitors when one monitor configuration is invalid. [#53980](https://github.com/elastic/beats/pull/53980) 
* Update browser monitors in place when only their params change in the Heartbeat OTel receiver. [#54155](https://github.com/elastic/beats/pull/54155) 
* Let the Heartbeat OTel receiver recover once a failed monitor is fixed or removed. [#54163](https://github.com/elastic/beats/pull/54163) 

**Metricbeat**

* Fix a slice bounds panic in the OpenMetrics label key prefix remover when the prefix is shorter than six characters. [#52057](https://github.com/elastic/beats/pull/52057) [#51183](https://github.com/elastic/beats/issues/51183)
* Stop the `system` and `linux` modules from setting `HOST_PROC`, `HOST_SYS`, and `HOST_ETC` process-wide when `hostfs` is set. [#54844](https://github.com/elastic/beats/pull/54844) [#17936](https://github.com/elastic/elastic-agent/issues/17936)

**Osquerybeat**

* Bound the `osqueryd` startup check (15s by default, configurable through `osquery.elastic_options.check_timeout`) and report startup failures through Elastic Agent. [#52992](https://github.com/elastic/beats/pull/52992) 
* Stop scheduled query profiling from stalling Osquery scheduled results. Scheduled query profile documents are now published, which increases ingest volume where profiling is enabled. [#54203](https://github.com/elastic/beats/pull/54203) [#53697](https://github.com/elastic/beats/issues/53697)
* Publish RRULE-scheduled Osquery results and scheduled profiles through the scheduled queue, so a slow output no longer blocks the RRULE scheduler. An RRULE query that the active policy doesn't route is no longer run and published to the default namespace. [#54405](https://github.com/elastic/beats/pull/54405) 
* Bound how long an Osquery live query waits for a slow output (60s by default, configurable through `osquery.elastic_options.publishing.live.timeout`). [#54406](https://github.com/elastic/beats/pull/54406) 

