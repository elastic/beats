## 9.5.8 [beats-release-notes-9.5.8]



### Features and enhancements [beats-9.5.8-features-enhancements]


**Filebeat**

* Add JWT authentication to the CEL input. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  The new auth.jwt block signs a JWT with a configured private key, with an
  optional passphrase for encrypted PKCS#8 keys. In direct mode the JWT is sent
  as the bearer token, as Snowflake key-pair authentication requires. In grant
  mode it is exchanged at a token URL with the OAuth2 JWT bearer grant, as
  DocuSign requires. A client_assertion mode authenticates to the token
  endpoint with the JWT. Tokens are refreshed when they expire.
  
  The key parser is shared with the Okta provider, which is changed in these
  ways. Unencrypted PKCS#1 RSA and SEC 1 EC keys are accepted in addition to
  PKCS#8 keys. PEM blocks with a label other than PRIVATE KEY,
  ENCRYPTED PRIVATE KEY, RSA PRIVATE KEY and EC PRIVATE KEY, and blocks that use
  the legacy PEM encryption (a DEK-Info header), are rejected with an error
  instead of being read as PKCS#8. Decrypting a key in FIPS 140-only mode
  returns an error instead of panicking when the key was encrypted with a salt
  that is too short.
  
* Add sync metrics to the entity analytics input when use_minimal_state is true. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  The input is now named with the provider, as it is when use_minimal_state is
  false, for example entity-analytics-okta instead of entity-analytics. The
  name labels the input&#39;s metrics, including the events_pipeline metrics that
  these inputs already reported, and appears in its log messages.
  

**Metricbeat**

* Collect the serverless.search.low_watermark.data_size, high_watermark.data_size and high_watermark.hysteresis_percentage cluster settings as numbers in the AutoOps ES cluster_settings metricset. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)
* Exclude version conflicts from index_failed in the AutoOps ES module. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54950](https://github.com/elastic/beats/issues/54950)

  Elasticsearch 8.18&#43; reports indexing.index_failed_due_to_version_conflict as a subset of indexing.index_failed.
  The node_stats and cat_shards metricsets now report index_failed minus that subset, so expected optimistic-concurrency conflicts are no longer counted as indexing failures.
  Older versions, which do not report the subset, are unchanged.
  
* Collect cluster.routing.use_adaptive_replica_selection in the autoops_es cluster_settings metricset. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)


### Fixes [beats-9.5.8-fixes]


**Auditbeat**

* Restore executable import file parser fields that do not use MD5 in FIPS builds of the file_integrity module. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  The imports, imports_names_entropy, imports_names_var_entropy, go_imports,
  go_imports_names_entropy and go_imports_names_var_entropy file_parsers fields
  are now available in FIPS builds. The MD5-based import_hash, imphash, symhash
  and go_import_hash fields remain unavailable in FIPS builds.
  
* Fix go_imports_names_var_entropy not being populated when requested in file_integrity file_parsers. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)
* Fix go_stripped not being populated for non-Go executables when Go symbol fields are also requested. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)
* Fix the file_integrity reference configuration and docs for FIPS builds. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  The reference configuration and the module docs set hash_types to sha1,
  which FIPS builds do not support, so using them in a FIPS build stopped
  the module from starting. hash_types is now commented out in the
  reference configuration and the docs example, and the docs state that
  the default is sha1 in standard builds and sha256 in FIPS builds. The
  default itself does not change.
  
* Fix the executable file parsers for Windows executables built with Go 1.26 or later. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  Analysing a Windows executable built with Go 1.26 or later when the
  go_stripped field was requested caused a panic in the executable file
  parser, which was reported as an error and left go_stripped unset. The
  toutoumomoma library is updated to a version that handles these files.
  
* Emit `file.selinux` from the `file_integrity` module as an object so events for labelled files are indexed. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  The file_integrity module sent the raw security.selinux extended attribute as a
  single string, but Auditbeat&#39;s index template maps file.selinux as an object, as
  the auditd module emits it. Elasticsearch rejected every event for an
  SELinux-labelled file with a document_parsing_exception and the event was
  dropped. The label is now split into user, role, domain, level and category, the
  same split the auditd module applies to the contexts it reports, and
  file.selinux.category has been added to the field definitions.
  

**Filebeat**

* Fix entity analytics minimal-state enrichment, retries, timeouts and config checks. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  With use_minimal_state, Entra ID MFA and sign-in activity are published
  under azure_ad.mfa and azure_ad.signInActivity, where the integration
  reads them. Okta retries transient request failures, and a sync that
  could not collect some enrichment is kept and reported as degraded.
  Active Directory LDAP requests time out after three minutes, and
  searches are paged with 500 records by default. Invalid Okta, Jamf and
  Active Directory settings are rejected at startup, and okta_domain may
  start with https://.
  
* Fix Filebeat Kafka input panic when expand_event_list_from_field yields no events. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#36684](https://github.com/elastic/beats/issues/36684)

  When `expand_event_list_from_field` was configured and a Kafka message
  expanded to zero events (for example, an empty list, a missing or non-array
  field, or invalid JSON), Filebeat panicked and failed to advance past the
  message, causing a crash loop on restart. Filebeat now skips these messages so
  ingestion continues normally.
  
* Prevent Okta entity analytics provider from holding connections longer than necessary during detail collection loop. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)
* Retry failed full syncs and recover sync panics in legacy entity analytics providers. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)
* Limit the size of blobs decoded by the Azure Blob Storage input codecs. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  The Azure Blob Storage input read the whole of a blob into memory when the
  parquet codec was configured, with no size limit. A very large blob could
  exhaust Filebeat&#39;s memory. The new `max_decode_bytes` setting (default
  256MiB, counted after gzip decompression) now limits what a `decoding`
  codec reads from one blob. A parquet blob over the limit produces no events.
  A CSV blob over the limit has the rows read before the limit published, and
  is not marked as processed, so it is read again at each poll until the limit
  is raised. Blobs read without a codec are not limited.
  
* Fix the CEL input cutting HTTP header values longer than 1024 bytes. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  The CEL input&#39;s OpenTelemetry tracing cuts HTTP header values longer than
  1024 bytes to record them as span attributes, but it also cut them in the
  real request and response. This happened even when trace export was not
  enabled. Requests were sent with those headers cut, CEL programs saw cut
  response headers, and redirects to a URL longer than 1024 bytes were
  followed to the cut URL. For example, a pre-signed download URL lost the end
  of its token and the download failed with a 403 error. Header values are now
  cut only in the span attributes.
  
* Fail an entity analytics input that shares its ID instead of hanging on the state file. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)
* Reject Active Directory ssl settings with an ldap:// URL instead of ignoring them. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  An Active Directory entity analytics input that enables ssl with an
  ldap:// ad_url now fails at startup with &#34;ssl is set, but ad_url does
  not use ldaps://; use an ldaps:// URL or remove ssl&#34;. Before, it
  started, ignored the ssl settings and sent the bind, including the
  password, unencrypted. To fix the configuration, change ad_url to
  ldaps:// (usually port 636), or remove ssl or set ssl.enabled: false.
  The Fleet integration&#39;s default ssl value holds only comments and is
  not affected.
  
* Fix entity analytics input hang when its Elasticsearch state store is never ready. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  With the Elasticsearch state store, a sync with use_minimal_state: true now
  waits at most 30 seconds for the store to receive an Elasticsearch output
  configuration and connect. If it doesn&#39;t, the sync fails and the input
  reports degraded. Stopping the input no longer waits for the store.
  
* Drop non-IP values such as the &#34;&#43;N more not shown&#34; truncation marker from dns.resolved_ip and related.ip in the Fortinet firewall fileset. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  FortiGate truncates long DNS answer lists in the ipaddr field and appends a
  &#34;&#43;N more not shown&#34; element. The firewall fileset copied this element into the
  ip-typed dns.resolved_ip and related.ip fields, which can cause documents to be
  rejected at index time. Each element of dns.resolved_ip is now validated as an
  IP address and invalid values are removed.
  

**Heartbeat**

* Fix the Heartbeat BEAT_SETUID_AS errors to report the requested user name on lookup failure and the GID on GID parse failure. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

**Libbeat**

* Redact list values under sensitive keys, such as `tokens`, in diagnostics. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  `pkg/redact` replaced string values under keys like `token` or `password` with
  `REDACTED`, but for list values it only removed credentials embedded in URLs.
  A setting such as `bearertokenauth.tokens: [a, b]` was therefore written to
  diagnostics in plain text. Every non-map item of a list under a sensitive key
  is now redacted, and map items are still redacted recursively. `[]string`
  values, which were previously skipped entirely, are handled the same way.
  
* Apply the dns processor success_cache and failure_cache settings, which were silently ignored. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#42570](https://github.com/elastic/beats/issues/42570)

  Since 8.11.0 the success_cache and failure_cache settings, including their
  enabled options, had no effect and the defaults were always used. They are
  now applied and validated, so a configuration that sets capacity.max below
  capacity.initial (default 1000), or a ttl or min_ttl of 0, now fails to load
  instead of silently falling back to the defaults.
  

**Metricbeat**

* Stop the system and linux modules from setting HOST_PROC, HOST_SYS and HOST_ETC process-wide when hostfs is set. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#17936](https://github.com/elastic/elastic-agent/issues/17936)
* Metricbeat, fix Windows CPU counting when process affinity mask is set. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  On Windows, system.cpu.cores, the per-core list, and the system.cpu totals only covered the CPUs in the process affinity mask or in a single processor group. gosigar is updated so CPU times are collected for every processor group, and the totals are summed from every CPU. The Idle process CPU time in the process metricset and host.cpu.count in the perfmon and IIS application_pool metricsets now use the system-wide CPU count. A warning is logged when the process can run on fewer CPUs than the system has.
  
* Fix iis application_pool metrics missing on non-english windows. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  On Windows with a non-English display language, the expanded performance counter paths are localized, so the worker process ID counter was not recognized and application_pool events contained only the pool name. The process ID counter is now identified by its registered field instead of its English counter path.
  
* Fix a goroutine leak in the autoops_es module that made memory grow on every fetch. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#17523](https://github.com/elastic/elastic-agent/issues/17523)

  Every fetch of every `autoops_es` metricset started a goroutine that waited for an
  Elasticsearch version mismatch. When the version was supported, which is the normal
  case, that goroutine never ended. Memory grew at a constant rate that depended on the
  number of metricsets and their period, not on the size of the cluster, until the
  process was OOMKilled. The goroutine is now only started when the version is not
  supported.
  

**Osquerybeat**

* Fix a table in both disable_tables and enable_tables staying disabled in osquerybeat. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  When osquerybeat combined the disable_tables and enable_tables flags with its
  default disabled tables, a comparison typo let the raw disable_tables value
  through. It was normally replaced afterwards, but it stayed when every disabled
  table was also enabled, so a table named in both flags remained disabled.
  enable_tables now takes precedence in that case, as it already did in the others.
  
* Fix osquerybeat failing with exit status 78 when installed under a path that contains spaces. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54999](https://github.com/elastic/beats/issues/54999)

  Osquerybeat dropped every osqueryd flag whose value contained a space. Since the
  osqueryd data path became absolute, the extensions_autoload, database_path,
  pidfile and flagfile paths were dropped whenever the install path contained a
  space. That is the default on Windows (C:\Program Files) and also applies to
  custom install paths on Linux and macOS. Without the extension, osqueryd
  stopped at startup with exit status 78 and the osquery_manager integration
  stayed FAILED. These flags, and tls_server_certs,
  are now always passed to osqueryd. osquery options set in the integration
  policy whose values contain a space are now passed to osqueryd too, instead
  of being silently ignored.
  

**Packetbeat**

* Limit nesting depth in the Packetbeat Thrift parser. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  The Thrift parser followed nested structs, lists, sets and maps without
  limit. A stream with very deep nesting could overflow the stack,
  which is a fatal error that terminated Packetbeat. Messages containing
  values nested more than 64 levels deep are now dropped.
  
* Limit array nesting depth in the Packetbeat Redis parser. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  The Redis parser recurred once for each level of array nesting with no limit.
  A stream of deeply nested arrays could overflow the stack, which is a fatal
  error that stops the whole Packetbeat process. The parser now rejects
  messages that nest arrays more than 32 levels deep.
  

**Winlogbeat**

* Fix the value of Sysmon registry QWORD data in the winlogbeat sysmon module. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#54437](https://github.com/elastic/beats/issues/54437) [#54439](https://github.com/elastic/beats/issues/54439)

  The sysmon ingest pipeline built registry.data.strings for a QWORD value
  (QWORD (0xHHHHHHHH-0xLLLLLLLL)) by shifting the high 32 bits by 8 instead
  of 32. Every value with a nonzero high half was wrong and different values
  could give the same number. The value is now computed correctly and printed
  as an unsigned number.
  

**Winlogbeat, filebeat**

* Log stale bookmark recovery and reduce recovery delays in the Windows event log reader. [#55182](https://github.com/elastic/beats/pull/55182) [#54050](https://github.com/elastic/beats/pull/54050) [#55245](https://github.com/elastic/beats/pull/55245) [#55299](https://github.com/elastic/beats/pull/55299) [#55192](https://github.com/elastic/beats/pull/55192) [#55193](https://github.com/elastic/beats/pull/55193) [#53655](https://github.com/elastic/beats/issues/53655)

  The reader now logs a warning when the bookmarked event is not found and it
  restarts at the oldest record. The read-error backoff starts again at the
  initial delay after a read that returns events. The batch size that is reduced
  after an RPC_S_INVALID_BOUND error is kept for later reads.
  

