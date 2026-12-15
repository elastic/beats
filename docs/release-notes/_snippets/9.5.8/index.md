## 9.5.8 [beats-release-notes-9.5.8]



### Features and enhancements [beats-9.5.8-features-enhancements]


**All**

* Update Go to 1.27.4. Beats now require macOS 13 Ventura or later. [#54943](https://github.com/elastic/beats/pull/54943)

**Filebeat**

* Add JWT authentication to the CEL input. [#55068](https://github.com/elastic/beats/pull/55068) 
* Add sync metrics to the entity analytics input when `use_minimal_state` is `true`. [#55084](https://github.com/elastic/beats/pull/55084)

**Metricbeat**

* Collect the `serverless.search.low_watermark.data_size`, `serverless.search.high_watermark.data_size`, and `serverless.search.high_watermark.hysteresis_percentage` cluster settings as numbers in the AutoOps ES `cluster_settings` metricset. [#55041](https://github.com/elastic/beats/pull/55041)
* Exclude version conflicts from `index_failed` in the AutoOps ES module. [#55035](https://github.com/elastic/beats/pull/55035) [#54950](https://github.com/elastic/beats/issues/54950)
* Collect `cluster.routing.use_adaptive_replica_selection` in the `autoops_es` `cluster_settings` metricset. [#55031](https://github.com/elastic/beats/pull/55031)


### Fixes [beats-9.5.8-fixes]


**Auditbeat**

* Restore the executable import file parser fields that don't use MD5 in FIPS builds of the `file_integrity` module. [#54824](https://github.com/elastic/beats/pull/54824)
* Fix `go_imports_names_var_entropy` not being populated when requested in `file_integrity` `file_parsers`. [#54824](https://github.com/elastic/beats/pull/54824)
* Fix `go_stripped` not being populated for non-Go executables when Go symbol fields are also requested. [#54824](https://github.com/elastic/beats/pull/54824)
* Fix the `file_integrity` reference configuration and docs for FIPS builds, where setting `hash_types` to `sha1` stopped the module from starting. [#54821](https://github.com/elastic/beats/pull/54821)
* Fix the executable file parsers for Windows executables built with Go 1.26 or later, which caused a panic when `go_stripped` was requested. [#54824](https://github.com/elastic/beats/pull/54824)
* Emit `file.selinux` from the `file_integrity` module as an object so events for labeled files are indexed. [#55145](https://github.com/elastic/beats/pull/55145) [#55105](https://github.com/elastic/beats/issues/55105)

**Filebeat**

* Fix entity analytics minimal-state enrichment, retries, timeouts and config checks. [#54939](https://github.com/elastic/beats/pull/54939) [#54443](https://github.com/elastic/beats/issues/54443)
* Fix Filebeat Kafka input panic when `expand_event_list_from_field` yields no events. [#54918](https://github.com/elastic/beats/pull/54918) [#36684](https://github.com/elastic/beats/issues/36684)
* Prevent the Okta entity analytics provider from holding connections longer than necessary during the detail collection loop. [#55054](https://github.com/elastic/beats/pull/55054)
* Retry failed full syncs and recover sync panics in legacy entity analytics providers. [#55019](https://github.com/elastic/beats/pull/55019) [#54495](https://github.com/elastic/beats/issues/54495)
* Limit the size of blobs decoded by the Azure Blob Storage input codecs with the new `max_decode_bytes` setting, which defaults to 256 MiB. [#55140](https://github.com/elastic/beats/pull/55140)
* Fix the CEL input cutting HTTP header values longer than 1024 bytes. [#55028](https://github.com/elastic/beats/pull/55028) 
* Fail an entity analytics input that shares its ID instead of hanging on the state file. [#55052](https://github.com/elastic/beats/pull/55052) [#54434](https://github.com/elastic/beats/issues/54434)
* Reject Active Directory `ssl` settings with an `ldap://` URL instead of ignoring them. [#55061](https://github.com/elastic/beats/pull/55061) [#54441](https://github.com/elastic/beats/issues/54441)
* Fix an entity analytics input hang when its Elasticsearch state store is never ready. [#55112](https://github.com/elastic/beats/pull/55112)
* Drop non-IP values, such as the "+N more not shown" truncation marker, from `dns.resolved_ip` and `related.ip` in the Fortinet firewall fileset. [#55064](https://github.com/elastic/beats/pull/55064)

**Heartbeat**

* Fix the Heartbeat `BEAT_SETUID_AS` errors to report the requested user name on lookup failure and the GID on GID parse failure. [#55003](https://github.com/elastic/beats/pull/55003)

**Libbeat**

* Redact list values under sensitive keys, such as `tokens`, in diagnostics. [#54904](https://github.com/elastic/beats/pull/54904) 
* Apply the `dns` processor `success_cache` and `failure_cache` settings, which were silently ignored. Invalid cache settings now fail to load instead of falling back to the defaults. [#55153](https://github.com/elastic/beats/pull/55153) [#42570](https://github.com/elastic/beats/issues/42570)

**Metricbeat**

* Stop the `system` and `linux` modules from setting `HOST_PROC`, `HOST_SYS`, and `HOST_ETC` process-wide when `hostfs` is set. [#54843](https://github.com/elastic/beats/pull/54843) [#17936](https://github.com/elastic/elastic-agent/issues/17936)
* Fix Windows CPU counting when the process affinity mask is set. [#55126](https://github.com/elastic/beats/pull/55126)
* Fix IIS `application_pool` metrics missing on non-English Windows. [#55203](https://github.com/elastic/beats/pull/55203)
* Fix a goroutine leak in the `autoops_es` module that made memory grow on every fetch. [#55138](https://github.com/elastic/beats/pull/55138) [#17523](https://github.com/elastic/elastic-agent/issues/17523)

**Osquerybeat**

* Fix a table in both `disable_tables` and `enable_tables` staying disabled in Osquerybeat. [#54948](https://github.com/elastic/beats/pull/54948)
* Fix Osquerybeat failing with exit status 78 when installed under a path that contains spaces. [#55073](https://github.com/elastic/beats/pull/55073) [#54999](https://github.com/elastic/beats/issues/54999)

**Packetbeat**

* Limit nesting depth in the Packetbeat Thrift parser. [#54986](https://github.com/elastic/beats/pull/54986) 
* Limit array nesting depth in the Packetbeat Redis parser. [#54959](https://github.com/elastic/beats/pull/54959) 

**Winlogbeat**

* Fix the value of Sysmon registry QWORD data in the Winlogbeat `sysmon` module. [#55038](https://github.com/elastic/beats/pull/55038)

**Winlogbeat, Filebeat**

* Log stale bookmark recovery and reduce recovery delays in the Windows event log reader. [#55089](https://github.com/elastic/beats/pull/55089) [#53655](https://github.com/elastic/beats/issues/53655)

