{applies_to}`stack: ga 9.7.0` The request tracer masks the values of credentials that it writes, but it does not remove all sensitive data from the trace. Masked values are replaced with `REDACTED`.

The tracer masks:

- The values of the `Authorization`, `Proxy-Authorization`, `Cookie`, `Set-Cookie`, `X-Api-Key` and `X-ApiKeys` headers, and of any other header whose name contains a word that suggests a credential, such as `token`, `key` or `secret`. The scheme of an `Authorization` or `Proxy-Authorization` value, for example `Bearer` or `Basic`, stays visible. The `X-Error-Code` and `X-Ms-Error-Code` headers stay visible.
- The credentials in the URLs in the `Location`, `Content-Location`, `Referer` and `Link` headers, in the same way as in the request URL.
- The values of the `access_token`, `api_key`, `api_token`, `assertion`, `auth_token`, `client_assertion`, `client_key`, `client_secret`, `code_verifier`, `id_token`, `key`, `passwd`, `password`, `private_key`, `refresh_token`, `secret`, `secret_key`, `session_token`, `sig`, `signature`, `subscription_key`, `token`, `X-Amz-Security-Token`, `X-Amz-Signature` and `X-Goog-Signature` URL query parameters, and the user name and password in a URL.
- The values of the `access_token`, `api_key`, `api_token`, `assertion`, `auth_token`, `client_assertion`, `client_key`, `client_secret`, `code_verifier`, `id_token`, `passwd`, `password`, `private_key`, `refresh_token`, `secret`, `secret_key`, `session_token` and `token` fields, at any depth, in form and JSON request and response bodies, including newline-delimited JSON. If one of these fields holds an object or an array, every string within it is masked. A `text/plain` body that is a form is masked as a form, because some token endpoints reply that way.

Names of query parameters and body fields are matched without regard to case, underscores and hyphens, so `access_token`, `access-token` and `accessToken` all match. Names that only contain one of these names, such as `nextPageToken` and `token_type`, do not match, and their values stay visible.

When the tracer masks a value in a query string, a form body or a JSON body, it writes that text again: query and form parameters are sorted, and in a JSON body object keys are sorted and whitespace is removed. To do this it decodes the whole body, which adds CPU and memory use for large responses while the tracer is on.

The tracer does not mask:

- Credentials in body fields, query parameters or headers that have other names.
- Headers whose names join a credential word to another word without a separator, such as `X-AuthToken`. Header names are case-insensitive and the HTTP client changes their case, so the tracer can see `X-Authtoken`, which it does not recognize.
- Bodies that are neither form nor JSON, such as XML or other plain text.

If a form or JSON body contains one of the field names above but cannot be parsed, the tracer logs a fixed message in place of the body.

Trace files are plain files in the logs directory. When the input runs under {{agent}}, diagnostics bundles include them as they were written, so the masking described here is the only redaction applied to them. Review a trace file before you share it.
