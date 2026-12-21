## 9.5.9 [beats-release-notes-9.5.9]



### Features and enhancements [beats-9.5.9-features-enhancements]


**Filebeat**

* Add workload identity federation to the Azure Event Hub v2 input. [#54615](https://github.com/elastic/beats/pull/54615) [#53985](https://github.com/elastic/beats/pull/53985) [#55367](https://github.com/elastic/beats/pull/55367) [#55187](https://github.com/elastic/beats/pull/55187) [#55289](https://github.com/elastic/beats/pull/55289) [#55403](https://github.com/elastic/beats/pull/55403) [#55407](https://github.com/elastic/beats/pull/55407) [#51992](https://github.com/elastic/beats/issues/51992)


### Fixes [beats-9.5.9-fixes]


**All**

* Ensure we correctly redact header keys when present as key/value pairs. [#53985](https://github.com/elastic/beats/pull/53985) [#55114](https://github.com/elastic/beats/pull/55114) [#55367](https://github.com/elastic/beats/pull/55367) [#55187](https://github.com/elastic/beats/pull/55187) [#55289](https://github.com/elastic/beats/pull/55289) [#55403](https://github.com/elastic/beats/pull/55403) [#55407](https://github.com/elastic/beats/pull/55407) [#55185](https://github.com/elastic/beats/issues/55185) [#54894](https://github.com/elastic/beats/issues/54894)

**Filebeat**

* Update github.com/google/cel-go to v0.29.2 to address CVE-2026-83530. [#53985](https://github.com/elastic/beats/pull/53985) [#55160](https://github.com/elastic/beats/pull/55160) [#55367](https://github.com/elastic/beats/pull/55367) [#55187](https://github.com/elastic/beats/pull/55187) [#55289](https://github.com/elastic/beats/pull/55289) [#55403](https://github.com/elastic/beats/pull/55403) [#55407](https://github.com/elastic/beats/pull/55407) [#55185](https://github.com/elastic/beats/issues/55185) [#54894](https://github.com/elastic/beats/issues/54894)
* Keep Azure Event Hub WebSocket connections open after the dial context ends. [#53985](https://github.com/elastic/beats/pull/53985) [#54976](https://github.com/elastic/beats/pull/54976) [#55367](https://github.com/elastic/beats/pull/55367) [#55187](https://github.com/elastic/beats/pull/55187) [#55289](https://github.com/elastic/beats/pull/55289) [#55403](https://github.com/elastic/beats/pull/55403) [#55407](https://github.com/elastic/beats/pull/55407) [#55185](https://github.com/elastic/beats/issues/55185) [#54894](https://github.com/elastic/beats/issues/54894)
* Fix retries, errors and failed enrichment in the legacy entity analytics Okta provider. [#53985](https://github.com/elastic/beats/pull/53985) [#55193](https://github.com/elastic/beats/pull/55193) [#55367](https://github.com/elastic/beats/pull/55367) [#55187](https://github.com/elastic/beats/pull/55187) [#55289](https://github.com/elastic/beats/pull/55289) [#55403](https://github.com/elastic/beats/pull/55403) [#55407](https://github.com/elastic/beats/pull/55407) [#54439](https://github.com/elastic/beats/issues/54439) [#55185](https://github.com/elastic/beats/issues/55185) [#54894](https://github.com/elastic/beats/issues/54894)

  With use_minimal_state: false, the Okta provider now retries OAuth2
  requests that fail with a server or network error, limits OAuth2 token
  retries to 10 in any five minutes, and limits the retries of requests
  that enrich users to 20 in any five minutes. After a 429 response it waits
  for the rate limit to reset, also when limit_fixed is set, instead of
  retrying at once. It requests the first JWK token with the first API
  request, so that a transient failure no longer stops the input, and
  includes the HTTP status in API errors. When a request to refresh a
  user&#39;s groups, factors, roles, permissions or devices fails, the stored
  data is kept, unless Okta reports it was not found. With OAuth2, the
  access token is no longer sent to redirect targets that the
  request.redirect settings exclude.
  
* Fix stale state, retries and timeouts in the legacy Entra ID provider. [#55194](https://github.com/elastic/beats/pull/55194) [#55367](https://github.com/elastic/beats/pull/55367) [#55187](https://github.com/elastic/beats/pull/55187) [#55289](https://github.com/elastic/beats/pull/55289) [#55403](https://github.com/elastic/beats/pull/55403) [#55407](https://github.com/elastic/beats/pull/55407) [#54438](https://github.com/elastic/beats/issues/54438) [#55185](https://github.com/elastic/beats/issues/55185) [#54894](https://github.com/elastic/beats/issues/54894)

  With use_minimal_state: false, the Entra ID (azure-ad) provider now replaces
  its stored users, devices, groups and memberships on each full sync, so
  removed memberships and deleted entities no longer persist. If a listing
  has no users, no devices or no groups, while more than one is stored, it
  keeps those and fails the sync after storing the rest. It sends a deleted
  user or device once and then removes it, removes deleted groups from their
  members, stops storing transitive groups as direct groups, lists entities
  again when a delta token expires, retries failed Graph API requests, times
  requests out after 90 seconds by default, and no longer keeps MFA and
  sign-in activity from earlier enrichments in published users.
  
* Fix deleted computers, paging and error handling in the legacy Jamf provider. [#53985](https://github.com/elastic/beats/pull/53985) [#55192](https://github.com/elastic/beats/pull/55192) [#55367](https://github.com/elastic/beats/pull/55367) [#55187](https://github.com/elastic/beats/pull/55187) [#55289](https://github.com/elastic/beats/pull/55289) [#55403](https://github.com/elastic/beats/pull/55403) [#55407](https://github.com/elastic/beats/pull/55407) [#54437](https://github.com/elastic/beats/issues/54437) [#55185](https://github.com/elastic/beats/issues/55185) [#54894](https://github.com/elastic/beats/issues/54894)

  With use_minimal_state: false, the Jamf provider no longer reports known
  managed computers as deleted, and a managed computer that an earlier
  version stored as deleted is sent once as modified. It no longer fails on
  a computer without a managed flag, fetches all pages when page_size is
  not set, and renews its API token before it expires. An error or empty
  response fails the sync with an error that includes the HTTP status,
  including a server error that is still failing after the retries. A
  negative page_size or token_grace_period is rejected at startup.
  
* Fix entity analytics minimal-state deletions, retries and Active Directory sync gaps. [#55147](https://github.com/elastic/beats/pull/55147) [#55367](https://github.com/elastic/beats/pull/55367) [#55187](https://github.com/elastic/beats/pull/55187) [#55289](https://github.com/elastic/beats/pull/55289) [#55403](https://github.com/elastic/beats/pull/55403) [#55407](https://github.com/elastic/beats/pull/55407) [#55185](https://github.com/elastic/beats/issues/55185) [#54894](https://github.com/elastic/beats/issues/54894)

  With use_minimal_state, a full sync that lists no users or no devices
  where the previous one listed more than one no longer reports them all
  as deleted. Azure Active Directory and Jamf retry transient request
  failures as Okta does, and Okta retries its OAuth2 token requests. An
  Azure Active Directory sync no longer fails when a group is deleted
  while it runs, and reports failed MFA, sign-in activity and device
  owner enrichment as an incomplete sync. Active Directory keeps a
  cursor for each kind, so incremental syncs no longer skip changes;
  removes the member attribute from groups in user and device documents
  unless the new preserve_group_member_list option is set; and limits
  the empty group search to the base DN&#39;s scope.
  

**Heartbeat**

* Limit Heartbeat HTTP response body validation to 4 MiB by default. [#52983](https://github.com/elastic/beats/pull/52983) 

  Add response.check_body_max_bytes to configure the buffered response body used by HTTP body and JSON checks, replacing the fixed 100 MiB limit with a 4 MiB default. A larger response.include_body_max_bytes increases this limit when response.include_body is always or on_error. The full response is still downloaded and hashed.

