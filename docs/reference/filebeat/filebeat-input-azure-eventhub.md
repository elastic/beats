---
navigation_title: "Azure Event Hub"
mapped_pages:
  - https://www.elastic.co/guide/en/beats/filebeat/current/filebeat-input-azure-eventhub.html
applies_to:
  stack: ga
  serverless: ga
---

# Azure eventhub input [filebeat-input-azure-eventhub]

Use the `azure-eventhub` input to read messages from an Azure EventHub. The azure-eventhub input implementation is based on the event processor host. EPH is intended to be run across multiple processes and machines while load balancing message consumers more on this here [https://github.com/Azure/azure-event-hubs-go#event-processor-host](https://github.com/Azure/azure-event-hubs-go#event-processor-host), [https://docs.microsoft.com/en-us/azure/event-hubs/event-hubs-event-processor-host](https://docs.microsoft.com/en-us/azure/event-hubs/event-hubs-event-processor-host). 

State such as leases on partitions and checkpoints in the event stream are shared between receivers using an Azure Storage container. For this reason, as a prerequisite to using this input, you must create or use an existing storage account.

Enable internal logs tracing for this input by setting the environment variable `BEATS_AZURE_EVENTHUB_INPUT_TRACING_ENABLED: true`. When enabled, this input will log additional information to the logs. Additional information includes partition ownership, blob lease information, and other internal state.

## Example configurations

### Connection string authentication (processor v1)

**Note:** Processor v1 only supports connection string authentication.

Example configuration using connection string authentication with processor v1:

```yaml
filebeat.inputs:
- type: azure-eventhub
  eventhub: "insights-operational-logs"
  consumer_group: "$Default"
  connection_string: "Endpoint=sb://your-namespace.servicebus.windows.net/;SharedAccessKeyName=RootManageSharedAccessKey;SharedAccessKey=your-shared-access-key"
  storage_account: "your-storage-account"
  storage_account_key: "your-storage-account-key"
  storage_account_container: "your-storage-container"
  processor_version: "v1"
```

### Connection string authentication (processor v2)

Example configuration using connection string authentication with processor v2:

```yaml
filebeat.inputs:
- type: azure-eventhub
  eventhub: "insights-operational-logs"
  consumer_group: "$Default"
  auth_type: "connection_string"
  connection_string: "Endpoint=sb://your-namespace.servicebus.windows.net/;SharedAccessKeyName=RootManageSharedAccessKey;SharedAccessKey=your-shared-access-key"
  storage_account: "your-storage-account"
  storage_account_connection_string: "DefaultEndpointsProtocol=https;AccountName=your-storage-account;AccountKey=your-storage-account-key;EndpointSuffix=core.windows.net"
  storage_account_container: "your-storage-container"
```

### Client secret authentication (processor v2)

```{applies_to}
stack: ga 9.3.0+
```

Example configuration using Azure Active Directory service principal authentication with processor v2:

```yaml
filebeat.inputs:
- type: azure-eventhub
  eventhub: "insights-operational-logs"
  consumer_group: "$Default"
  auth_type: "client_secret"
  eventhub_namespace: "your-namespace.servicebus.windows.net"
  tenant_id: "your-tenant-id"
  client_id: "your-client-id"
  client_secret: "your-client-secret"
  storage_account: "your-storage-account"
  storage_account_container: "your-storage-container"
```

:::{note}
When using `client_secret` authentication, the service principal must have the appropriate Azure RBAC permissions. See [Required permissions](#_required_permissions) for details.
:::

### Managed identity authentication (processor v2)

```{applies_to}
stack: ga 9.2.6+
```

Example configuration using Azure Managed Identity authentication with processor v2. This is ideal for workloads running on Azure VMs, Azure Container Apps, Azure Kubernetes Service (AKS), or other Azure services that support managed identities.

:::{important}
Available starting from {{filebeat}} 9.2.6 and later, 9.3.1 and later, 9.4.0 and later, and {{stack}} 8.19.12 and later.
:::

**System-assigned managed identity:**

```yaml
filebeat.inputs:
- type: azure-eventhub
  eventhub: "insights-operational-logs"
  consumer_group: "$Default"
  auth_type: "managed_identity"
  eventhub_namespace: "your-namespace.servicebus.windows.net"
  storage_account: "your-storage-account"
  storage_account_container: "your-storage-container"
```

**User-assigned managed identity:**

```yaml
filebeat.inputs:
- type: azure-eventhub
  eventhub: "insights-operational-logs"
  consumer_group: "$Default"
  auth_type: "managed_identity"
  eventhub_namespace: "your-namespace.servicebus.windows.net"
  managed_identity_client_id: "your-user-assigned-identity-client-id"
  storage_account: "your-storage-account"
  storage_account_container: "your-storage-container"
```

:::{note}
When using `managed_identity` authentication, the managed identity must have the appropriate Azure RBAC permissions. Refer to [Required permissions](#_required_permissions) for details.
:::

### Workload identity federation (processor v2)

```{applies_to}
stack: ga 9.7
```

For the prerequisites and the identity settings you need to set, refer to [Workload identity federation](#_workload_identity).

```yaml
filebeat.inputs:
- type: azure-eventhub
  processor_version: "v2"
  auth_type: "workload_identity"
  eventhub: "insights-operational-logs"
  eventhub_namespace: "your-namespace.servicebus.windows.net"
  consumer_group: "$Default"
  storage_account: "your-storage-account"
  storage_account_container: "your-storage-container"
```

## Authentication [_authentication]

The azure-eventhub input supports multiple authentication methods. The [`auth_type` configuration option](#_auth_type) controls the authentication method used for both Event Hub and Storage Account.

### Authentication types

The following authentication types are supported:

- **`connection_string`** (default if `auth_type` is not specified): Uses Azure Event Hubs and Storage Account connection strings.
- {applies_to}`stack: ga 9.3.0` **`client_secret`**: Uses Azure Active Directory service principal with client secret credentials.
- {applies_to}`stack: ga 9.2.6+` {applies_to}`stack: ga 8.19.12+` **`managed_identity`**: Uses Azure Managed Identity. Supports both system-assigned and user-assigned managed identities. Available starting from {{filebeat}} 9.2.6 and later, 9.3.1 and later, 9.4.0 and later, and {{stack}} 8.19.12 and later.
- {applies_to}`stack: ga 9.7` **`workload_identity`**: Uses a projected Kubernetes service account token for [workload identity federation](#_workload_identity). Requires processor v2.

### Workload identity federation [_workload_identity]

```{applies_to}
stack: ga 9.7
```

Use workload identity federation to read Event Hubs and write Blob checkpoints from Kubernetes, including clusters outside Azure, without client secrets or connection strings.

Before starting {{filebeat}}:

1. Configure an Entra app registration or user-assigned managed identity to trust your cluster's OpenID Connect (OIDC) issuer, service account subject, and token audience. For setup instructions, refer to [Configure an app to trust an external identity provider](https://learn.microsoft.com/en-us/entra/workload-id/workload-identity-federation-create-trust).
2. Project a Kubernetes service account token with audience `api://AzureADTokenExchange` into the {{filebeat}} container. Kubernetes rotates the file as tokens expire, so keep it mounted for the lifetime of the input.
3. Grant the identity the [required Event Hubs and Blob Storage permissions](#_required_permissions).
4. Set the identity values in the following table.

For each identity value, provide either the input setting or its environment variable. A nonempty input setting takes precedence.

| Input setting | Environment variable |
| --- | --- |
| [`tenant_id`](#_tenant_id) | `AZURE_TENANT_ID` |
| [`client_id`](#_client_id) | `AZURE_CLIENT_ID` |
| [`federated_token_file`](#_federated_token_file) | `AZURE_FEDERATED_TOKEN_FILE` |

Both the Event Hubs consumer and Blob checkpoint storage use these identity settings. For sovereign clouds, configure [`authority_host`](#_authority_host).

This authentication method uses the projected token directly and does not require a managed identity endpoint or sidecar.

### Required permissions [_required_permissions]

When using credential-based authentication, the identity (service principal or managed identity) needs the following Azure RBAC permissions:

**For Azure Event Hubs:**
- `Azure Event Hubs Data Receiver` role on the Event Hubs namespace or Event Hub
- Alternatively, a custom role with the following permissions:
  - `Microsoft.EventHub/namespaces/eventhubs/read`
  - `Microsoft.EventHub/namespaces/eventhubs/consumergroups/read`

**For Azure Storage Account:**
- `Storage Blob Data Contributor` role scoped to the checkpoint container or storage account. Container scope limits access to that container and its blobs. You can assign the role at the container scope before the container exists. The input creates the container if needed. Storage account scope grants access to all containers in the account.
- Alternatively, a custom role with the following permissions:
  - `Microsoft.Storage/storageAccounts/blobServices/containers/read`
  - `Microsoft.Storage/storageAccounts/blobServices/containers/write`
  - `Microsoft.Storage/storageAccounts/blobServices/containers/delete`
  - `Microsoft.Storage/storageAccounts/blobServices/generateUserDelegationKey/action`

For detailed instructions on how to set up an Azure AD service principal and configure permissions, refer to the official Microsoft documentation:

- [Create an Azure service principal with Azure CLI](https://learn.microsoft.com/en-us/cli/azure/create-an-azure-service-principal-azure-cli)
- [Create an Azure AD app registration using the Azure portal](https://learn.microsoft.com/en-us/azure/active-directory/develop/howto-create-service-principal-portal)
- [Assign Azure roles using Azure CLI](https://learn.microsoft.com/en-us/azure/role-based-access-control/role-assignments-cli)
- [Azure Event Hubs authentication and authorization](https://learn.microsoft.com/en-us/azure/event-hubs/authorize-access-azure-active-directory)
- [Authorize access to blobs using Azure Active Directory](https://learn.microsoft.com/en-us/azure/storage/blobs/authorize-access-azure-active-directory)

## Configuration options [_configuration_options]

The `azure-eventhub` input supports the following configuration options:

### `eventhub` [_eventhub]

The name of the eventhub users would like to read from, field required.

### `consumer_group` [_consumer_group]

Optional, we recommend using a dedicated consumer group for the azure input. Reusing consumer groups among non-related consumers can cause unexpected behavior and possibly lost events.

### `auth_type` [_auth_type]

```{applies_to}
stack: ga 9.3.0
```

Specifies the authentication method to use for both Event Hub and Storage Account. If not specified, defaults to `connection_string` for backwards compatibility.

Valid values include:
- `connection_string` (default): Uses connection string authentication. You _must_ provide a [`connection_string`](#_connection_string).
- `client_secret`: Uses Azure Active Directory service principal with client secret credentials.
- {applies_to}`stack: ga 9.2.6+` {applies_to}`stack: ga 8.19.12+` `managed_identity`: Uses Azure Managed Identity. Ideal for workloads running on Azure infrastructure. Available starting from {{filebeat}} 9.2.6 and later, 9.3.1 and later, 9.4.0 and later, and {{stack}} 8.19.12 and later.
- {applies_to}`stack: ga 9.7` `workload_identity`: Uses [workload identity federation](#_workload_identity) for both Event Hubs and Blob Storage. Requires processor v2.

### `connection_string` [_connection_string]

The connection string required to communicate with Event Hubs when using `connection_string` authentication. For more information, refer to [Get an Azure Event Hubs connection string](https://docs.microsoft.com/en-us/azure/event-hubs/event-hubs-get-connection-string).

This option is required if:

* `auth_type` is set to `connection_string`
* `auth_type` is not specified (in which case it defaults to `connection_string` for backwards compatibility)

A Blob Storage account is required to store, retrieve, or update the offset or state of the Event Hub messages. This means that after stopping Filebeat it can resume from where it stopped processing messages.

### `eventhub_namespace` [_eventhub_namespace]

```{applies_to}
stack: ga 9.3.0
```

The fully qualified namespace for the Event Hub. Required when using credential-based authentication methods. Not required when using `connection_string` authentication, as the namespace is embedded in the connection string. Format: `your-eventhub-namespace.servicebus.windows.net`

### `tenant_id` [_tenant_id]

```{applies_to}
stack: ga 9.3.0
```

The Azure Active Directory tenant ID. Required when using `client_secret` authentication for Event Hub or Storage Account.

{applies_to}`stack: ga 9.7` With `workload_identity`, refer to [identity settings](#_workload_identity).

### `client_id` [_client_id]

```{applies_to}
stack: ga 9.3.0
```

The Azure Active Directory application (client) ID. Required when using `client_secret` authentication for Event Hub or Storage Account.

{applies_to}`stack: ga 9.7` With `workload_identity`, refer to [identity settings](#_workload_identity).

### `federated_token_file` [_federated_token_file]

```{applies_to}
stack: ga 9.7
```

The path to the projected Kubernetes service account token file inside the {{filebeat}} container. Used only with `auth_type: workload_identity`. If you don't set this option, {{filebeat}} reads the path from the `AZURE_FEDERATED_TOKEN_FILE` environment variable. For identity settings and deployment prerequisites, refer to [Workload identity federation](#_workload_identity).

### `client_secret` [_client_secret]

```{applies_to}
stack: ga 9.3.0
```

The Azure Active Directory application client secret. Required when using `client_secret` authentication for Event Hub or Storage Account.

### `authority_host` [_authority_host]

```{applies_to}
stack: ga 9.3.0
```

The Azure Active Directory authority host. Optional when using credential-based authentication. Defaults to Azure Public Cloud (`https://login.microsoftonline.com`).

Supported values:
- `https://login.microsoftonline.com` (Azure Public Cloud - default)
- `https://login.microsoftonline.us` (Azure Government)
- `https://login.chinacloudapi.cn` (Azure China)

### `managed_identity_client_id` [_managed_identity_client_id]

```{applies_to}
stack: ga 9.2.6+
```

The client ID of a user-assigned managed identity. Optional when using `managed_identity` authentication. If not specified, the system-assigned managed identity is used.

Use this option when:
- Your Azure resource has multiple user-assigned managed identities and you need to specify which one to use.
- You want to use a user-assigned managed identity instead of the system-assigned managed identity.

:::{important}
Available starting from {{filebeat}} 9.2.6 and later, 9.3.1 and later, 9.4.0 and later, and {{stack}} 8.19.12 and later.
:::

### `storage_account` [_storage_account]

The name of the storage account. Required.

### `storage_account_key` [_storage_account_key]

The storage account key, this key will be used to authorize access to data in your storage account, option is required.

### `storage_account_container` [_storage_account_container]

Optional, the name of the storage account container you would like to store the offset information in.

### `resource_manager_endpoint` [_resource_manager_endpoint]

Optional, by default we are using the azure public environment, to override, users can provide a specific resource manager endpoint in order to use a different azure environment. Ex: [https://management.chinacloudapi.cn/](https://management.chinacloudapi.cn/) for azure ChinaCloud [https://management.microsoftazure.de/](https://management.microsoftazure.de/) for azure GermanCloud [https://management.azure.com/](https://management.azure.com/) for azure PublicCloud [https://management.usgovcloudapi.net/](https://management.usgovcloudapi.net/) for azure USGovernmentCloud Users can also use this in case of a Hybrid Cloud model, where one may define their own endpoints.

This option applies to processor v1 only. Processor v2 derives the storage endpoint suffix from [`authority_host`](#_authority_host) instead.

### `transport` [_transport]

```{applies_to}
stack: ga 9.4+
```

The transport protocol for the Event Hub connection. Default is `amqp`.

Valid values:
- `amqp` (default): standard AMQP 1.0 over TCP port 5671.
- `websocket`: AMQP-over-WebSocket on port 443. Use this when connecting through HTTP proxies or firewalls that block port 5671.

WebSocket transport requires processor v2. If `processor_version` is set to `v1`, validation rejects the configuration.

### `proxy_url` [_proxy_url]

```{applies_to}
stack: ga 9.4+
```

URL of the HTTP proxy to use for outbound connections. Requires processor v2. Applies to the WebSocket Event Hub connection (when `transport` is `websocket`), blob storage requests, and Entra ID credential requests. When unset, proxy configuration falls back to the `HTTPS_PROXY` and `NO_PROXY` environment variables.

:::{note}
When `transport` is `amqp`, the AMQP connection to Event Hub on port 5671 does not use the proxy. Blob storage and Entra ID requests still use it. Set `transport` to `websocket` for full proxy support.
:::

### `proxy_disable` [_proxy_disable]

```{applies_to}
stack: ga 9.4+
```

If `true`, all proxy settings are ignored, including `proxy_url` and the `HTTPS_PROXY` environment variable. Requires processor v2. Default is `false`.

### `processor_version` [_processor_version]

Controls which event processor implementation to use. Default is `v2`.

Valid values:
- `v1`: legacy processor based on the older Azure Event Hub SDK.
- `v2` (default): modern processor based on the current Azure Event Hub SDK.

Switching from v1 to v2 changes the checkpoint storage layout. Existing v1 checkpoints are migrated automatically on first v2 start. Going back to v1 afterwards resumes from stale v1 checkpoints and may cause duplicate events.

### `processor_start_position` [_processor_start_position]

Sets where processor v2 starts reading each partition without a saved checkpoint. With `earliest` (the default), the processor starts at the oldest retained event. With `latest`, it waits for new events. Partitions with saved checkpoints resume from their checkpoints.

{applies_to}`stack: ga 9.7` To replay from a specific time, set `processor_start_position` to a quoted RFC 3339 timestamp. Include `Z` for UTC or a numeric offset, for example `"2026-01-15T19:00:00Z"` or `"2026-01-15T20:00:00+01:00"`. The processor reads retained events that Event Hubs enqueued at or after that time. The value sets the starting point and the processor continues to read new events as they arrive.

### `storage_account_connection_string` [_storage_account_connection_string]

```{applies_to}
stack: ga 9.4+
```

The connection string for the storage account used for checkpoint storage (processor v2 only). When not set, the input attempts to construct it from `storage_account` and `storage_account_key` if both are present.

When using credential-based authentication with processor v2, this option is not needed — the storage account uses the same credentials as Event Hub.

## Metrics [_metrics_3]

This input exposes metrics under the [HTTP monitoring endpoint](/reference/filebeat/http-endpoint.md). These metrics are exposed under the `/inputs` path. They can be used to observe the activity of the input.

| Metric | Description |
| --- | --- |
| `received_messages_total` | Number of messages received from the event hub. |
| `received_bytes_total` | Number of bytes received from the event hub. |
| `sanitized_messages_total` | Number of messages that were sanitized successfully. |
| `processed_messages_total` | Number of messages that were processed successfully. |
| `received_events_total` | Number of events received decoding messages. |
| `sent_events_total` | Number of events that were sent successfully. |
| `processing_time` | Histogram of the elapsed processing times in nanoseconds. |
| `decode_errors_total` | Number of errors that occurred while decoding a message. |
