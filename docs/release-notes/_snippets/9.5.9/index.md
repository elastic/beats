## 9.5.9 [beats-release-notes-9.5.9]

### Features and enhancements [beats-9.5.9-features-enhancements]


**Filebeat**

* Add workload identity federation to the Azure Event Hub v2 input. [#54615](https://github.com/elastic/beats/pull/54615) [#51992](https://github.com/elastic/beats/issues/51992)

**Heartbeat**

* Update Node.js to 26.15.0 and npm to 12.2.3 in the Heartbeat Docker images. [#55242](https://github.com/elastic/beats/pull/55242)


### Fixes [beats-9.5.9-fixes]


**All**

* Redact header keys correctly when they appear as key/value pairs. [#55114](https://github.com/elastic/beats/pull/55114)

**Filebeat**

* Update `github.com/google/cel-go` to v0.29.2 to address CVE-2026-83530. [#55160](https://github.com/elastic/beats/pull/55160)
* Keep Azure Event Hub WebSocket connections open after the dial context ends. [#54976](https://github.com/elastic/beats/pull/54976)
* Fix retries, errors and failed enrichment in the legacy entity analytics Okta provider when `use_minimal_state` is `false`. [#55193](https://github.com/elastic/beats/pull/55193) [#54439](https://github.com/elastic/beats/issues/54439)
* Fix stale state, retries and timeouts in the legacy Entra ID provider when `use_minimal_state` is `false`. [#55194](https://github.com/elastic/beats/pull/55194) [#54438](https://github.com/elastic/beats/issues/54438)
* Fix deleted computers, paging and error handling in the legacy Jamf provider when `use_minimal_state` is `false`. [#55192](https://github.com/elastic/beats/pull/55192) [#54437](https://github.com/elastic/beats/issues/54437)
* Fix entity analytics minimal-state deletions, retries and Active Directory sync gaps. Active Directory now removes the `member` attribute from groups in user and device documents unless `preserve_group_member_list` is set. [#55147](https://github.com/elastic/beats/pull/55147)

**Heartbeat**

* Limit Heartbeat HTTP response body validation to 4 MiB by default, down from 100 MiB. Set `response.check_body_max_bytes` to validate larger response bodies. [#52983](https://github.com/elastic/beats/pull/52983)
