---
navigation_title: "Entity Analytics"
mapped_pages:
  - https://www.elastic.co/guide/en/beats/filebeat/current/filebeat-input-entity-analytics.html
applies_to:
  stack: preview
  serverless: preview
---

# Entity Analytics Input [filebeat-input-entity-analytics]


::::{warning}
This functionality is in technical preview and may be changed or removed in a future release. Elastic will work to fix any issues, but features in technical preview are not subject to the support SLA of official GA features.
::::


The Entity Analytics input collects identity assets, such as users, from external identity providers.

The following identity providers are supported:

* [Active Directory (`activedirectory`)](#provider-activedirectory)
* [Azure Active Directory (`azure-ad`)](#provider-azure-ad)
* [Jamf Computer Management (`jamf`)](#provider-jamf)
* [Okta User Identities (`okta`)](#provider-okta)

## Configuration options [_configuration_options_7]

The `entity-analytics` input supports the following configuration options plus the [Common options](#filebeat-input-entity-analytics-common-options) described later.

### `id` [_id_entity_analytics]

A unique identifier for the input. Unless the state is stored in Elasticsearch, each input keeps its state in a file named after its ID, `kvstore/<id>.db` under the Filebeat data directory, so two inputs with the same `id` share a state file.

From 9.5.8 and 9.6.1, if another input holds the file, an input waits about 10 seconds for it and then fails with an error that names the file and the ID. In earlier versions, the input waits for the file indefinitely.


### `provider` [_provider_2]

The identity provider. Must be one of: `activedirectory`, `azure-ad`, `jamf`, or `okta`.


### `use_minimal_state` [_use_minimal_state]

```{applies_to}
stack: preview 9.5.0
```

When set to `true`, the input uses the minimal-state sync implementation. This mode uses significantly less local storage than the legacy implementation and supports Elasticsearch-backed state for agentless deployments.

In agentless deployments, state is stored in Elasticsearch (index `agentless-state-<input-id>`) rather than on local disk, enabling stateless pod scheduling. The routing is automatic when the `AGENTLESS_ELASTICSEARCH_STATE_STORE_INPUT_TYPES` environment variable includes `entity-analytics`.

The Elasticsearch state store uses the connection settings of the Elasticsearch output that Elastic Agent sends. From 9.5.8 and 9.6.1, if the store has not received them, or has not finished connecting, 30 seconds after a synchronization starts, the synchronization fails and the input reports a degraded status with the error `elasticsearch state store not ready after 30s`. Check that the policy uses an Elasticsearch output and that Filebeat can reach it. The synchronization is retried as described below. In earlier versions, the synchronization waits indefinitely and the input keeps reporting a running status.

When running with a local file store (the default for non-agentless deployments), state is stored in a bbolt database under the Filebeat data directory.

If a full synchronization fails, it is retried after `update_interval`. The wait doubles after each further failure, up to `sync_interval`. The input reports a degraded status when a synchronization fails:

* After a failed full synchronization, the status stays degraded until a full synchronization succeeds.
* After a failed incremental synchronization, it stays degraded until a later synchronization of either kind succeeds.

The input also reports a degraded status when a synchronization is incomplete: it finishes but could not collect some data, for example when some Okta or Azure Active Directory enrichment requests still fail after retrying. Its changes are kept, and the missing data is collected again by the next full synchronization, so the status stays degraded until a full synchronization succeeds, and an incomplete full synchronization is not retried early.

The Active Directory, Jamf and Okta providers find deletions by comparing the entities that a full synchronization lists with those that the previous one listed. To avoid reporting every entity as deleted when a listing comes back empty by mistake, for example because of a malformed response, a full synchronization that lists no users, or no devices, where the previous one listed more than one, doesn't report deletions of that kind. Instead:

* Active Directory and Okta keep the changes to the other kind, and the synchronization is incomplete.
* Jamf fails the synchronization.

The input reports a degraded status until a full synchronization lists entities of that kind again.

If every entity of a kind was removed on purpose, the input doesn't report them as deleted. To remove them, use one of these approaches:

* Remove all but one entity, let a full synchronization run, and then remove the last one. A kind with a single entity is allowed to come back empty.
* If state is stored on local disk, start again from empty state. Stop Filebeat, delete the input's state file (refer to [`id`](#_id_entity_analytics)), and start Filebeat again. The next full synchronization reports every entity as discovered and reports no deletions.

If Elasticsearch is unavailable or slow to accept events, the Filebeat queue can fill, and the input then waits to publish. If you stop the input while it waits, for example by changing the policy, it stops only once the queue has room again. This happens whatever the value of `use_minimal_state`. When `use_minimal_state` is `true`, the interrupted synchronization's changes are discarded, and the input carries on from the state left by the last completed synchronization.

For every provider, the input reports the same [metrics](#_metrics_6) as the legacy implementation, with the same `input` value, for example `entity-analytics-okta`. A synchronization that fails or is incomplete is counted in `sync_error` or `update_error`.

Defaults to `false`. The Okta, Microsoft Entra ID and Active Directory integration packages set this to `true` by default.

With `use_minimal_state: true`, the HTTP settings (`request.*` for Jamf and Okta, and the top-level `proxy_url`, `ssl` and `timeout` for Azure Active Directory) and the `tracer.*` settings work as they do in the legacy implementation, with these differences:

- `request.retry.*` is not used. The provider retries failed requests itself, and logs a warning at startup if these options are set.
- Keep-alive connections stay enabled unless `request.keep_alive.disable` is set to `true`.
- For Azure Active Directory, the `expand.*` options are not supported.

In earlier patch releases of 9.5 and 9.6, these settings were ignored when `use_minimal_state` is `true`.


### Failed synchronizations [_failed_synchronizations]

```{applies_to}
stack: preview 9.5.8+
```

When `use_minimal_state` is `false`, a failed full synchronization is retried after `update_interval`, and the wait doubles after each further failure, up to `sync_interval`. The status stays degraded until a full synchronization succeeds, even if incremental updates succeed in the meantime. A panic during a synchronization is logged and handled as a failed synchronization.

In earlier patch releases of 9.5 and 9.6, a failed full synchronization is retried only after `sync_interval`, a successful incremental update clears the degraded status, and a panic stops the input.


## Common options [filebeat-input-entity-analytics-common-options]

The following configuration options are supported by all inputs.


#### `enabled` [_enabled_7]

Use the `enabled` option to enable and disable inputs. By default, enabled is set to true.


#### `tags` [_tags_7]

A list of tags that Filebeat includes in the `tags` field of each published event. Tags make it easy to select specific events in Kibana or apply conditional filtering in Logstash. These tags will be appended to the list of tags specified in the general configuration.

Example:

```yaml
filebeat.inputs:
- type: entity-analytics
  . . .
  tags: ["json"]
```


#### `fields` [filebeat-input-entity-analytics-fields]

Optional fields that you can specify to add additional information to the output. For example, you might add fields that you can use for filtering log data. Fields can be scalar values, arrays, dictionaries, or any nested combination of these. By default, the fields that you specify here will be grouped under a `fields` sub-dictionary in the output document. To store the custom fields as top-level fields, set the `fields_under_root` option to true. If a duplicate field is declared in the general configuration, then its value will be overwritten by the value declared here.

```yaml
filebeat.inputs:
- type: entity-analytics
  . . .
  fields:
    app_id: query_engine_12
```


#### `fields_under_root` [fields-under-root-entity-analytics]

If this option is set to true, the custom [fields](#filebeat-input-entity-analytics-fields) are stored as top-level fields in the output document instead of being grouped under a `fields` sub-dictionary. If the custom field names conflict with other field names added by Filebeat, then the custom fields overwrite the other fields.


#### `processors` [_processors_7]

A list of processors to apply to the input data.

See [Processors](/reference/filebeat/filtering-enhancing-data.md) for information about specifying processors in your config.


#### `pipeline` [_pipeline_7]

The ingest pipeline ID to set for the events generated by this input.

::::{note}
The pipeline ID can also be configured in the Elasticsearch output, but this option usually results in simpler configuration files. If the pipeline is configured both in the input and output, the option from the input is used.
::::


::::{important}
The `pipeline` is always lowercased. If `pipeline: Foo-Bar`, then the pipeline name in {{es}} needs to be defined as `foo-bar`.
::::



#### `keep_null` [_keep_null_7]

If this option is set to true, fields with `null` values will be published in the output document. By default, `keep_null` is set to `false`.


#### `index` [_index_7]

If present, this formatted string overrides the index for events from this input (for elasticsearch outputs), or sets the `raw_index` field of the event’s metadata (for other outputs). This string can only refer to the agent name and version and the event timestamp; for access to dynamic fields, use `output.elasticsearch.index` or a processor.

Example value: `"%{[agent.name]}-myindex-%{+yyyy.MM.dd}"` might expand to `"filebeat-myindex-2019.11.01"`.


#### `publisher_pipeline.disable_host` [_publisher_pipeline_disable_host_7]

By default, all events contain `host.name`. This option can be set to `true` to disable the addition of this field to all events. The default value is `false`.


## Providers [_providers]


## Active Directory (`activedirectory`) [provider-activedirectory]

The `activedirectory` provider allows the input to retrieve users and devices, with group memberships, from Active Directory.

### Setup [_setup]

A user with appropriate permissions must be set up in the Active Directory Server Manager in order for the provider to function properly.


### How It Works [_how_it_works]


#### Overview [_overview]

The Active Directory provider periodically:

* Queries the Active Directory server, retrieving updates for users, devices, and groups.

* Updates its internal cache of user, device, and group metadata and group membership information.

* Ships updated user and device metadata to Elasticsearch.

Fetching and shipping updates occurs in one of two processes: **full synchronizations** and **incremental updates**. Full synchronizations will send the entire list of users, devices, and group membership in state, along with write markers to indicate the start and end of the synchronization event. Incremental updates will only send data for changed users and devices during that event. Changes on a user or device can come in many forms, whether it be a change to the user or device metadata, a user or device was added or modified, or group membership was changed.

{applies_to}`stack: preview 9.5+` With `use_minimal_state: false`, the provider stops waiting for an LDAP request after three minutes, and stops in-flight requests when the input stops. Each incremental update fetches the users, devices and empty groups that changed since the last change of the same kind, and a user or device sent again because one of its groups changed lists all its groups.

In earlier versions, an LDAP request can wait indefinitely, an incremental update can skip devices and empty groups that changed before the latest user change it reads, until the next full synchronization, and a user or device sent again because a group changed lists only the changed groups. After an upgrade, the devices and empty groups that were skipped this way are sent at the next full synchronization, which runs at the usual `sync_interval`, not when the input starts.

With `use_minimal_state: false`, a change made to an entity while an incremental update is running can be missed until the next full synchronization, if the update then reads a later change to another entity of the same kind.


#### Sending User and Device Metadata to Elasticsearch [_sending_user_and_device_metadata_to_elasticsearch]

During a full synchronization, all users, devices, and groups stored in state will be sent to the output, while incremental updates will only send users, devices, and groups that have been updated. Full synchronizations will be bounded on either side by write marker documents, which will look something like this:

```json
{
    "@timestamp": "2022-11-04T09:57:19.786056-05:00",
    "event": {
        "action": "started",
        "start": "2022-11-04T09:57:19.786056-05:00"
    },
    "labels": {
        "identity_source": "activedirectory-1"
    }
}
```

User documents will show the current state of the user.

Example user document:

```json
{
    "@timestamp": "2024-02-05T06:37:40.876026-05:00",
    "event": {
        "action": "user-discovered",
    },
    "activedirectory": {
        "id": "CN=Guest,CN=Users,DC=testserver,DC=local",
        "user": {
            "accountExpires": "2185-07-21T23:34:33.709551516Z",
            "badPasswordTime": "0",
            "badPwdCount": "0",
            "cn": "Guest",
            "codePage": "0",
            "countryCode": "0",
            "dSCorePropagationData": [
                "2024-01-22T06:37:40Z",
                "1601-01-01T00:00:01Z"
            ],
            "description": "Built-in account for guest access to the computer/domain",
            "distinguishedName": "CN=Guest,CN=Users,DC=testserver,DC=local",
            "instanceType": "4",
            "isCriticalSystemObject": true,
            "lastLogoff": "0",
            "lastLogon": "2185-07-21T23:34:33.709551616Z",
            "logonCount": "0",
            "memberOf": "CN=Guests,CN=Builtin,DC=testserver,DC=local",
            "name": "Guest",
            "objectCategory": "CN=Person,CN=Schema,CN=Configuration,DC=testserver,DC=local",
            "objectClass": [
                "top",
                "person",
                "organizationalPerson",
                "user"
            ],
            "objectGUID": "hSt/40XJQU6cf+J2XoYMHw==",
            "objectSid": "AQUAAAAAAAUVAAAA0JU2Fq1k30YZ7UPx9QEAAA==",
            "primaryGroupID": "514",
            "pwdLastSet": "2185-07-21T23:34:33.709551616Z",
            "sAMAccountName": "Guest",
            "sAMAccountType": "805306368",
            "uSNChanged": "8197",
            "uSNCreated": "8197",
            "userAccountControl": "66082",
            "whenChanged": "2024-01-22T06:36:59Z",
            "whenCreated": "2024-01-22T06:36:59Z"
        },
        "whenChanged": "2024-01-22T06:36:59Z"
    },
    "user": {
        "id": "CN=Guest,CN=Users,DC=testserver,DC=local"
    },
    "labels": {
        "identity_source": "activedirectory-1"
    }
}
```

Device documents will show the current state of the device.

Example device document:

```json
{
    "@timestamp": "2024-02-05T06:37:40.876026-05:00",
    "event": {
        "action": "device-discovered",
    },
    "activedirectory": {
        "id": "CN=DESKTOP-ABC123,CN=Computers,DC=testserver,DC=local",
        "user": {
            "accountExpires": "2185-07-21T23:34:33.709551516Z",
            "badPasswordTime": "0",
            "badPwdCount": "0",
            "cn": "DESKTOP-ABC123",
            "codePage": "0",
            "countryCode": "0",
            "dSCorePropagationData": [
                "2024-01-22T06:37:40Z",
                "1601-01-01T00:00:01Z"
            ],
            "description": "Computer account",
            "distinguishedName": "CN=DESKTOP-ABC123,CN=Computers,DC=testserver,DC=local",
            "instanceType": "4",
            "isCriticalSystemObject": false,
            "lastLogoff": "0",
            "lastLogon": "2185-07-21T23:34:33.709551616Z",
            "logonCount": "0",
            "memberOf": "CN=Domain Computers,CN=Users,DC=testserver,DC=local",
            "name": "DESKTOP-ABC123",
            "objectCategory": "CN=Computer,CN=Schema,CN=Configuration,DC=testserver,DC=local",
            "objectClass": [
                "top",
                "person",
                "organizationalPerson",
                "user",
                "computer"
            ],
            "objectGUID": "hSt/40XJQU6cf+J2XoYMHw==",
            "objectSid": "AQUAAAAAAAUVAAAA0JU2Fq1k30YZ7UPx9QEAAA==",
            "operatingSystem": "Windows 10 Enterprise",
            "operatingSystemVersion": "10.0 (19041)",
            "primaryGroupID": "515",
            "pwdLastSet": "2185-07-21T23:34:33.709551616Z",
            "sAMAccountName": "DESKTOP-ABC123$",
            "sAMAccountType": "805306369",
            "uSNChanged": "8197",
            "uSNCreated": "8197",
            "userAccountControl": "4096",
            "whenChanged": "2024-01-22T06:36:59Z",
            "whenCreated": "2024-01-22T06:36:59Z"
        },
        "whenChanged": "2024-01-22T06:36:59Z"
    },
    "device": {
        "id": "CN=DESKTOP-ABC123,CN=Computers,DC=testserver,DC=local"
    },
    "labels": {
        "identity_source": "activedirectory-1"
    }
}
```


### Configuration [_configuration_2]

Example configuration:

```yaml
filebeat.inputs:
- type: entity-analytics
  enabled: true
  id: activedirectory-1
  provider: activedirectory
  dataset: "all"
  sync_interval: "12h"
  update_interval: "30m"
  ad_url: "ldaps://host.domain.tld"
  ad_base_dn: "CN=Users,DC=SERVER,DC=DOMAIN"
  ad_user: "USERNAME"
  ad_password: "PASSWORD"
```

The `activedirectory` provider supports the following configuration:


#### `ad_url` [_ad_url]

The Active Directory server URL. Field is required. Use an `ldaps://` URL to connect over TLS. An `ldap://` URL sends the bind, including the password, unencrypted.


#### `ad_base_dn` [_ad_base_dn]

The Active Directory Base Distinguished Name. Field is required.

The provider collects the entities under the base DN, for example under the `CN=Users,DC=example,DC=com` container.

{applies_to}`stack: preview 9.2+` If the base DN names a group, for example `CN=Admins,CN=Users,DC=example,DC=com`, the provider instead collects the members of that group, including members of nested groups.

{applies_to}`stack: preview 9.5+` With `use_minimal_state: false`, empty groups (see [`include_empty_groups`](#_include_empty_groups)) are limited in the same way, and if the provider cannot check whether the base DN names a group, the synchronization fails. With `include_empty_groups: true`, the first full synchronization after an upgrade reports empty groups outside the base DN as deleted.

In earlier versions:

* A failed check is treated as "not a group", so the provider searches under the group's own DN, finds no users, and a full synchronization reports them all as deleted.
* A base DN that starts with a `CN` component, such as `CN=Users,DC=example,DC=com`, makes the provider report empty groups from the container above it, for example the whole domain.


#### `ad_user` [_ad_user]

The client user name. Used for authentication. The user must have Active Directory read access. Field is required.


#### `user_attributes` [_user_attributes]

The set of directory attributes to request from the Active Directory server when collecting user data. If not set, all user attributes are requested. If set, only listed attributes are requested, including `distinguishedName` and `whenChanged`. Note that the Active Directory attribute names are used.


#### `group_attributes` [_group_attributes]

The set of directory attributes to request from the Active Directory server when collecting group data. If not set, all group attributes are requested. If set, only listed attributes are requested, including `distinguishedName` and `whenChanged`. Note that the Active Directory attribute names are used.

{applies_to}`stack: preview 9.5+` Whatever the value of `use_minimal_state`, the `member` attribute, which lists every member of the group, is removed from the groups embedded in user and device documents, unless `group_attributes` lists it or [`preserve_group_member_list`](#_preserve_group_member_list) is `true`.

In earlier versions, the `member` attribute is kept.


#### `preserve_group_member_list` [_preserve_group_member_list]

```{applies_to}
stack: preview 9.5+
```

When set to `true`, the groups in user and device documents keep their `member` attribute, which lists the distinguished name of every member of the group, if it is requested: `group_attributes` is not set, or lists `member`. Defaults to `false`, which removes it, because in a large directory it makes every document very large. Active Directory returns at most 1500 values of an attribute by default, and the provider doesn't request the rest, so a larger group keeps only its first 1500 members, in an attribute named, for example, `member;range=0-1499`.

This option applies whatever the value of `use_minimal_state`. In earlier versions, the `member` attribute is always kept.


#### `ad_paging_size` [_ad_paging_size]

The number of records to request from the Active Directory server for each page.

{applies_to}`stack: preview 9.5+` Defaults to `500`, so searches are always paged.

In earlier versions, searches aren't paged unless this is set, and Active Directory rejects an unpaged search that matches more entries than its `MaxPageSize` limit, which is 1,000 by default.


#### `ad_password` [_ad_password]

The client’s password, used for authentication. Field is required.


#### `ssl` [_ad_ssl]

The TLS settings for the connection to Active Directory, such as the certificate authorities to trust. Refer to [SSL](/reference/filebeat/configuration-ssl.md) for the options. They are used only with an `ldaps://` `ad_url`.

From 9.5.8 and 9.6.1, enabling `ssl` with an `ldap://` `ad_url` is a configuration error. In 9.6.0 and in versions before 9.5.8, the settings are ignored, and the bind is sent unencrypted.


#### `dataset` [_ad_dataset]

The datasets to collect from Active Directory. This can be one of "all", "users" or "devices", or may be left empty for the default behavior, which is to collect all entities. When the `dataset` is set to "devices", some user entity data is collected in order to populate the registered users and registered owner fields for each device.

#### `include_empty_groups` [_include_empty_groups]

```{applies_to}
stack: preview 9.4+
```

When set to `true`, the provider will also report groups that have no direct members. Each empty group is published as a separate document with `event.action` set to one of `group-discovered`, `group-modified`, or `group-deleted`. The group's attributes are available under `activedirectory.group` and the group's distinguished name is set in `group.id`. Defaults to `false`.

This is useful for identifying legacy or unused groups in Active Directory that may need cleanup or that represent a security risk.

{applies_to}`stack: preview 9.5+` When `ad_base_dn` starts with a `CN` component, the provider searches for empty groups in the same scope as users and devices. If the base DN names a group, the search finds the empty groups in the container above it that are nested members of that group. Otherwise, it searches under the base DN. In earlier versions, the search covers the whole container above the base DN, so the first full synchronization after an upgrade reports the empty groups outside the new scope as deleted.

#### `sync_interval` [_sync_interval]

The interval in which full synchronizations should occur. The interval must be longer than the update interval (`update_interval`) Expressed as a duration string (e.g., 1m, 3h, 24h). Defaults to `24h` (24 hours).


#### `update_interval` [_update_interval]

The interval in which incremental updates should occur. The interval must be shorter than the full synchronization interval (`sync_interval`). Expressed as a duration string (e.g., 1m, 3h, 24h). Defaults to `15m` (15 minutes).

{applies_to}`stack: preview 9.5.8+` A failed full synchronization is retried after this interval. Refer to [Failed synchronizations](#_failed_synchronizations).


## Azure Active Directory (`azure-ad`) [provider-azure-ad]

The `azure-ad` provider allows the input to retrieve users, with group memberships, from Azure Active Directory (AD).


### Setup [_setup_2]

The necessary API permissions need to be granted in Azure in order for the provider to function properly:

| Permission | Type |
| --- | --- |
| GroupMember.Read.All | Application |
| User.Read.All | Application |
| Device.Read.All | Application |

{applies_to}`{stack: preview 9.4+, serverless: preview}` When using the `enrich_with: ["mfa"]` or `enrich_with: ["sign_in_activity"]` options, an additional permission is required:

| Permission | Type |
| --- | --- |
| AuditLog.Read.All | Application |

For a full guide on how to set up the necessary App Registration, permission granting, and secret configuration, follow this [guide](https://learn.microsoft.com/en-us/graph/auth-v2-service).


### How It Works [_how_it_works_2]


#### Overview [_overview_2]

The Azure AD provider periodically:

* Contacts Azure Active Directory, retrieving updates for users, devices and groups.

* Updates its internal cache of user and device metadata and group membership information.

* Ships updated user metadata to Elasticsearch.

Fetching and shipping updates occurs in one of two processes: **full synchronizations** and **incremental updates**. Full synchronizations will send the entire list of users and devices in state, along with write markers to indicate the start and end of the synchronization event. Incremental updates will only send data for changed users and devices during that event. Changes on a user or device can come in many forms, whether it be a change to the user or device metadata, a user/device was added or deleted, or group membership was changed (either direct or transitive).


#### API Interactions [_api_interactions]

The provider periodically retrieves changes to user, device and group metadata from the Microsoft Graph API for Azure Active Directory. This is done through calls to three API endpoints:

* [/users/delta](https://learn.microsoft.com/en-us/graph/api/user-delta?view=graph-rest-1.0&tabs=http)
* [/devices/delta](https://learn.microsoft.com/en-us/graph/api/device-delta?view=graph-rest-1.0&tabs=http)
* [/groups/delta](https://learn.microsoft.com/en-us/graph/api/group-delta?view=graph-rest-1.0&tabs=http)

The `/delta` endpoint will provide changes that have occurred since the last call, with state being tracked through a delta token. If the /delta endpoint is called without a delta token, it will provide a full listing of users, devices or groups, similar to the non-delta endpoint. Since many results may be returned, there is a paging mechanism that is used. In the response body, there are two fields that may appear, `@odata.nextLink` and `@odata.deltaLink`.

* If a `@odata.nextLink` is returned, then there are more results to fetch, and the value of this field will contain the URL which should be immediately fetched.
* If a `@odata.deltaLink` is returned, then there are currently no more results, and the value of this field (a URL) should be saved for the next time updates need to be fetched (the delta token).

The group metadata will be used to enrich users and devices with group membership information. Direct memberships, along with transitive memberships, will be provided for users and devices.

{applies_to}`{stack: preview 9.4+, serverless: preview}` When the `enrich_with: ["mfa"]` option is set, an additional call is made each sync/update cycle to:

* [/reports/authenticationMethods/userRegistrationDetails](https://learn.microsoft.com/en-us/graph/api/authenticationmethodsroot-list-userregistrationdetails?view=graph-rest-1.0&tabs=http)

This endpoint returns MFA registration state for all users and does not support delta queries, so the full list is fetched on every cycle. The result is merged into each user document under the `azure_ad.mfa` field.

Note that MFA enrichment is **best-effort**: a change to a user's MFA registration state alone will not trigger an incremental user update. Updated MFA data is only included in a published user event when that user is already being published due to an identity delta (a change to the user record, group membership, or device). A full synchronization will always include the latest MFA state for all users.

{applies_to}`{stack: preview 9.4+, serverless: preview}` When the `enrich_with: ["sign_in_activity"]` option is set, an additional call is made on each full synchronization and on incremental updates that include at least one user identity change to:

* [/users?$select=id,signInActivity](https://learn.microsoft.com/en-us/graph/api/resources/signinactivity?view=graph-rest-1.0)

This endpoint returns the last sign-in timestamps for all users. The `signInActivity` property cannot be included in `/users/delta` queries because Microsoft Graph stores it outside the main directory data store. A separate non-delta request is required. The result is merged into each user document under the `azure_ad.signInActivity` field.

Note that sign-in activity enrichment is **best-effort** and follows the same semantics as MFA enrichment: a sign-in event alone will not trigger an incremental user update. Updated sign-in activity is only included in a published user event when that user is already being published due to an identity delta. A full synchronization will always include the latest sign-in timestamps for all users.

{applies_to}`stack: preview 9.5+` With `use_minimal_state: false`:

* A full synchronization replaces the stored users, devices and groups with those Azure Active Directory lists. Memberships that no longer exist are removed, and a user or device that is no longer listed is sent once as deleted. If the listing has no users, no devices or no groups, while more than one is stored, an unexpected empty response is more likely than a directory with all of them removed, so the stored entities of that kind are kept rather than all reported as deleted. When groups are kept, users and devices already stored keep their stored groups. The rest is sent and stored, and the synchronization then fails. To remove every user, device or group on purpose, remove all but one, let a full synchronization run, and then remove the last one.
* A user or device deleted in an incremental update is sent once as deleted and then removed from state, and a deleted group is removed from its members' group memberships.
* Groups that a user or device belongs to only through a nested group are listed among its transitive groups but not its direct groups, and with `dataset: devices` the transitive groups include nested groups.
* When Azure Active Directory no longer accepts a delta token, the provider lists all users, devices or groups again. Entities deleted, and memberships removed, since the token was issued are found by the next full synchronization.
* A request that fails with a server error, a network error or a 429 (Too Many Requests) response is tried up to five times, waiting as long as a `Retry-After` header says, but no longer than 30 minutes before trying again. After a 401 (Unauthorized) response, the provider gets a new token and tries once more. Token requests are not retried. Retries of the requests for devices' registered owners and users share a limit of 20 in any five minutes, across all devices; a device whose owners or users could not be fetched keeps its stored ones in a full synchronization.
* Requests time out after 90 seconds unless `timeout` is set.
* MFA and sign-in activity are published from the latest enrichment only.

In earlier versions, a full synchronization only added to the stored state, so removed memberships, and users and devices deleted between updates, were kept; deleted users and devices were sent as deleted again in every full synchronization; transitive groups could be stored as direct groups; incremental updates failed after a delta token expired until the next full synchronization; a failed request for users, devices or groups failed the synchronization, with no retry; requests had no timeout unless `timeout` was set; and MFA and sign-in activity from an earlier enrichment could stay in published users. The first full synchronization after an upgrade corrects the stored state.

#### Sending User and Device Metadata to Elasticsearch [_sending_user_and_device_metadata_to_elasticsearch_2]

During a full synchronization, all users and devices stored in state will be sent to the output, while incremental updates will only send users which have been updated. Full synchronizations will be bounded on either side by write marker documents, which will look something like this:

```json
{
    "@timestamp": "2022-11-04T09:57:19.786056-05:00",
    "event": {
        "action": "started",
        "start": "2022-11-04T09:57:19.786056-05:00"
    },
    "labels": {
        "identity_source": "azure-1"
    }
}
```

User documents will show the current state of the user.

Example user document:

```json
{
    "@timestamp": "2022-11-04T09:57:19.786056-05:00",
    "event": {
        "action": "user-discovered",
    },
    "azure_ad": {
        "userPrincipalName": "example.user@example.com",
        "mail": "example.user@example.com",
        "displayName": "Example User",
        "givenName": "Example",
        "surname": "User",
        "jobTitle": "Software Engineer",
        "mobilePhone": "123-555-1000",
        "businessPhones": ["123-555-0122"]
    },
    "user": {
        "id": "5ebc6a0f-05b7-4f42-9c8a-682bbc75d0fc",
        "group": [
            {
                "id": "331676df-b8fd-4492-82ed-02b927f8dd80",
                "name": "group1"
            },
            {
                "id": "d140978f-d641-4f01-802f-4ecc1acf8935",
                "name": "group2"
            }
        ]
    },
    "labels": {
        "identity_source": "azure-1"
    }
}
```

{applies_to}`{stack: preview 9.4+, serverless: preview}` When the `enrich_with: ["mfa"]` option is set, user documents will also include an `azure_ad.mfa` field with MFA registration details:

```json
{
    "@timestamp": "2022-11-04T09:57:19.786056-05:00",
    "event": {
        "action": "user-discovered",
    },
    "azure_ad": {
        "userPrincipalName": "example.user@example.com",
        "mail": "example.user@example.com",
        "displayName": "Example User",
        "givenName": "Example",
        "surname": "User",
        "jobTitle": "Software Engineer",
        "mobilePhone": "123-555-1000",
        "businessPhones": ["123-555-0122"],
        "mfa": {
            "isMfaCapable": true,
            "isMfaRegistered": true,
            "isPasswordlessCapable": false,
            "isSsprCapable": false,
            "isSsprEnabled": false,
            "isSsprRegistered": false,
            "isSystemPreferredAuthenticationMethodEnabled": false,
            "methodsRegistered": ["microsoftAuthenticatorPush", "softwareOneTimePasscode"],
            "systemPreferredAuthenticationMethods": [],
            "userPreferredMethodForSecondaryAuthentication": "push",
            "userType": "member"
        }
    },
    "user": {
        "id": "5ebc6a0f-05b7-4f42-9c8a-682bbc75d0fc",
        "group": [
            {
                "id": "331676df-b8fd-4492-82ed-02b927f8dd80",
                "name": "group1"
            }
        ]
    },
    "labels": {
        "identity_source": "azure-1"
    }
}
```

{applies_to}`{stack: preview 9.4+, serverless: preview}` When the `enrich_with: ["sign_in_activity"]` option is set, user documents will also include an `azure_ad.signInActivity` field with the user's last sign-in timestamps:

```json
{
    "@timestamp": "2022-11-04T09:57:19.786056-05:00",
    "event": {
        "action": "user-discovered",
    },
    "azure_ad": {
        "userPrincipalName": "example.user@example.com",
        "mail": "example.user@example.com",
        "displayName": "Example User",
        "givenName": "Example",
        "surname": "User",
        "jobTitle": "Software Engineer",
        "mobilePhone": "123-555-1000",
        "businessPhones": ["123-555-0122"],
        "signInActivity": {
            "lastSignInDateTime": "2024-01-15T08:00:00Z",
            "lastSignInRequestId": "f3a931f0-1234-5678-abcd-ef1234567890",
            "lastNonInteractiveSignInDateTime": "2024-01-15T08:30:00Z",
            "lastNonInteractiveSignInRequestId": "a1b2c3d4-5678-90ab-cdef-123456789012"
        }
    },
    "user": {
        "id": "5ebc6a0f-05b7-4f42-9c8a-682bbc75d0fc",
        "group": [
            {
                "id": "331676df-b8fd-4492-82ed-02b927f8dd80",
                "name": "group1"
            }
        ]
    },
    "labels": {
        "identity_source": "azure-1"
    }
}
```

After ingest pipeline processing, the `azure_ad.signInActivity.lastSignInDateTime` value is normalized and mapped to `user.entity.lifecycle.last_activity`.

Device documents will show the current state of the device.

Example device document:

```json
{
    "@timestamp": "2022-11-04T09:57:19.786056-05:00",
    "event": {
        "action": "device-discovered",
    },
    "azure_ad": {
        "accountEnabled": true,
        "deviceId": "2fbbb8f9-ff67-4a21-b867-a344d18a4198",
        "displayName": "DESKTOP-LETW452G",
        "operatingSystem": "Windows",
        "operatingSystemVersion": "10.0.19043.1337",
        "physicalIds": {
            "extensionAttributes": {
                "extensionAttribute1": "BYOD-Device"
            }
        },
        "alternativeSecurityIds": [
            {
                "type": 2,
                "identityProvider": null,
                "key": "DGFSGHSGGTH345A...35DSFH0A"
            },
        ]
    },
    "device": {
        "id": "adbbe40a-0627-4328-89f1-88cac84dbc7f",
        "group": [
            {
                "id": "331676df-b8fd-4492-82ed-02b927f8dd80",
                "name": "group1"
            }
        ]
        "registered_owners": [
            {
                "id": "5ebc6a0f-05b7-4f42-9c8a-682bbc75d0fc",
                "userPrincipalName": "example.user@example.com",
                "mail": "example.user@example.com",
                "displayName": "Example User",
                "givenName": "Example",
                "surname": "User",
                "jobTitle": "Software Engineer",
                "mobilePhone": "123-555-1000",
                "businessPhones": ["123-555-0122"]
            },
        ],
        "registered_users": [
            {
                "id": "5ebc6a0f-05b7-4f42-9c8a-682bbc75d0fc",
                "userPrincipalName": "example.user@example.com",
                "mail": "example.user@example.com",
                "displayName": "Example User",
                "givenName": "Example",
                "surname": "User",
                "jobTitle": "Software Engineer",
                "mobilePhone": "123-555-1000",
                "businessPhones": ["123-555-0122"]
            },
        ],
    },
    "labels": {
        "identity_source": "azure-1"
    }
}
```


### Configuration [_configuration_3]

Example configuration:

```yaml
filebeat.inputs:
- type: entity-analytics
  enabled: true
  id: azure-1
  provider: azure-ad
  dataset: "all"
  sync_interval: "12h"
  update_interval: "30m"
  client_id: "CLIENT_ID"
  tenant_id: "TENANT_ID"
  secret: "SECRET"
  expand: <1>
    users:
      manager:
        - displayName
        - id
      directReports:
        - id
```
1. {applies_to}`stack: preview 9.1.0`

The `azure-ad` provider supports the following configuration:


#### `tenant_id` [_tenant_id]

The Tenant ID. Field is required.


#### `client_id` [_client_id_2]

The client/application ID. Used for authentication. Field is required.


#### `secret` [_secret]

The secret value, used for authentication. Field is required.


#### `dataset` [_dataset]

The datasets to collect from the API. This can be one of "all", "users" or "devices", or may be left empty for the default behavior which is to collect all entities. When the `dataset` is set to "devices", some user entity data is collected in order to populate the registered users and registered owner fields for each device.


#### `sync_interval` [_sync_interval_2]

The interval in which full synchronizations should occur. The interval must be longer than the update interval (`update_interval`) Expressed as a duration string (e.g., 1m, 3h, 24h). Defaults to `24h` (24 hours).


#### `update_interval` [_update_interval_2]

The interval in which incremental updates should occur. The interval must be shorter than the full synchronization interval (`sync_interval`). Expressed as a duration string (e.g., 1m, 3h, 24h). Defaults to `15m` (15 minutes).

{applies_to}`stack: preview 9.5.8+` A failed full synchronization is retried after this interval. Refer to [Failed synchronizations](#_failed_synchronizations).


#### `login_endpoint` [_login_endpoint]

Override the default authentication login endpoint. Only change if directed to do so. Altering this value will also require a change to `login_scopes`.


#### `login_scopes` [_login_scopes]

Override the default authentication scopes. Only change if directed to do so.


#### `timeout` [_timeout_azuread]

The timeout for Microsoft Graph API and token requests.

{applies_to}`stack: preview 9.5+` Defaults to 90 seconds, whatever the value of `use_minimal_state`.

In earlier versions, with `use_minimal_state: false`, requests have no timeout unless this is set, and with `use_minimal_state: true`, this setting is ignored.


#### `select.users` [_select_users]

Override the default [user query selections](https://learn.microsoft.com/en-us/graph/api/user-get?view=graph-rest-1.0&tabs=http#optional-query-parameters). This is a list of optional query parameters. The default is `["accountEnabled", "userPrincipalName", "mail", "displayName", "givenName", "surname", "jobTitle", "officeLocation", "mobilePhone", "businessPhones"]`.


#### `select.groups` [_select_groups]

Override the default [group query selections](https://learn.microsoft.com/en-us/graph/api/group-get?view=graph-rest-1.0&tabs=http#optional-query-parameters). This is a list of optional query parameters. The default is `["displayName", "members"]`.

{applies_to}`stack: preview 9.5+` When `use_minimal_state` is `true`, the default is `["id", "displayName", "createdDateTime"]`. If you set this option, include `createdDateTime`. Microsoft Graph returns a 404 response for the members of a group that was deleted during a synchronization, and also for a new group that it hasn't replicated yet. Either way the group is left out of users' and devices' groups, and the provider uses `createdDateTime` to tell the two apart: for a group created less than an hour ago, the synchronization is incomplete, and the group is collected again by the next full synchronization. Without `createdDateTime`, the synchronization isn't reported as incomplete.


#### `select.devices` [_select_devices]

Override the default [device query selections](https://learn.microsoft.com/en-us/graph/api/device-get?view=graph-rest-1.0&tabs=http#optional-query-parameters). This is a list of optional query parameters. The default is `["accountEnabled", "deviceId", "displayName", "operatingSystem", "operatingSystemVersion", "physicalIds", "extensionAttributes", "alternativeSecurityIds"]`.

{applies_to}`stack: preview 9.5+` When `use_minimal_state` is `true`, the default is `["id", "accountEnabled", "deviceId", "displayName", "operatingSystem", "operatingSystemVersion", "physicalIds", "extensionAttributes", "alternativeSecurityIds", "registrationDateTime"]`. If you set this option, include `registrationDateTime`, which the provider uses in the same way as a group's `createdDateTime` (refer to [`select.groups`](#_select_groups)) when Microsoft Graph returns a 404 response for a device's owners.


#### `expand.users` [_expand_users]

```{applies_to}
stack: preview 9.1.0
```

Add [user query relationship expansions](https://learn.microsoft.com/en-us/graph/api/resources/user?view=graph-rest-1.0#relationships). This is a map of relationship names to attribute lists. By default this is not set. If an empty relationship list is given, the relationship expansion is the same as the users query.

This option is ignored, with a warning, when `use_minimal_state` is `true`, because the Microsoft Graph user delta query that the minimal-state implementation uses doesn't support `$expand`.


#### `expand.groups` [_expand_groups]

```{applies_to}
stack: preview 9.1.0
```

Add [group query relationship expansions](https://learn.microsoft.com/en-us/graph/api/resources/group?view=graph-rest-1.0#relationships). This is a map of relationship names to attribute lists. By default this is not set. If an empty relationship list is given, the relationship expansion is the same as the groups query.

This option is ignored, with a warning, when `use_minimal_state` is `true`. The minimal-state implementation doesn't support group relationship expansions.


#### `expand.devices` [_expand_devices]

```{applies_to}
stack: preview 9.1.0
```

Add [device query relationship expansions](https://learn.microsoft.com/en-us/graph/api/resources/device?view=graph-rest-1.0#relationships). This is a map of relationship names to attribute lists. By default this is not set. If an empty relationship list is given, the relationship expansion is the same as the devices query.

This option is ignored, with a warning, when `use_minimal_state` is `true`, because the Microsoft Graph device delta query that the minimal-state implementation uses doesn't support `$expand`.


#### `enrich_with` [_enrich_with_azuread]

{applies_to}`{stack: preview 9.4+, serverless: preview}` Additional data to fetch and merge into user documents. This is an array of enrichment types. Supported values are `"mfa"` and `"sign_in_activity"`. If not set, no additional enrichment is performed.

When `"mfa"` is included, the provider calls the [`/reports/authenticationMethods/userRegistrationDetails`](https://learn.microsoft.com/en-us/graph/api/authenticationmethodsroot-list-userregistrationdetails?view=graph-rest-1.0&tabs=http) endpoint on each sync/update cycle and merges the result into each matching user document under the `azure_ad.mfa` field. This requires the `AuditLog.Read.All` application permission.

When `"sign_in_activity"` is included, the provider calls `/users?$select=id,signInActivity` on each full synchronization and on incremental updates that include at least one user identity change, then merges the last sign-in timestamps into each matching user document under the `azure_ad.signInActivity` field. The `signInActivity` property cannot be requested via the `/users/delta` endpoint because Microsoft Graph stores it outside the main directory data store. This separate non-delta call is therefore required. This also requires the `AuditLog.Read.All` application permission.

Both enrichments are **best-effort**: they are skipped on no-op incremental updates (cycles where no user identity deltas occurred) and will not themselves trigger user update events.

{applies_to}`stack: preview 9.5+` When `use_minimal_state` is `true`, a synchronization in which an enrichment request still fails after retrying, for example because the application lacks the `AuditLog.Read.All` permission, is incomplete (refer to [`use_minimal_state`](#_use_minimal_state)). If the permission is missing, every synchronization is incomplete.

Both values can be specified together:

```yaml
enrich_with: ["mfa", "sign_in_activity"]
```


### `tracer.enabled` [_tracer_enabled]

It is possible to log HTTP requests and responses to the EntraID API to a local file-system for debugging configurations. This option is enabled by setting `tracer.enabled` to true and setting the `tracer.filename` value. Additional options are available to tune log rotation behavior. To delete existing logs, set `tracer.enabled` to false without unsetting the filename option.

Enabling this option compromises security and should only be used for debugging.

#### Credential masking [_tracer_masking_entraid]
```{applies_to}
stack: ga 9.7+
```

::::{include} /reference/_snippets/filebeat-request-tracer-masking.md
::::


### `tracer.filename` [_tracer_filename]

To differentiate the trace files generated from different input instances, a placeholder `*` can be added to the filename and will be replaced with the input instance id. For Example, `http-request-trace-*.ndjson`. The path must point to a target in the azure-ad directory in the [Filebeat logs directory](https://www.elastic.co/docs/reference/beats/filebeat/directory-layout).


## Jamf Computer Management (`jamf`) [provider-jamf]

The `jamf` provider allows the input to retrieve computer records from the Jamf API.


### How It Works [_how_it_works_3]


#### Overview [_overview_3]

The Jamf provider periodically:

* Contacts the Jamf API, retrieving updates for computers.

* Updates its internal cache of managed computer metadata.

* Ships updated metadata to Elasticsearch.

Fetching and shipping updates occurs in one of two processes: **full synchronizations** and **incremental updates**. Full synchronizations will send the entire list of computers in state, along with write markers to indicate the start and end of the synchronization event. Incremental updates will only send data for changed computers records during that event. Changes on a user or device can come in many forms, whether it be a change to the user’s metadata, or a user was added or deleted.


#### API Interactions [_api_interactions_2]

The provider periodically retrieves changes to user/device metadata from the Jamf computers-preview API. This is done through calls to:

* [/api/preview/computers](https://developer.jamf.com/jamf-pro/reference/get_preview-computers)

The computers-preview API has no filter for changed records, so each update fetches all computers. With `use_minimal_state: false`, an update sends only the computers that changed since they were last stored. With `use_minimal_state: true`, it sends all of them.

{applies_to}`stack: preview 9.5+` With `use_minimal_state: false`:

* A computer that Jamf reports as unmanaged, or without a managed flag, is sent as deleted, and a managed computer is sent as modified when it changes.
* All pages of computers are fetched when `page_size` is not set.
* The API token is renewed when it is about to expire.
* An error response from the Jamf API, or an empty response, fails the synchronization with an error that includes the HTTP status.

In earlier versions, every known computer with a managed flag, managed or not, was sent as deleted from the first time it was fetched again: at the first incremental update, or during the first full synchronization when there were more than 100 computers. A managed computer stored that way is sent once as modified after the upgrade. Also in earlier versions, a known computer without a managed flag made the synchronization fail, only the first page of computers (100 by default) was fetched unless `page_size` was set, an expiring API token could fail a synchronization instead of being renewed, and an error response with an empty body was treated as no computers.


#### Sending Computer Metadata to Elasticsearch [_sending_computer_metadata_to_elasticsearch]

During a full synchronization, all users/devices stored in state will be sent to the output, while incremental updates will only send users and devices that have been updated. Full synchronizations will be bounded on either side by write marker documents, which will look something like this:

```json
{
    "@timestamp": "2022-11-04T09:57:19.786056-05:00",
    "event": {
        "action": "started",
        "start": "2022-11-04T09:57:19.786056-05:00"
    },
    "labels": {
        "identity_source": "jamf-1"
    }
}
```

Documents will show the current state of the computer record.

Example document:

```json
{
    "device": {
        "id": "5982CE36-4526-580B-B4B9-ECC6782535BC"
    },
    "event": {
        "action": "device-discovered"
    },
    "jamf": {
        "location": {
            "username": "john.doe",
            "position": "Unknown Developer"
        },
        "site": null,
        "name": "acme-C07DM3AZQ6NV",
        "udid": "5982CE36-4526-580B-B4B9-ECC6782535BC",
        "serialNumber": "C07DM3AZQ6NV",
        "operatingSystemVersion": "14.0",
        "operatingSystemBuild": "23A344",
        "operatingSystemSupplementalBuildVersion": null,
        "operatingSystemRapidSecurityResponse": null,
        "macAddress": "64:0B:D7:AA:E4:B2",
        "assetTag": null,
        "modelIdentifier": "Macmini9,1",
        "mdmAccessRights": 0,
        "lastContactDate": "2024-04-18T14:26:51.514Z",
        "lastReportDate": "2024-06-19T15:54:37.692Z",
        "lastEnrolledDate": "2023-02-22T10:46:17.199Z",
        "ipAddress": null,
        "managementId": "1a59c510-b3a9-41cb-8afa-3d4187ac60d0",
        "isManaged": true
    },
    "labels": {
        "identity_source": "jamf-1"
    }
}
```


### Configuration [_configuration_4]

Example configuration:

```yaml
filebeat.inputs:
- type: entity-analytics
  enabled: true
  id: jamf-1
  provider: jamf
  dataset: "all"
  sync_interval: "12h"
  update_interval: "30m"
  jamf_tenant: "JAMF_TENANT"
  jamf_username: "JAMF_USERNAME"
  jamf_password: "JAMF_PASSWORD"
```

The `jamf` provider supports the following configuration:


#### `jamf_tenant` [_jamf_tenant]

The Jamf tenant host. Field is required.

{applies_to}`stack: preview 9.5.8+` When `use_minimal_state` is `true`, a value that isn't a host name or address, optionally followed by a port, is rejected at startup.


#### `jamf_username` [_jamf_username]

The Jamf username, used for authentication. Field is required.


#### `jamf_password` [_jamf_password]

The Jamf user password, used for authentication. Field is required.


#### `page_size` [_page_size]

The number of computer records to collect with each API request. Defaults to [API default](https://developer.jamf.com/jamf-pro/reference/get_preview-computers).

{applies_to}`stack: preview 9.5+` A negative value is rejected at startup.


#### `token_grace_period` [_token_grace_period]

How long before the Jamf API token expires a new token is requested. Expressed as a duration string (e.g., 30s, 5m). Defaults to `1m` (1 minute).

{applies_to}`stack: preview 9.5+` A negative value is rejected at startup. A value equal to or longer than the token's lifetime makes every request get a new token.


#### `sync_interval` [_sync_interval_3]

The interval in which full synchronizations should occur. The interval must be longer than the update interval (`update_interval`) Expressed as a duration string (e.g., 1m, 3h, 24h). Defaults to `24h` (24 hours).


#### `update_interval` [_update_interval_3]

The interval in which incremental updates should occur. The interval must be shorter than the full synchronization interval (`sync_interval`). Expressed as a duration string (e.g., 1m, 3h, 24h). Defaults to `15m` (15 minutes).

{applies_to}`stack: preview 9.5.8+` A failed full synchronization is retried after this interval. Refer to [Failed synchronizations](#_failed_synchronizations).

#### `request.redirect.forward_headers` [_jamf_request_redirect_forward_headers]

When set to `true`, request headers are forwarded when the API responds with a redirect. Headers listed in `request.redirect.sensitive_headers` are removed on redirects to a different host or port, and on redirects from HTTPS to HTTP. Defaults to `false`.


#### `request.redirect.headers_ban_list` [_jamf_request_redirect_headers_ban_list]

When `request.redirect.forward_headers` is `true`, all headers except the ones in this list are forwarded. Defaults to `[]`.


#### `request.redirect.sensitive_headers` [_jamf_request_redirect_sensitive_headers]
```{applies_to}
stack: ga 9.5+
```

A list of header names that are removed when a redirect goes to a different host or port, or from HTTPS to HTTP. This stops credentials being sent to an unintended origin. Defaults to `["Authorization", "Proxy-Authorization", "Cookie"]`. A list you set replaces the default list.

Set to `[]` to forward all headers regardless of the redirect target. Do this only if the target shares the authentication domain of the API.


#### `request.redirect.max_redirects` [_jamf_request_redirect_max_redirects]

The maximum number of redirects to follow for a request. Defaults to `10`.


### `tracer.enabled` [_tracer_enabled_1]

It is possible to log HTTP requests and responses to the Jamf API to a local file-system for debugging configurations. This option is enabled by setting `tracer.enabled` to true and setting the `tracer.filename` value. Additional options are available to tune log rotation behavior. To delete existing logs, set `tracer.enabled` to false without unsetting the filename option.

Enabling this option compromises security and should only be used for debugging.

#### Credential masking [_tracer_masking_jamf]
```{applies_to}
stack: ga 9.7+
```

::::{include} /reference/_snippets/filebeat-request-tracer-masking.md
::::

The tracer also masks the value of the `jamf_password` setting wherever it appears in the trace, including in headers, URLs, and request and response bodies of any type, if it is at least eight characters long.


::::{include} /reference/_snippets/filebeat-request-tracer-secret-masking.md
::::


### `tracer.filename` [_tracer_filename_2]

To differentiate the trace files generated from different input instances, a placeholder `*` can be added to the filename and will be replaced with the input instance id. For Example, `http-request-trace-*.ndjson`. The path must point to a target in the jamf directory in the [Filebeat logs directory](https://www.elastic.co/docs/reference/beats/filebeat/directory-layout).


## Okta User Identities (`okta`) [provider-okta]

The Okta provider allows the input to retrieve users and devices from the Okta user API.


### Setup [_setup_3]

The Okta provider supports two authentication methods:

#### API Token Authentication (Traditional)

In the administration dashboard for your Okta account, navigate to Security>API and in the Tokens tab click the "Create token" button to create a new token. Copy the token value and retain this to configure the provider. Note that the token will not be presented again, so it must be copied now. This value will use given to the provider via the `okta_token` configuration field.

#### OAuth2 Authentication (Recommended)

```{applies_to}
stack: ga 9.2.0
```

For enhanced security, the provider supports OAuth2 authentication using two methods:

##### JWT-Based Authentication

This method uses a private key to sign JWTs for authentication:

1. Create an OAuth2 application in your Okta admin console
2. Configure the application with the required scopes:
   - `okta.users.read`: Read user information
   - `okta.devices.read`: Read device information (if collecting devices information is enabled)
3. Generate a private key (RSA) for the application
4. Register the corresponding public key with Okta
5. Configure the provider with the private key

##### Client Secret Authentication

This method uses a client secret for authentication:

1. Create an OAuth2 application in your Okta admin console
2. Configure the application with the required scopes:
   - `okta.users.read`: Read user information
   - `okta.devices.read`: Read device information (if collecting devices information is enabled)
3. Note the client secret from the application configuration
4. Configure the provider with the client secret

This authentication method can also be used for OIN (Okta Integration Network) applications, where the client secret is provided as part of the OIN integration setup.

The necessary API permissions need to be granted in Okta in order for the provider to function properly. Devices API access needs to be activated by Okta support.


### How It Works [_how_it_works_4]


#### Overview [_overview_4]

The Okta provider periodically:

* Contacts the Okta API, retrieving updates for users and devices.

* Updates its internal cache of user metadata.

* Ships updated user/device metadata to Elasticsearch.

Fetching and shipping updates occurs in one of two processes: **full synchronizations** and **incremental updates**. Full synchronizations will send the entire list of users and devices in state, along with write markers to indicate the start and end of the synchronization event. Incremental updates will only send data for changed users and devices during that event. Changes on a user or device can come in many forms, whether it be a change to the user’s metadata, or a user was added or deleted.


#### API Interactions [_api_interactions_3]

The provider periodically retrieves changes to user/device metadata from the Okta User and Device APIs. This is done through calls to:

* [/api/v1/users](https://developer.okta.com/docs/reference/api/users/#list-users)
* [/api/v1/devices](https://developer.okta.com/docs/api/openapi/okta-management/management/tag/Device/#tag/Device/operation/listDevices)

It also read roles permissions, only when the `perms` enrichment is enabled. In that case, the following API is also targeted:

* [/api/v1/iam/roles](https://developer.okta.com/docs/api/openapi/okta-management/management/tags/roleecustompermission)

Updates are tracked by the provider by retaining a record of the time of the last noted update in the returned user list. During provider updates the Okta provider makes use of the Okta API’s query filtering to only request records updated at or since the provider’s recorded last update.

{applies_to}`stack: preview 9.5+` With `use_minimal_state: false`:

* A request that fails with a server error or a network error is retried as the [`request.retry`](#_okta_request_retry_max_attempts) settings say, with API token and OAuth2 authentication alike. OAuth2 token requests are also retried after a 429 (Too Many Requests) response, and share a limit of 10 retries in any five minutes. Requests that enrich individual users share a limit of 20 retries in any five minutes.
* An API request that receives a 429 response waits until the rate limit resets, as the `X-Rate-Limit-Reset` response header says, up to 30 minutes, also when `limit_fixed` is set. Without that header, it waits one second, doubling for each further 429 response. It tries again up to five times, and gives up at the sixth 429 response in a row.
* With a JWK, the OAuth2 token is requested with the first API request, so a failure fails that synchronization, which is retried, and does not stop the input. A key that cannot be used is still reported when the input starts.
* With OAuth2, the access token is sent to a redirect target only as the `request.redirect.*` settings allow.
* An error from the Okta API includes the HTTP status of the response.
* When a request to enrich a user fails, the user keeps the metadata of that kind from the previous synchronization, unless Okta reports that it was not found (404), in which case that metadata is removed. A failure that persists, such as a 403 after the application's permissions change, keeps the earlier metadata and is logged at each synchronization.

In earlier versions, OAuth2 requests that failed with a server or network error were not retried, a 429 response to a request made with an API token was retried without waiting for the rate limit to reset, the OAuth2 access token was sent to every redirect target, a failure to get the first JWK token stopped the input, and a user whose enrichment request failed was stored and published without that metadata.


#### Sending User Metadata to Elasticsearch [_sending_user_metadata_to_elasticsearch]

During a full synchronization, all users/devices stored in state will be sent to the output, while incremental updates will only send users and devices that have been updated. Full synchronizations will be bounded on either side by write marker documents, which will look something like this:

```json
{
    "@timestamp": "2022-11-04T09:57:19.786056-05:00",
    "event": {
        "action": "started",
        "start": "2022-11-04T09:57:19.786056-05:00"
    },
    "labels": {
        "identity_source": "okta-1"
    }
}
```

User documents will show the current state of the user.

Example user document:

```json
{
    "@timestamp": "2023-07-04T09:57:19.786056-05:00",
    "event": {
        "action": "user-discovered",
    },
    "okta": {
        "id": "userid",
        "status": "RECOVERY",
        "created": "2023-06-02T09:33:00.189752+09:30",
        "activated": "0001-01-01T00:00:00Z",
        "statusChanged": "2023-06-02T09:33:00.189752+09:30",
        "lastLogin": "2023-06-02T09:33:00.189752+09:30",
        "lastUpdated": "2023-06-02T09:33:00.189753+09:30",
        "passwordChanged": "2023-06-02T09:33:00.189753+09:30",
        "type": {
            "id": "typeid"
        },
        "profile": {
            "login": "name.surname@example.com",
            "email": "name.surname@example.com",
            "firstName": "name",
            "lastName": "surname"
        },
        "credentials": {
            "password": {},
            "provider": {
                "type": "OKTA",
                "name": "OKTA"
            }
        },
        "_links": {
            "self": {
                "href": "https://localhost/api/v1/users/userid"
            }
        }
    },
    "user": {
        "id": "userid",
    },
    "labels": {
        "identity_source": "okta-1"
    }
}
```

Device documents will show the current state of the device, including any associated users.

Example device document:

```json
{
    "@timestamp": "2023-07-04T09:57:19.786056-05:00",
    "event": {
        "action": "device-discovered",
    },
    "okta": {
        "created": "2019-10-02T18:03:07Z",
        "id": "deviceid",
        "lastUpdated": "2019-10-02T18:03:07Z",
        "profile": {
            "diskEncryptionType": "ALL_INTERNAL_VOLUMES",
            "displayName": "Example Device name 1",
            "platform": "WINDOWS",
            "registered": true,
            "secureHardwarePresent": false,
            "serialNumber": "XXDDRFCFRGF3M8MD6D",
            "sid": "S-1-11-111"
        },
        "resourceAlternateID": "",
        "resourceDisplayName": {
            "sensitive": false,
            "value": "Example Device name 1"
        },
        "resourceID": "deviceid",
        "resourceType": "UDDevice",
        "status": "ACTIVE",
        "_links": {
            "activate": {
                "hints": {
                    "allow": [
                        "POST"
                    ]
                },
                "href": "https://localhost/api/v1/devices/deviceid/lifecycle/activate"
            },
            "self": {
                "hints": {
                    "allow": [
                        "GET",
                        "PATCH",
                        "PUT"
                    ]
                },
                "href": "https://localhost/api/v1/devices/deviceid"
            },
            "users": {
                "hints": {
                    "allow": [
                        "GET"
                    ]
                },
                "href": "https://localhost/api/v1/devices/deviceid/users"
            }
        },
        "users": [
            {
                "id": "userid",
                "status": "RECOVERY",
                "created": "2023-05-14T13:37:20Z",
                "activated": "0001-01-01T00:00:00Z",
                "statusChanged": "2023-05-15T01:50:30Z",
                "lastLogin": "2023-05-15T01:59:20Z",
                "lastUpdated": "2023-05-15T01:50:32Z",
                "passwordChanged": "2023-05-15T01:50:32Z",
                "type": {
                    "id": "typeid"
                },
                "profile": {
                    "login": "name.surname@example.com",
                    "email": "name.surname@example.com",
                    "firstName": "name",
                    "lastName": "surname"
                },
                "credentials": {
                    "password": {},
                    "provider": {
                        "type": "OKTA",
                        "name": "OKTA"
                    }
                },
                "_links": {
                    "self": {
                        "href": "https://localhost/api/v1/users/userid"
                    }
                }
            }
        ]
    },
    "device": {
        "id": "deviceid",
    },
    "labels": {
        "identity_source": "okta-1"
    }
}
```


### Configuration [_configuration_5]

Example configuration with API token authentication:

```yaml
filebeat.inputs:
- type: entity-analytics
  enabled: true
  id: okta-1
  provider: okta
  dataset: "all"
  enrich_with: ["groups", "roles"]
  sync_interval: "12h"
  update_interval: "30m"
  okta_domain: "your-domain.okta.com"
  okta_token: "your-okta-token"
```

Example configuration with OAuth2 JWT-based authentication:

```yaml
filebeat.inputs:
- type: entity-analytics
  enabled: true
  id: okta-1
  provider: okta
  dataset: "all"
  enrich_with: ["groups", "roles"]
  sync_interval: "12h"
  update_interval: "30m"
  okta_domain: "your-domain.okta.com"
  oauth2: <1>
    enabled: true
    client.id: "your-client-id"
    scopes: ["okta.users.read", "okta.devices.read"]
    token_url: "https://your-domain.okta.com/oauth2/v1/token"
    jwk_file: "/path/to/private-key.jwk"
```
1. {applies_to}`stack: ga 9.2`

Example configuration with OAuth2 client secret authentication:

```yaml
filebeat.inputs:
- type: entity-analytics
  enabled: true
  id: okta-1
  provider: okta
  dataset: "all"
  enrich_with: ["groups", "roles"]
  sync_interval: "12h"
  update_interval: "30m"
  okta_domain: "your-domain.okta.com"
  oauth2: <1>
    enabled: true
    client.id: "your-client-id"
    client.secret: "your-client-secret"
    scopes: ["okta.users.read", "okta.devices.read"]
    token_url: "https://your-domain.okta.com/oauth2/v1/token"
```
1. {applies_to}`stack: ga 9.2`

The `okta` provider supports the following configuration:


#### `okta_domain` [_okta_domain]

The Okta domain. Field is required.

{applies_to}`stack: preview 9.5.8+` When `use_minimal_state` is `true`, the domain may start with `https://`, and a value that isn't a host name or address, optionally followed by a port, is rejected at startup.


#### `okta_token` [_okta_token]

The Okta secret token, used for authentication. Field is required when using API token authentication.


#### `oauth2` [_oauth2]

```{applies_to}
stack: ga 9.2.0
```

OAuth2 configuration for enhanced security authentication. When configured, OAuth2 authentication takes precedence over API token authentication.

##### `oauth2.enabled`

```{applies_to}
stack: ga 9.2.0
```

Enable OAuth2 authentication. Defaults to true if the oauth2 block is present.

##### `oauth2.client.id`

```{applies_to}
stack: ga 9.2.0
```

The OAuth2 client ID from your Okta application.

##### `oauth2.client.secret`

```{applies_to}
stack: ga 9.2.0
```

The OAuth2 client secret from your Okta application.

##### `oauth2.scopes`

```{applies_to}
stack: ga 9.2.0
```

List of OAuth2 scopes required for the application. Common scopes include:
- `okta.users.read`: Read user information
- `okta.devices.read`: Read devices information (if collecting devices information is enabled in `dataset` option)
- `okta.roles.read`: Read role permissions (required when `perms` enrichment is enabled)

##### `oauth2.token_url`

```{applies_to}
stack: ga 9.2.0
```

The OAuth2 token endpoint URL. Typically `https://your-domain.okta.com/oauth2/v1/token`.

{applies_to}`stack: preview 9.5.8+` When `use_minimal_state` is `true`, it must be an absolute `https` URL.

##### `oauth2.jwk_file`

```{applies_to}
stack: ga 9.2.0
```

Path to the JWK file containing the private key.

##### `oauth2.jwk_json`

```{applies_to}
stack: ga 9.2.0
```

JWK JSON content containing the private key.

##### `oauth2.jwk_pem`

```{applies_to}
stack: ga 9.2.0
```

PEM-formatted private key content.

::::{note}
Only one of `oauth2.jwk_file`, `oauth2.jwk_json`, or `oauth2.jwk_pem` must be provided for JWT authentication, or `oauth2.client.secret` must be provided for client secret authentication. The authentication method is automatically determined based on which credentials are provided.
::::


#### `collect_device_details` [_collect_device_details]

Whether the input should collect device and device-associated user details from the Okta API. Device details must be activated on the Okta account for this option.


#### `dataset` [_dataset_2]

The datasets to collect from the API. This can be one of "all", "users" or "devices", or may be left empty for the default behavior which is to collect all entities. When the `dataset` is set to "devices", some user entity data is collected in order to populate the registered users and registered owner fields for each device.


#### `enrich_with` [_enrich_with]

The metadata to enrich users with. This is an array of values that may contain "groups", "roles", "factors", "perms", "devices", "supervises", or "none". If the array only contains "none", no metadata is collected for users. The default behavior is to collect "groups".

Including "perms" causes role permissions to be fetched for each assigned role and stored under `roles[].permissions` in the published event. Because permissions depend on roles, adding "perms" implicitly enables role enrichment even if "roles" is not listed explicitly. This option requires the `okta.roles.read` OAuth2 scope and results in one additional API call per role per user, so it should be enabled with care on large tenants due to Okta API rate limits.

When "devices" is included, each user is enriched with the list of devices enrolled for that user by calling the [List User Devices](https://developer.okta.com/docs/api/openapi/okta-management/management/tags/userresources/other/listuserdevices) API. This requires one additional API request per user, it is disabled by default to help mitigate Okta rate-limit pressure.

The "supervises" option populates the `supervises` field on each user with the list of users they manage. Each entry contains the managed user's `id`, `email`, and `username`. The relationship is derived from the `profile.managerId` field already present in the bulk user fetch, so no additional API calls are required. This option is disabled by default.


#### `sync_interval` [_sync_interval_4]

The interval in which full synchronizations should occur. The interval must be longer than the update interval (`update_interval`) Expressed as a duration string (e.g., 1m, 3h, 24h). Defaults to `24h` (24 hours).


#### `update_interval` [_update_interval_4]

The interval in which incremental updates should occur. The interval must be shorter than the full synchronization interval (`sync_interval`). Expressed as a duration string (e.g., 1m, 3h, 24h). Defaults to `15m` (15 minutes).

{applies_to}`stack: preview 9.5.8+` A failed full synchronization is retried after this interval. Refer to [Failed synchronizations](#_failed_synchronizations).


#### `limit_window` [_limit_window]

The time between Okta API rate limit resets. Expressed as a duration string (e.g., 1m, 3h, 24h). Defaults to `1m` (1 minute).

{applies_to}`stack: preview 9.5.8+` When `use_minimal_state` is `true`, it must be positive.


#### `batch_size` [_batch_size]

```{applies_to}
stack: preview 9.0.1
```

The pagination batch size for requests. If it is zero or negative, the API default is used. The default is 200.

{applies_to}`stack: preview 9.5.8+` When `use_minimal_state` is `true`, a negative value is rejected at startup.


#### `limit_fixed` [_limit_fixed]

The number of requests to allow in each limit window, if set. This parameter should only be set in exceptional cases. When it is set, rate limit information in API responses will be ignored in favor of the fixed limit. The limit is applied separately to each endpoint. Defaults to unset.

{applies_to}`stack: preview 9.5.8+` When `use_minimal_state` is `true`, it must be positive if set.


#### `scratch_dir` [_scratch_dir]

```{applies_to}
stack: preview 9.5.0
```

The directory for the temporary file that holds group membership during a full synchronization. This is only used when `use_minimal_state` is `true`. Defaults to the system temporary directory. The directory must already exist and be writable by Filebeat. Use an absolute path: a relative path is resolved against the working directory of the Filebeat process, not against `path.data`.


#### `request.redirect.forward_headers` [_okta_request_redirect_forward_headers]

When set to `true`, request headers are forwarded when the API responds with a redirect. Headers listed in `request.redirect.sensitive_headers` are removed on redirects to a different host or port, and on redirects from HTTPS to HTTP. Defaults to `false`.


#### `request.redirect.headers_ban_list` [_okta_request_redirect_headers_ban_list]

When `request.redirect.forward_headers` is `true`, all headers except the ones in this list are forwarded. Defaults to `[]`.


#### `request.redirect.sensitive_headers` [_okta_request_redirect_sensitive_headers]
```{applies_to}
stack: ga 9.5+
```

A list of header names that are removed when a redirect goes to a different host or port, or from HTTPS to HTTP. This stops credentials being sent to an unintended origin. Defaults to `["Authorization", "Proxy-Authorization", "Cookie"]`. A list you set replaces the default list.

Set to `[]` to forward all headers regardless of the redirect target. Do this only if the target shares the authentication domain of the API.


#### `request.redirect.max_redirects` [_okta_request_redirect_max_redirects]

The maximum number of redirects to follow for a request. Defaults to `10`.


#### `request.retry.max_attempts` [_okta_request_retry_max_attempts]

The number of times to retry a failed request after the first attempt. Defaults to `5`, so a request is made at most six times. It must be greater than zero. Used only when `use_minimal_state` is `false`.


#### `request.retry.wait_min` [_okta_request_retry_wait_min]

The time to wait before the first retry of a failed request. The wait doubles for each further retry, up to `request.retry.wait_max`. Defaults to `1s`. Used only when `use_minimal_state` is `false`.


#### `request.retry.wait_max` [_okta_request_retry_wait_max]

The longest time to wait before retrying a failed request. Defaults to `1m`. Used only when `use_minimal_state` is `false`.


#### `tracer.enabled` [_tracer_enabled_2]

It is possible to log HTTP requests and responses to the Okta API to a local file-system for debugging configurations. This option is enabled by setting `tracer.enabled` to true and setting the `tracer.filename` value. Additional options are available to tune log rotation behavior. To delete existing logs, set `tracer.enabled` to false without unsetting the filename option.

Enabling this option compromises security and should only be used for debugging.

##### Credential masking [_tracer_masking_okta]
```{applies_to}
stack: ga 9.7+
```

::::{include} /reference/_snippets/filebeat-request-tracer-masking.md
::::

The tracer also masks the values of the `okta_token` and `oauth2.client.secret` settings wherever they appear in the trace, including in headers, URLs, and request and response bodies of any type, if they are at least eight characters long.


::::{include} /reference/_snippets/filebeat-request-tracer-secret-masking.md
::::


#### `tracer.filename` [_tracer_filename_3]

To differentiate the trace files generated from different input instances, a placeholder `*` can be added to the filename and will be replaced with the input instance id. For Example, `http-request-trace-*.ndjson`. The path must point to a target in the okta directory in the [Filebeat logs directory](https://www.elastic.co/docs/reference/beats/filebeat/directory-layout).


### `tracer.maxsize` [_tracer_maxsize]

This value sets the maximum size, in megabytes, the log file will reach before it is rotated. By default logs are allowed to reach 1MB before rotation. Individual request/response bodies will be truncated to 10% of this size.


### Metrics [_metrics_6]

This input exposes metrics under the [HTTP monitoring endpoint](/reference/filebeat/http-endpoint.md). These metrics are exposed under the `/inputs` path. They can be used to observe the activity of the input.

| Metric | Description |
| --- | --- |
| `sync_total` | The total number of full synchronizations. |
| `sync_error` | The number of full synchronizations that failed due to an error. |
| `sync_processing_time` | Histogram of the elapsed full synchronizations times in nanoseconds (time of API contact to items sent to output). |
| `update_total` | The total number of incremental updates. |
| `update_error` | The number of incremental updates that failed due to an error. |
| `update_processing_time` | Histogram of the elapsed incremental updates times in nanoseconds (time of API contact to items sent to output). |

## Operational limits [_operational_limits]

```{applies_to}
stack: preview 9.5.0
```

The following scaling guidance applies to the minimal-state implementation (`use_minimal_state: true`). The legacy implementation has different characteristics.

### EntraID (azure-ad) group scaling

EntraID is the most complex sync path due to group membership graph expansion. The primary scaling factor is **group count**, because each active incremental sync refetches all groups regardless of how many entities changed.

| Groups | API calls per sync | Projected time at 50ms/call |
| --- | --- | --- |
| 100 | ~103 | ~5s |
| 1,000 | ~1,003 | ~50s |
| 5,000 | ~5,003 | ~250s |
| 10,000 | ~10,003 | ~500s |

The ceiling is determined by API call count multiplied by per-call latency. Graph CPU (membership expansion) is negligible relative to network time at all realistic scales. At the default `update_interval` of 15 minutes (900s):

- At 10ms/call latency: supports ~90,000 groups
- At 50ms/call latency: supports ~18,000 groups
- At 100ms/call latency: supports ~9,000 groups

If a sync cannot complete within `update_interval`, the system cannot converge. Increase `update_interval` for larger environments.

### Scratch storage

The EntraID and Okta providers write temporary bbolt files during synchronization when `use_minimal_state` is `true`.

The EntraID membership graph is stored in a temporary file (bbolt) rather than in-memory. This bounds Go heap usage for large directories — the heap holds only the BFS working set, not the full adjacency data. The trade-off is ephemeral disk usage:

- At 2.5M edges (5,000 groups × 500 members), the scratch file is approximately 103 MB.
- Mmap'd pages are OS-reclaimable under memory pressure and do not contribute to OOM kills in cgroup-limited containers.
- Build time is dominated by API call latency, not local I/O.

The Okta provider uses a scratch file to hold group membership during a full synchronization, when users are collected and `groups` is in `enrich_with`, which is the default. No file is created with `dataset: devices`.

The `scratch_dir` provider configuration option overrides the default temporary directory for both providers. The directory must exist and be writable. Use an absolute path: unlike the state files, which are kept under `path.data`, a relative `scratch_dir` is resolved against the working directory of the Filebeat process. Files use the prefix `entcollect-scratch-*`.

A scratch file is removed when the synchronization ends. If Filebeat is killed (for example by SIGKILL or the out-of-memory killer), the file is left behind and nothing removes it later. If stale `entcollect-scratch-*.db` files build up in `scratch_dir`, delete them.

### Rate limiting

EntraID APIs may return 429 (Too Many Requests) with `Retry-After` headers. Throttle wait time is additive to baseline sync duration. For example, at 1,000 groups with a policy of one throttle per 50 requests, expect ~20 throttle events adding ~20s total.

### Request retries and timeouts

```{applies_to}
stack: preview 9.5.8+
```

The Okta provider retries a request that fails with a server error, a 429 (Too Many Requests) response, a timeout, or an empty or unreadable response, up to five attempts with increasing waits. For a 429 response, it waits as long as the `Retry-After` header says, up to 30 minutes. Requests that enrich individual users share a limit of 20 retries in any five minutes. When an enrichment request still fails, the user is published without that enrichment and the synchronization is incomplete (see [`use_minimal_state`](#_use_minimal_state)).

The Okta provider also retries OAuth2 token requests in the same way, except that it doesn't retry a 4xx response other than 429, for example for wrong credentials. In each synchronization, token requests share a limit of 10 retries in any five minutes.

The Azure Active Directory provider retries Microsoft Graph and token requests in the same way, with waits of 1, 2, 4 and 8 seconds between attempts. After a 401 (Unauthorized) response, it gets a new token and tries the request once more. Requests for device owners and registered users share a limit of 20 retries in any five minutes, across all devices. When an MFA, sign-in activity, device owner or registered user request still fails, the user or device is published without that data and the synchronization is incomplete.

The Jamf provider retries token and computer requests in the same way. Each attempt gets a new token if the current one is about to expire, because a long wait after a 429 response can outlast a Jamf token.

None of these providers retries a request that fails certificate verification or that is redirected in a loop.

The Active Directory provider stops waiting for an LDAP request after three minutes, and stops in-flight requests when the input stops.

### Document size

Average per-document payload size (before Elasticsearch indexing overhead):

| Provider | Typical doc size |
| --- | --- |
| EntraID | 93–99 B (fixture baseline; real documents larger with full attributes) |
| Active Directory | ~264 B |
| Okta | ~280 B |
| Jamf | ~524 B (includes hardware/OS inventory) |

At 10,000 users with ~500 B average (realistic with full attributes), each full sync produces ~5 MB of uncompressed payload — modest for Elasticsearch at a 15-minute interval.

::::{note}
This input is experimental and is under active developement. Configuration options and behaviors may change without warning. Use with caution and do not use in production environments.
::::
