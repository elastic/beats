---
navigation_title: "HTTP Action"
applies_to:
  stack: preview 9.7.0
  serverless: preview
---

# HTTP Action input [filebeat-input-http_action]

The HTTP Action input sends HTTP requests on demand when {{filebeat}} runs under {{agent}}. It collects no data and publishes no events. {{kib}} uses it to reach APIs in private networks that only allow outbound connections, with credentials that are applied on the {{agent}} host.

The input isn't meant to be configured by hand, and does nothing when {{filebeat}} runs standalone.

Example configuration:

```yaml
filebeat.inputs:
- type: http_action
  id: my-api
  resource.url: https://jenkins.example.internal
  auth.basic:
    user: elastic
    password: ${JENKINS_PASSWORD}
```

## How it works [filebeat-input-http_action-requests]

{{agent}} passes Fleet `INPUT_ACTION` actions with input type `http_action` to the input. The action name is `request`, and its parameters are `method`, `url`, `headers`, and `body`.

* The URL must use the scheme and host of `resource.url`. The method must be `GET`, `HEAD`, `POST`, `PUT`, `PATCH`, or `DELETE`.
* The input drops any `Authorization`, `Proxy-Authorization`, and `Cookie` headers sent with the action, and adds the credentials from its own `auth` configuration.
* The request is sent once, without retries. Redirects are returned rather than followed.

The action result has the response `status_code`, `headers` as a list of `name`/`value` pairs, `body` as a string of at most 256 KiB, and `truncated`. If the request couldn't be made, the result has an `error` instead.

## Configuration options [filebeat-input-http_action-options]

### `resource.url` [_resource_url_http_action]

The URL of the API. Required. It must use `http` or `https`, and can't contain credentials.

### `resource.timeout` [_resource_timeout_http_action]

The time limit for a request, including reading the response. Default: `30s`.

### `resource.ssl` [_resource_ssl_http_action]

The SSL configuration of the connection, such as the certificate authorities to trust. See [SSL](/reference/filebeat/configuration-ssl.md) for more information.

### `resource.proxy_url` [_resource_proxy_url_http_action]

The proxy to use, in the form `http[s]://<user>:<password>@<server name/ip>:<port>`.

### `auth.basic.user` and `auth.basic.password` [_auth_basic_http_action]

The credentials for basic authentication. Can't be combined with `auth.token`.

### `auth.token.type` and `auth.token.value` [_auth_token_http_action]

The type and value of the token sent in the `Authorization` header, for example `Bearer`. Can't be combined with `auth.basic`.
