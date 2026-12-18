---
navigation_title: "CEL"
mapped_pages:
  - https://www.elastic.co/guide/en/beats/filebeat/current/filebeat-input-cel.html
sub:
  mito_docs: https://pkg.go.dev/github.com/elastic/mito
  mito_version: v1.29.0
applies_to:
  stack: ga 8.6.0
  serverless: ga
---

# Common Expression Language input [filebeat-input-cel]

Use the `cel` input to read messages from a file path or HTTP API with a variety of payloads using the [Common Expression Language (CEL)](https://opensource.google.com/projects/cel) and the [mito]({{mito_docs}}/lib) CEL extension libraries.

CEL is a non-Turing complete language that can perform evaluation of expression in inputs, which can include file and API endpoints using the mito extension library. The `cel` input periodically runs a CEL program that is given an execution environment that may be configured by the user, and publishes the set of events that result from the program evaluation. Optionally the CEL program may return cursor states that will be provided to the next execution of the CEL program. The cursor states may be used to control the behavior of the program.

This input supports:

* Auth

    * Basic
    * Digest
    * {applies_to}`stack: ga 9.3.0` File
    * OAuth2
    * {applies_to}`stack: ga 9.3.0` AWS
    * {applies_to}`stack: ga 9.5+` JWT

* Retrieval at a configurable interval
* Pagination
* Retries
* Rate limiting
* Proxying

Example configurations:

```yaml
filebeat.inputs:
# Fetch your public IP every minute.
- type: cel
  interval: 1m
  resource.url: https://api.ipify.org/?format=json
  program: |
    get(state.url).Body.as(body, {
        "events": [body.decode_json()]
    })
```

or equivalently using the text format from ipify.org

```yaml
filebeat.inputs:
# Fetch your public IP every minute.
- type: cel
  interval: 1m
  resource.url: https://api.ipify.org/?format=text
  program: |
    {
        "events": [{"ip": string(get(state.url).Body)}]
    }
```

```yaml
filebeat.inputs:
- type: cel
  resource.url: http://localhost:9200/_search
  state:
    scroll: 5m
  program: |
    (
        !has(state.cursor) || !has(state.cursor.scroll_id) ?
            post(state.url+"?scroll=5m", "", "")
        :
            post(
                state.url+"/scroll?"+{"scroll_id": [state.cursor.scroll_id]}.format_query(),
                "application/json",
                {"scroll": state.scroll}.encode_json()
            )
    ).as(resp, resp.Body.decode_json().as(body, {
            "events": body.hits.hits,
            "cursor": {"scroll_id": body._scroll_id},
    }))
```

## Execution [_execution]

The execution environment provided for the input includes the functions, macros, and global variables provided by the mito library. A single JSON object is provided as an input accessible through a `state` variable. `state` contains a string `url` field and may contain arbitrary other fields configured via the input’s `state` configuration. If the CEL program saves cursor states between executions of the program, the configured `state.cursor` value will be replaced by the saved cursor prior to execution.

On start the `state` is will be something like this:

```json
{
    "url": <resource address>,
    "cursor": { ... },
    ...
}
```

The `state.url` field will be present and may be an HTTP end-point or a file path. It is the responsibility of the CEL program to handle removing the scheme from a file URL if it is present. The `state.url` field may be mutated during execution of the program, but the mutated state will not be persisted between restarts The `state.url` field must be present in the returned value to ensure that it is available in the next evaluation unless the program has the resource address hard-coded in or it is available from the cursor.

Additional fields may be present at the root of the object and if the program tolerates it, the cursor value may be absent. Only the cursor is persisted over restarts, but all fields in state are retained between iterations of the processing loop except for the produced events array, see below.

If the cursor is present the program should perform and process requests based on its value. If cursor is not present the program must have alternative logic to determine what requests to make.

After completion of a program’s execution it should return a single object with a structure looking like this:

```json
{
    "events": [ <1>
        {...},
        ...
    ],
    "cursor": [ <2>
        {...},
        ...
    ],
    "url": <resource address>,
    "status_code": <HTTP request status code if a network request>,
    "header": <HTTP response headers if a network request>,
    "rate_limit": <HTTP rate limit map if required by API>, <3>
    "want_more": false <4>
}
```

1. The `events` field must be present, but may be empty or null. If it is not empty, it must only have objects as elements. The field should be an array, but in the case of an error condition in the CEL program it is acceptable to return a single object instead of an array; this will be wrapped as an array for publication and an error will be logged. If the single object contains a key, "error", the error value will be used to update the status of the input to report to Elastic Agent. This can be used to more rapidly respond to API failures. It is recommended that the object conforms to ECS field definitions, but this is not enforced. As an alternative to collecting events in this array, the [`emit` macro](#cel-emit-macro) can publish events individually during evaluation.
2. If `cursor` is present it must be either be a single object or an array with the same length as events; each element *i* of the `cursor` will be the details for obtaining the events at and beyond event *i* in the `events` array. If the `cursor` is a single object it is will be the details for obtaining events after the last event in the `events` array and will only be retained on successful publication of all the events in the `events` array.
3. If `rate_limit` is present it must be a map with numeric fields `rate` and `burst`. The `rate_limit` field may also have a string `error` field and other fields which will be logged. If it has an `error` field, the `rate` and `burst` will not be used to set rate limit behavior. The [Limit]({{mito_docs}}@{{mito_version}}/lib#Limit), and [Okta Rate Limit policy]({{mito_docs}}@{{mito_version}}/lib#OktaRateLimit) and [Draft Rate Limit policy]({{mito_docs}}@{{mito_version}}/lib#DraftRateLimit) documentation show how to construct this field.
4. The evaluation is repeated with the new state, after removing the events field, if the "want_more" field is present and true, and a non-zero events array is returned. If the "want_more" field is present after a failed evaluation, it is set to false.


The `status_code`, `header` and `rate_limit` values may be omitted if the program is not interacting with an HTTP API end-point and so will not be needed to contribute to program control.


## Debug state logging [_debug_state_logging]

The CEL input will log the complete state after evaluation when logging at the DEBUG level. This will include any sensitive or secret information kept in the `state` object, and so DEBUG level logging should not be used in production when sensitive information is retained in the `state` object. Values under `state.secret` are always redacted automatically (see [`secret_state`](#secret-state-cel)). See [`redact`](#cel-state-redact) configuration parameters for settings to exclude other sensitive fields from DEBUG logs.


## Emit macro [cel-emit-macro]

```{applies_to}
stack: ga 9.5+
```

The `emit` macro provides an alternative to collecting events in the `events` array. Instead of building a list of events and returning them in state, `emit` publishes each event individually during CEL evaluation. This is useful for processing large payloads — particularly when combined with streaming decompression (`stream_gzip`, `stream_zip`) and lazy JSON decoding (`decode_json_stream_lazy`) — because events are published as they are decoded rather than being held in memory.

### Call forms

```text
// Two-arg: publish each element, no cursor tracking.
<range>.emit(<iterVar>, <valueExpr>)

// Three-arg: publish each element with a per-element cursor.
<range>.emit(<iterVar>, <valueExpr>, <cursorExpr>)
```

The range must be a list or iterable (such as the result of `decode_json_stream_lazy`). For each element, the macro evaluates the value expression, optionally the cursor expression, and publishes the event. Iteration is sequential and cursor ordering is preserved.

The macro returns `{"published": <int>}`. If a cursor expression was provided and at least one event was published, the result also contains `{"cursor": <lastCursor>}`. If iteration stops early due to a decode error, an evaluation error, or a publish failure, the result includes `{"error": <message>}`.

### Cursor bookkeeping

When `emit` is used with cursors (three-arg form), the program must return a single-element `events` array and a corresponding `cursor` so the input can track cursor state for error recovery. The sentinel event is typically dropped by a [filebeat processor](/reference/filebeat/filtering-enhancing-data.md) such as `drop_event` so it is not sent to the output. This is the same pattern used when `want_more` is true with no publishable results.

When `emit` is used without cursors (two-arg form), `events` may be empty.

### Example

Streaming decompression with lazy decode and emit:

```yaml
filebeat.inputs:
- type: cel
  resource.url: https://example.com/api/export
  program: |
    bytes(get(state.url).Body).as(body,
      body.stream_gzip().decode_json_stream_lazy().emit(e, e, state.cursor).as(r,
        has(r.error) ?
          {"events": [{"error": r.error}]}
        :
          {"events": [r], "cursor": [r.cursor]}
      )
    )
  processors:
    - drop_event:
        when:
          has_fields: ["published"]
```

When emit encounters an error, the result map contains an `"error"` key. The example above checks for this with `has(r.error)` and returns an error object instead of advancing the cursor. This prevents the input from skipping past data that was not fully processed.


### Example: Read a compressed tar archive

```{applies_to}
stack: ga 9.7+
```

Read every record in a tar archive of bzip2-compressed NDJSON files, where the archive is itself bzip2-compressed:

```yaml
filebeat.inputs:
- type: cel
  resource.url: https://example.com/api/archive.tar.bz2
  program: |
    bytes(get(state.url).Body).as(body,
      body.stream_bzip2().stream_tar().stream_bzip2().decode_json_stream_lazy().emit(e, e).as(r,
        {"events": []}
      )
    )
```

Use `stream_tar(<index>)` instead of `stream_tar()` to read a single entry. The index is zero-based and counts only regular files. Reading an entry reads and discards everything before it in the archive, so use the form without an index to process several entries. Entries are joined without a separator, so each one should be self-delimiting, as individually compressed files are.

## CEL extension libraries [_cel_extension_libraries]

As noted above the `cel` input provides functions, macros, and global variables to extend the language.

* [AWS v4 request signing]({{mito_docs}}@{{mito_version}}/lib#AWS) {applies_to}`stack: ga 9.1+`

    * [Sign AWS from env]({{mito_docs}}@{{mito_version}}/lib#hdr-Sign_AWS_from_env-AWS)
    * [Sign AWS from shared credentials]({{mito_docs}}@{{mito_version}}/lib#hdr-Sign_AWS_from_shared_credentials-AWS)
    * [Sign AWS from static credentials]({{mito_docs}}@{{mito_version}}/lib#hdr-Sign_AWS_from_static_credentials-AWS)

* [Collections]({{mito_docs}}@{{mito_version}}/lib#Collections)

    * [Collate]({{mito_docs}}@{{mito_version}}/lib#hdr-Collate-Collections)
    * [Drop]({{mito_docs}}@{{mito_version}}/lib#hdr-Drop-Collections)
    * [Drop Empty]({{mito_docs}}@{{mito_version}}/lib#hdr-Drop_Empty-Collections)
    * [Flatten]({{mito_docs}}@{{mito_version}}/lib#hdr-Flatten-Collections)
    * [Front]({{mito_docs}}@{{mito_version}}/lib#hdr-Front-Collections)
    * [Keys]({{mito_docs}}@{{mito_version}}/lib#hdr-Keys-Collections)
    * [Max]({{mito_docs}}@{{mito_version}}/lib#hdr-Max-Collections)
        * list maximum
        * pair maximum
    * [Min]({{mito_docs}}@{{mito_version}}/lib#hdr-Min-Collections)
        * list minimum
        * pair minimum
    * [Sum]({{mito_docs}}@{{mito_version}}/lib#hdr-Sum-Collections)
    * [Tail]({{mito_docs}}@{{mito_version}}/lib#hdr-Tail-Collections)
        * one parameter
        * two parameter
    * [Values]({{mito_docs}}@{{mito_version}}/lib#hdr-Values-Collections)
    * [With]({{mito_docs}}@{{mito_version}}/lib#hdr-With-Collections)
    * [With Replace]({{mito_docs}}@{{mito_version}}/lib#hdr-With_Replace-Collections)
    * [With Update]({{mito_docs}}@{{mito_version}}/lib#hdr-With_Update-Collections)
    * [Zip]({{mito_docs}}@{{mito_version}}/lib#hdr-Zip-Collections)

* [Crypto]({{mito_docs}}@{{mito_version}}/lib#Crypto)

    * [Base64]({{mito_docs}}@{{mito_version}}/lib#hdr-Base64-Crypto)
    * [Base64 Decode]({{mito_docs}}@{{mito_version}}/lib#hdr-Base64_Decode-Crypto)
    * [Base64 Raw]({{mito_docs}}@{{mito_version}}/lib#hdr-Base64_Raw-Crypto)
    * [Base64 Raw Decode]({{mito_docs}}@{{mito_version}}/lib#hdr-Base64_Raw_Decode-Crypto)
    * [Hex]({{mito_docs}}@{{mito_version}}/lib#hdr-Hex-Crypto)
    * [Hex Decode]({{mito_docs}}@{{mito_version}}/lib#hdr-Hex_Decode-Crypto)
    * [MD5]({{mito_docs}}@{{mito_version}}/lib#hdr-MD5-Crypto)
    * [SHA-1]({{mito_docs}}@{{mito_version}}/lib#hdr-SHA_1-Crypto)
    * [SHA-256]({{mito_docs}}@{{mito_version}}/lib#hdr-SHA_256-Crypto)
    * [HMAC]({{mito_docs}}@{{mito_version}}/lib#hdr-HMAC-Crypto)
    * [UUID]({{mito_docs}}@{{mito_version}}/lib#hdr-UUID-Crypto)

* [File]({{mito_docs}}@{{mito_version}}/lib#File) — the file extension is initialized with MIME handlers for "application/gzip", ["application/x-ndjson"]({{mito_docs}}@{{mito_version}}/lib#NDJSON), ["application/zip"]({{mito_docs}}@{{mito_version}}/lib#Zip), ["text/csv; header=absent"]({{mito_docs}}@{{mito_version}}/lib#CSVNoHeader), and ["text/csv; header=present"]({{mito_docs}}@{{mito_version}}/lib#CSVHeader).

    {applies_to}`stack: ga 9.7+` The file extension also has MIME handlers for "application/x-bzip2" and ["application/x-tar"]({{mito_docs}}@{{mito_version}}/lib#Tar).

    * [Dir]({{mito_docs}}@{{mito_version}}/lib#hdr-Dir-File)
    * [File]({{mito_docs}}@{{mito_version}}/lib#hdr-File-File)

* [HTTP]({{mito_docs}}@{{mito_version}}/lib#HTTP)

    * [HEAD]({{mito_docs}}@{{mito_version}}/lib#hdr-HEAD-HTTP)
    * [GET]({{mito_docs}}@{{mito_version}}/lib#hdr-GET-HTTP)
    * [GET Request]({{mito_docs}}@{{mito_version}}/lib#hdr-GET_Request-HTTP)
    * [POST]({{mito_docs}}@{{mito_version}}/lib#hdr-POST-HTTP)
    * [POST Request]({{mito_docs}}@{{mito_version}}/lib#hdr-POST_Request-HTTP)
    * [Request]({{mito_docs}}@{{mito_version}}/lib#hdr-Request-HTTP)
    * [Basic Authentication]({{mito_docs}}@{{mito_version}}/lib#hdr-Basic_Authentication-HTTP)
    * [Do Request]({{mito_docs}}@{{mito_version}}/lib#hdr-Do_Request-HTTP)
    * [Parse URL]({{mito_docs}}@{{mito_version}}/lib#hdr-Parse_URL-HTTP)
    * [Format URL]({{mito_docs}}@{{mito_version}}/lib#hdr-Format_URL-HTTP)
    * [Parse Query]({{mito_docs}}@{{mito_version}}/lib#hdr-Parse_Query-HTTP)
    * [Format Query]({{mito_docs}}@{{mito_version}}/lib#hdr-Format_Query-HTTP)

* [JSON]({{mito_docs}}@{{mito_version}}/lib#JSON)

    * [Encode JSON]({{mito_docs}}@{{mito_version}}/lib#hdr-Encode_JSON-JSON)
    * [Decode JSON]({{mito_docs}}@{{mito_version}}/lib#hdr-Decode_JSON-JSON)
    * [Decode JSON Stream]({{mito_docs}}@{{mito_version}}/lib#hdr-Decode_JSON_Stream-JSON)
    * [Decode JSON Stream Lazy]({{mito_docs}}@{{mito_version}}/lib#hdr-Decode_JSON_Stream_Lazy-JSON) — lazy iterable that decodes concatenated JSON values on demand; accepts bytes, string, or a stream value from `stream_gzip`/`stream_zip` {applies_to}`stack: ga 9.5+`
    * [Decode JSON Stream Lazy String Numbers]({{mito_docs}}@{{mito_version}}/lib#hdr-Decode_JSON_Stream_Lazy_String_Numbers-JSON) {applies_to}`stack: ga 9.5+`

* [XML]({{mito_docs}}@{{mito_version}}/lib#XML) — the XML extension is initialized with XML schema definitions provided via the `xsd` configuration option.

    * [Decode XML]({{mito_docs}}@{{mito_version}}/lib#hdr-Decode_XML-XML)
        * Optional XSD definition in one-parameter form.

* [Limit]({{mito_docs}}@{{mito_version}}/lib#Limit) — the rate limit extension is initialized with [Okta (as "okta")]({{mito_docs}}@{{mito_version}}/lib#OktaRateLimit) and the [Draft Rate Limit (as "draft")]({{mito_docs}}@{{mito_version}}/lib#DraftRateLimit) policies.

    * [Rate Limit]({{mito_docs}}@{{mito_version}}/lib#hdr-Rate_Limit-Limit)

* [MIME]({{mito_docs}}@{{mito_version}}/lib#MIME) — the MIME extension is initialized with MIME handlers for "application/gzip", ["application/x-ndjson"]({{mito_docs}}@{{mito_version}}/lib#NDJSON), ["application/zip"]({{mito_docs}}@{{mito_version}}/lib#Zip), ["text/csv; header=absent"]({{mito_docs}}@{{mito_version}}/lib#CSVNoHeader), and ["text/csv; header=present"]({{mito_docs}}@{{mito_version}}/lib#CSVHeader).

    {applies_to}`stack: ga 9.7+` The MIME extension also has MIME handlers for "application/x-bzip2" and ["application/x-tar"]({{mito_docs}}@{{mito_version}}/lib#Tar).

    * [MIME]({{mito_docs}}@{{mito_version}}/lib#hdr-MIME-MIME)

* [Regexp]({{mito_docs}}@{{mito_version}}/lib#Regexp) — the regular expression extension is initialized with the patterns specified in the user input configuration via the `regexp` field.

    * [RE Match]({{mito_docs}}@{{mito_version}}/lib#hdr-RE_Match)
    * [RE Find]({{mito_docs}}@{{mito_version}}/lib#hdr-RE_Find)
    * [RE Find All]({{mito_docs}}@{{mito_version}}/lib#hdr-RE_Find_All)
    * [RE Find Submatch]({{mito_docs}}@{{mito_version}}/lib#hdr-RE_Find_Submatch)
    * [RE Find All Submatch]({{mito_docs}}@{{mito_version}}/lib#hdr-RE_Find_All_Submatch)
    * [RE Replace All]({{mito_docs}}@{{mito_version}}/lib#hdr-RE_Replace_All)

* [Printf]({{mito_docs}}@{{mito_version}}/lib#Printf)

    * [Sprintf]({{mito_docs}}@{{mito_version}}/lib#hdr-Sprintf-Printf)

* [Strings]({{mito_docs}}@{{mito_version}}/lib#Strings)

    * [String Methods]({{mito_docs}}@{{mito_version}}/lib#hdr-String_Methods-Strings)
    * [String List Methods]({{mito_docs}}@{{mito_version}}/lib#hdr-String_List_Methods-Strings)
    * [Bytes Methods]({{mito_docs}}@{{mito_version}}/lib#hdr-Bytes_Methods-Strings)

* [Time]({{mito_docs}}@{{mito_version}}/lib#Time)

    * [Format]({{mito_docs}}@{{mito_version}}/lib#hdr-Format-Time)
    * [Parse Time]({{mito_docs}}@{{mito_version}}/lib#hdr-Parse_Time-Time)
    * [Round]({{mito_docs}}@{{mito_version}}/lib#hdr-Round-Time) {applies_to}`stack: ga 9.1+`
    * [Truncate]({{mito_docs}}@{{mito_version}}/lib#hdr-Truncate-Time) {applies_to}`stack: ga 9.3+`
    * [Global Variables]({{mito_docs}}@{{mito_version}}/lib#hdr-Global_Variables-Time)
        * Support for [`DateOnly`](https://pkg.go.dev/time#DateOnly), [`DateTime`](https://pkg.go.dev/time#DateTime) and [`TimeOnly`](https://pkg.go.dev/time#TimeOnly) time formats.

* [Try]({{mito_docs}}@{{mito_version}}/lib#Try)

    * [Try]({{mito_docs}}@{{mito_version}}/lib#hdr-Try-Try)
    * [Is Error]({{mito_docs}}@{{mito_version}}/lib#hdr-Is_Error-Try)

* [Debug]({{mito_docs}}@{{mito_version}}/lib#Debug) — the debug handler registers a logger with the name extension `cel_debug` and calls to the CEL `debug` function are emitted to that logger.

    * [Debug]({{mito_docs}}@{{mito_version}}/lib#hdr-Debug)

* [Emit]({{mito_docs}}@{{mito_version}}/lib#Emit) — the emit macro publishes events during CEL evaluation instead of collecting them in the `events` array. See [Emit macro](#cel-emit-macro) for details. {applies_to}`stack: ga 9.5+`

* [Stream]({{mito_docs}}@{{mito_version}}/lib#Stream) — stream producers wrap decompression readers around in-memory bytes, returning an opaque stream value for use with lazy decode functions. {applies_to}`stack: ga 9.5+`

    {applies_to}`stack: ga 9.7+` `stream_bzip2`, `stream_gzip`, and `stream_tar` also accept another stream as their receiver, so you can chain them. For example, you can decompress an archive, then read the files inside it.

    * [stream_bzip2]({{mito_docs}}@{{mito_version}}/lib#hdr-stream_bzip2-Stream) {applies_to}`stack: ga 9.7+`
    * [stream_gzip]({{mito_docs}}@{{mito_version}}/lib#hdr-stream_gzip-Stream)
    * [stream_tar]({{mito_docs}}@{{mito_version}}/lib#hdr-stream_tar-Stream) — the contents of one entry, selected by a zero-based index that counts only regular files, or of all regular file entries joined together. {applies_to}`stack: ga 9.7+`
    * [stream_zip]({{mito_docs}}@{{mito_version}}/lib#hdr-stream_zip-Stream)

* [CSV]({{mito_docs}}@{{mito_version}}/lib#CSV) — lazy CSV stream decoders that produce rows on demand from a stream, bytes, or string value. {applies_to}`stack: ga 9.5+`

    * [decode_csv_stream_lazy]({{mito_docs}}@{{mito_version}}/lib#hdr-Decode_CSV_Stream_Lazy-CSV) — the first row is treated as a header; each subsequent row is returned as a `map<string, string>` keyed by the header values
    * [decode_csv_stream_lazy_no_header]({{mito_docs}}@{{mito_version}}/lib#hdr-Decode_CSV_Stream_Lazy_No_Header-CSV) — each row is returned as a `list<string>` with no header row consumed

* [Lines]({{mito_docs}}@{{mito_version}}/lib#Lines) — lazy line streamer that yields one string per line from a stream, bytes, or string value. {applies_to}`stack: ga 9.5+`

    * [decode_lines]({{mito_docs}}@{{mito_version}}/lib#hdr-Decode_Lines-Lines)


In addition to the extensions provided in the packages listed above, a global variable `useragent` is also provided which gives the user CEL program access to the filebeat user-agent string. By default, this value is assigned to all requests' user-agent headers unless the CEL program has already set the user-agent header value. Programs wishing to not provide a user-agent, should set this header to the empty string, `""`.

Host environment variables are made available via the global map `env`. Only environment variables that have been allow listed via the `allowed_environment` configuration list are visible to the CEL program.

The CEL environment enables the [optional types](https://pkg.go.dev/cel.dev/cel-go/cel#OptionalTypes) library using the version defined [here]({{mito_docs}}@{{mito_version}}/lib#OptionalTypesVersion) and the [two-variable comprehensions extensions](https://pkg.go.dev/cel.dev/cel-go/ext#TwoVarComprehensions) library using the version defined [here]({{mito_docs}}@{{mito_version}}/lib#TwoVarComprehensionVersion).

* Optional types
* Two-variable comprehensions {applies_to}`stack: ga 9.1+`

Additionally, it supports authentication via:

* Basic Authentication
* Digest Authentication
* OAuth2
* file-based headers {applies_to}`stack: ga 9.3+`
* token authentication {applies_to}`stack: ga 9.1+`
* AWS Authentication {applies_to}`stack: ga 9.3+`
* JWT authentication {applies_to}`stack: ga 9.5+`

As described in Mito's [HTTP]({{mito_docs}}@{{mito_version}}/lib#HTTP) documentation, configuration for Basic Authentication or token authentication will only affect direct HEAD, GET and POST method calls, not explicity constructed requests run with `.do_request()`. Configuration for Digest Authentication, file-based headers, OAuth2 or JWT authentication will be used for all requests made from CEL.

Example configurations with authentication:

```yaml
filebeat.inputs:
- type: cel
  auth.basic:
    user: user@domain.tld
    password: P@$$W0₹D
  resource.url: http://localhost
```

```yaml
filebeat.inputs:
- type: cel
  auth.digest:
    user: user@domain.tld
    password: P@$$W0₹D
  resource.url: http://localhost
```

```yaml
filebeat.inputs:
- type: cel
  auth.oauth2:
    client.id: 12345678901234567890abcdef
    client.secret: abcdef12345678901234567890
    token_url: http://localhost/oauth2/token
  resource.url: http://localhost
```

```yaml
filebeat.inputs:
- type: cel
  auth.oauth2:
    client.id: 12345678901234567890abcdef
    client.secret: abcdef12345678901234567890
    token_url: http://localhost/oauth2/token
    user: user@domain.tld
    password: P@$$W0₹D
  resource.url: http://localhost
```

```yaml
filebeat.inputs:
- type: cel
  auth.file:
    path: /etc/elastic/token
    prefix: "Bearer "
    refresh_interval: 10m
  resource.url: http://localhost
```

```yaml
filebeat.inputs:
- type: cel
  auth.token:
    type: Bearer
    value: supersecret_bearer_token
  resource.url: http://localhost
```

```yaml
filebeat.inputs:
- type: cel
  auth.token:
    type: Token
    value: supersecret_token
  resource.url: http://localhost
```

```yaml
filebeat.inputs:
- type: cel
  auth.aws:
    access_key_id:     "AKIAIOSFODNN7EXAMPLE"
    secret_access_key: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
  request.url: https://guardduty.us-east-1.amazonaws.com/detector/abc123/findings
```

```yaml
filebeat.inputs:
- type: cel
  auth.aws:
    credential_profile_name: fb-aws
    shared_credential_file: /etc/filebeat/aws_credentials
  request.url: https://guardduty.us-east-1.amazonaws.com/detector/abc123/findings
```

## Input state [input-state-cel]

The `cel` input keeps a runtime state between requests. This state can be accessed by the CEL program and may contain arbitrary objects.

The state must contain a `url` string and may contain any object the user wishes to store in it.

All objects are stored at runtime, except `cursor`, which has values that are persisted between restarts.


## HTTP rate limit handling [_cel_rate_limiting]

CEL evaluations may return a `rate_limit` object as noted in the [Execution](#_execution) section.
This can either be calculated explicitly in CEL code, or by using the
[`rate_limit`]({{mito_docs}}@{{mito_version}}/lib#hdr-Rate_Limit-Limit) extension function.

If the `rate_limit` extension is used, calculated rate limits are applied directly to the HTTP client
used by the CEL input. This includes uses of `rate_limit` that do not return their results from the
CEL context. {applies_to}`stack: ga 9.3+`


## CEL input and handling numbers [_cel_input_and_numbers]

Numeric values passed in to and out of a CEL evaluation environment are passed as floating point
values. This can sometimes cause issues when the numbers in the input state are expected to be
integers, and may result in unexpected field values being ingested into Elasticsearch documents when
other parts of the ingest pipeline render floating point values with E-notation or add decimal
points to numbers that are expected to be integers. This is most likely to happen when numbers are
large (not within ±10^7^). Above the maximum exact integer representation threshold for double
precision floating point values, within ±2^53^ (±9×10^15^), integer values will lose precision when
they are returned from the CEL evaluation environment. The CEL input will automatically convert
integers outside of the ±2^53^ range to strings in order to prevent loss of precision in these
values, but potentially leading to a situation where some numbers received by the ingest pipeline
are numbers and some are strings. To avoid these issues, when you have large integer values as part
of an evaluation result, convert the field value to a string before returning it, and convert input
numbers to integers explicitly at the start of a CEL program.


## Configuration options [_configuration_options_3]

The `cel` input supports the following configuration options plus the [Common options](#filebeat-input-cel-common-options) described later.


### `interval` [_interval]

Duration between repeated requests. It may make additional pagination requests in response to the initial request if pagination is enabled. Default: `60s`.


### `program` [program-cel]

The CEL program that is executed each polling period. This field is required.


### `max_executions` [max_executions-cel]

`max_executions` is the maximum number of times a CEL program can request to be re-run with a `want_more` field. This is used to ensure that accidental infinite loops do not halt processing. When the execution budget is exceeded, execution will be restarted at the next interval and a warning will be written into the logs. Default: 1000.

The number of executions remaining in the execution budget after the completion of the current evaluation is available within the CEL program by referencing the `remaining_executions` global variable. {applies_to}`stack: ga 9.2+`

### `state` [state-cel]

`state` is an optional object that is passed to the CEL program as the `state` variable on the first execution. Subsequent executions of the program during the life of the input will populate the `state` variable with the return value of the previous execution, but with the `state.events` field removed. Except for the `state.cursor` field, returned `state` data does not persist over restarts.


### `state.cursor` [cursor-cel]

The cursor is an object available as `state.cursor` where arbitrary values may be stored. Cursor state is kept between input restarts and updated after each event of a request has been published. When a cursor is used the CEL program must either create a cursor state for each event that is returned by the program, or a single cursor that reflect the cursor for completion of the full set of events.

```yaml
filebeat.inputs:
# Fetch your public IP every minute and note when the last request was made.
- type: cel
  interval: 1m
  resource.url: https://api.ipify.org/?format=json
  program: |
    get(state.url).Body.as(body, {
        "events": [body.decode_json().with({
            "last_requested_at": has(state.cursor) && has(state.cursor.last_requested_at) ?
                state.cursor.last_requested_at
            :
                now
        })],
        "cursor": {"last_requested_at": now}
    })
```


### `secret_state` [secret-state-cel]

```{applies_to}
stack: ga 9.2+
```

`secret_state` is an optional object holding secret key-value pairs. When configured in a Fleet integration package with `secret: true`, the values are stored encrypted by Fleet and decrypted before being passed to the input.

At runtime, the contents of `secret_state` are placed at `state.secret`, making them available to the CEL program as `state.secret.<key>`. The key `secret` in the top-level `state` configuration is reserved — the input rejects any configuration where `state` contains a `secret` key, since values in `state` cannot be guaranteed to be encrypted in the stored configuration.

`state.secret` is unconditionally added to the redaction list for debug logging, regardless of whether `secret_state` is configured. This means:

- Secrets from `secret_state` are automatically redacted without any `redact` configuration.
- CEL programs that stash sensitive runtime values (such as session tokens) into `state.secret` during execution will also have those values redacted in debug logs.
- If `state.secret` is absent at log time, the redaction is a no-op.
- Values explicitly emitted by CEL `debug()` may include secrets.

```yaml
filebeat.inputs:
- type: cel
  interval: 1m
  resource.url: https://api.example.com/data
  secret_state:
    api_key: "my-secret-api-key"
  program: |
    request("GET", state.url).with({
        "Header": {"X-API-Key": [state.secret.api_key]}
    }).do_request().as(resp, {
        "events": [resp.Body.decode_json()],
        "secret": state.secret,
    })
```

In this example, `state.secret.api_key` holds the API key used in request headers. The `"secret": state.secret` line in the return value preserves the secret state across evaluation loops; like any other state field, it must be included in the program's return value to persist between evaluations.

::::{note}
Enabling `failure_dump` can write secrets (including `state.secret`) to disk, since the dump captures the full CEL evaluation state. This applies to any secrets in state, not only those from `secret_state`.
::::


### `allowed_environment` [environ-cel]

```{applies_to}
stack: ga 8.16.0
```

A list of host environment variable that will be made visible to the CEL execution environment. By default, no environment variables are visible.

```yaml
filebeat.inputs:
# Publish the list of files in $PATH every minute.
- type: cel
  interval: 1m
  resource.url: ""
  allowed_environment:
    - PATH
  program: |
{
  "events": {
    "message": env.?PATH.orValue("").split(":")
      .map(p, try(dir(p)))
      .filter(d, type(d) != type(""))
      .flatten()
      .collate("name")
  }
}
```


### `regexp` [regexp-cel]

A set of named regular expressions that may be used during a CEL program’s execution using the `regexp` extension library. The syntax used for the regular expressions is [RE2](https://github.com/google/re2/wiki/Syntax).

```yaml
filebeat.inputs:
- type: cel
  # Define two regular expressions, 'products' and 'solutions' for use during CEL execution.
  regexp:
    products: '(?i)(Elasticsearch|Beats|Logstash|Kibana)'
    solutions: '(?i)(Search|Observability|Security)'
```


### `xsd` [xsd-cel]

```{applies_to}
stack: ga 8.9.0
```

XML documents may require additional type information to enable correct parsing and ingestion. This information can be provided as an XML Schema Definition (XSD) for XML documents using the `xsd` option. The key under which the XSD information is provided is accessed via the `decode_xml` CEL extension.

```yaml
filebeat.inputs:
- type: cel
  # Provide an XSD, 'order', for use during CEL execution (truncated for example).
  xsd:
    order: |
       <xs:schema xmlns:xs="http://www.w3.org/2001/XMLSchema">
         <xs:element name="order">
           <xs:complexType>
             <xs:sequence>
               <xs:element name="sender" type="xs:string"/>
               <xs:element name="address">
                 <xs:complexType>
                   <xs:sequence>
                     <xs:element name="name" type="xs:string"/>
                     <xs:element name="company" type="xs:string"/>
```

The `xsd` for an XML document structure may be omitted.


### `auth.basic.enabled` [_auth_basic_enabled]

When set to `false`, disables the basic auth configuration. Default: `true`.

::::{note}
Basic auth settings are disabled if either `enabled` is set to `false` or the `auth.basic` section is missing.
::::

::::{note}
Basic auth settings do not affect requests run with `.do_request()`, as explained in [HTTP]({{mito_docs}}@{{mito_version}}/lib#HTTP).
::::


### `auth.basic.user` [_auth_basic_user]

The user to authenticate with.


### `auth.basic.password` [_auth_basic_password]

The password to use.


### `auth.digest.enabled` [_auth_digest_enabled]

```{applies_to}
stack: ga 8.12.0
```

When set to `false`, disables the digest auth configuration. Default: `true`.

::::{note}
digest auth settings are disabled if either `enabled` is set to `false` or the `auth.digest` section is missing.
::::



### `auth.digest.user` [_auth_digest_user]

```{applies_to}
stack: ga 8.12.0
```

The user to authenticate with.


### `auth.digest.password` [_auth_digest_password]

```{applies_to}
stack: ga 8.12.0
```

The password to use.


### `auth.digest.no_reuse` [_auth_digest_no_reuse]

```{applies_to}
stack: ga 8.12.0
```

When set to `true`, Digest Authentication challenges are not reused.


### `auth.file.enabled` [_auth_file_enabled]

```{applies_to}
stack: ga 9.3.0
```

When set to `false`, disables the file auth configuration. Default: `true`.

::::{note}
File auth settings are disabled if either `enabled` is set to `false` or the `auth.file` section is missing.
::::


### `auth.file.path` [_auth_file_path]

```{applies_to}
stack: ga 9.3.0
```

The path to the file containing the authentication value. The file contents are trimmed before use. This field is required when file auth is enabled.

::::{warning}
By default, Filebeat requires the file to have `0600` permissions (read/write for owner only) and will fail to start if the file is more permissive. This security measure helps prevent unauthorized access to credentials. To allow files with different permissions, set [`relaxed_permissions`](#_auth_file_relaxed_permissions) to `true`.

On Windows, POSIX-style permission checking is not enforced. Ensure file security using NTFS file permissions or Access Control Lists (ACLs).
::::


### `auth.file.header` [_auth_file_header]

```{applies_to}
stack: ga 9.3.0
```

The request header that receives the value loaded from `path`. Defaults to `Authorization` when omitted or empty.


### `auth.file.prefix` [_auth_file_prefix]

```{applies_to}
stack: ga 9.3.0
```

An optional prefix that is prepended to the trimmed value from `path` before it is set on the request header. This is commonly used for tokens that require a leading value such as `Bearer `.


### `auth.file.refresh_interval` [_auth_file_refresh_interval]

```{applies_to}
stack: ga 9.3.0
```

How frequently Filebeat rereads the file defined by `path` to pick up changes. Defaults to `1m`. The value must be greater than zero when set.


### `auth.file.relaxed_permissions` [_auth_file_relaxed_permissions]

```{applies_to}
stack: ga 9.3.0
```

When set to `true`, allows the authentication file to have permissions other than `0600`. By default (`false`), Filebeat requires the file to have `0600` permissions and will fail to start if the file is more permissive. This security measure helps prevent unauthorized access to credentials.

::::{warning}
Setting this to `true` reduces security. Only enable this option if you understand the security implications and cannot set the file to `0600` permissions.
::::


### `auth.oauth2.enabled` [_auth_oauth2_enabled]

When set to `false`, disables the oauth2 configuration. Default: `true`.

::::{note}
OAuth2 settings are disabled if either `enabled` is set to `false` or the `auth.oauth2` section is missing.
::::



### `auth.oauth2.provider` [_auth_oauth2_provider]

Used to configure supported oauth2 providers. Each supported provider will require specific settings. It is not set by default. Supported providers are: `azure`, `box`, `google`, `okta`.


### `auth.oauth2.client.id` [_auth_oauth2_client_id]

The client ID used as part of the authentication flow. It is always required except if using `google` as provider. Required for providers: `default`, `azure`, `okta`. For `box`, required when using discrete credentials; not used when `box.config_file` or `box.config_json` is set.


### `auth.oauth2.client.secret` [_auth_oauth2_client_secret]

The client secret used as part of the authentication flow. It is always required except if using `google` or `okta` as provider. Required for providers: `default`, `azure`. For `box`, required when using discrete credentials; not used when `box.config_file` or `box.config_json` is set.


### `auth.oauth2.user` [_auth_oauth2_user]

The user used as part of the authentication flow. It is required for authentication - grant type password. It is only available for provider `default`.


### `auth.oauth2.password` [_auth_oauth2_password]

The password used as part of the authentication flow. It is required for authentication - grant type password. It is only available for provider `default`.

::::{note}
user and password are required for grant_type password. If user and password is not used then it will automatically use the `token_url` and `client credential` method.
::::



### `auth.oauth2.scopes` [_auth_oauth2_scopes]

A list of scopes that will be requested during the oauth2 flow. It is optional for all providers.


### `auth.oauth2.token_url` [_auth_oauth2_token_url]

The endpoint that will be used to generate the tokens during the oauth2 flow. It is required if no provider is specified.

::::{note}
For `azure` provider either `token_url` or `azure.tenant_id` is required.

For `box` provider `token_url` is optional and defaults to `https://api.box.com/oauth2/token`.
::::



### `auth.oauth2.endpoint_params` [_auth_oauth2_endpoint_params]

Set of values that will be sent on each request to the `token_url`. Each param key can have multiple values. Can be set for all providers except `google`.

```yaml
- type: cel
  auth.oauth2:
    endpoint_params:
      Param1:
        - ValueA
        - ValueB
      Param2:
        - Value
```


### `auth.oauth2.auth_style` [_auth_oauth2_auth_style]

```{applies_to}
stack: ga 9.7+
```

Sets how the client ID and client secret are sent in the request to the `token_url`. It is optional. Can be set for the default and `azure` providers. Setting it with the `box`, `google`, or `okta` provider, or with `azure.use_cloud_connectors`, is a configuration error. The values are case-sensitive. Valid values are:

- `in_header`: The client ID and client secret are sent in an HTTP Basic `Authorization` header.
- `in_params`: The client ID and client secret are sent in the request body, with the other parameters.
- `auto_detect`: The input tries `in_header` first. If that request fails, it tries `in_params`, and it keeps using the style that worked until the input restarts. This is the default.

With `auto_detect`, a token server that rejects credentials in the header receives one failed request each time the input starts. To avoid this, set `in_params`.

```yaml
- type: cel
  auth.oauth2:
    client.id: a23fcea2643868ef1a41565a1a8a1c7c
    client.secret: c3VwZXJzZWNyZXQ
    token_url: https://example.com/oauth2/token
    auth_style: in_params
```


### `auth.oauth2.azure.tenant_id` [_auth_oauth2_azure_tenant_id]

Used for authentication when using `azure` provider. Since it is used in the process to generate the `token_url`, it can’t be used in combination with it. It is not required.

For information about where to find it, you can refer to [https://docs.microsoft.com/en-us/azure/active-directory/develop/howto-create-service-principal-portal](https://docs.microsoft.com/en-us/azure/active-directory/develop/howto-create-service-principal-portal).


### `auth.oauth2.azure.resource` [_auth_oauth2_azure_resource]

The accessed WebAPI resource when using `azure` provider. It is not required.


### `auth.oauth2.box.config_file` [_auth_oauth2_box_config_file]

```{applies_to}
stack: ga 9.6.0
```

Path to the `config.json` file downloaded from the Box Developer Console. The file contains all credentials needed to authenticate: client ID, client secret, RSA private key, passphrase, public key ID, and enterprise ID.

::::{note}
Only one of `box.config_file`, `box.config_json`, or discrete credentials (`box.private_key`) may be set. For more information, refer to [https://developer.box.com/guides/authentication/jwt/without-sdk/](https://developer.box.com/guides/authentication/jwt/without-sdk/).
::::


### `auth.oauth2.box.config_json` [_auth_oauth2_box_config_json]

```{applies_to}
stack: ga 9.6.0
```

The Box Developer Console `config.json` content as a raw JSON blob. Use this when the credentials are injected as an environment variable or a secret rather than stored on disk.

::::{note}
Only one of `box.config_file`, `box.config_json`, or discrete credentials (`box.private_key`) may be set. For more information, refer to [https://developer.box.com/guides/authentication/jwt/without-sdk/](https://developer.box.com/guides/authentication/jwt/without-sdk/).
::::


### `auth.oauth2.box.enterprise_id` [_auth_oauth2_box_enterprise_id]

```{applies_to}
stack: ga 9.6.0
```

The Box enterprise ID. Used as the JWT subject when `box.subject_type` is `enterprise` (the default). Not required when using `box.config_file` or `box.config_json`, since the enterprise ID is read from those files.


### `auth.oauth2.box.public_key_id` [_auth_oauth2_box_public_key_id]

```{applies_to}
stack: ga 9.6.0
```

The public key ID from the Box Developer Console, added as the `kid` header of the JWT assertion. Optional for discrete credentials; not used when `box.config_file` or `box.config_json` is set.


### `auth.oauth2.box.private_key` [_auth_oauth2_box_private_key]

```{applies_to}
stack: ga 9.6.0
```

The RSA private key in PKCS#8 PEM form for the Box app. Supports both plain (`BEGIN PRIVATE KEY`) and encrypted (`BEGIN ENCRYPTED PRIVATE KEY`) blocks. When the key is encrypted, provide the passphrase via `box.passphrase`. Required for discrete credentials; not used when `box.config_file` or `box.config_json` is set.


### `auth.oauth2.box.passphrase` [_auth_oauth2_box_passphrase]

```{applies_to}
stack: ga 9.6.0
```

Passphrase for decrypting `box.private_key` when it is an encrypted PKCS#8 key. Leave empty for unencrypted keys. When using `box.config_file` or `box.config_json`, the passphrase is read from the file.


### `auth.oauth2.box.subject_type` [_auth_oauth2_box_subject_type]

```{applies_to}
stack: ga 9.6.0
```

Whether the JWT subject identifies an enterprise service account or a specific user. Accepted values: `enterprise` (default) or `user`. When set to `user`, `box.subject_id` must also be provided.


### `auth.oauth2.box.subject_id` [_auth_oauth2_box_subject_id]

```{applies_to}
stack: ga 9.6.0
```

The Box user ID to impersonate. Required when `box.subject_type` is `user`. Must not be set when `box.subject_type` is `enterprise`.


### `auth.oauth2.google.credentials_file` [_auth_oauth2_google_credentials_file]

The credentials file for Google.

::::{note}
Only one of the credentials settings can be set at once. If none is provided, loading default credentials from the environment will be attempted via ADC. For more information about how to provide Google credentials, please refer to [https://cloud.google.com/docs/authentication](https://cloud.google.com/docs/authentication).
::::



### `auth.oauth2.google.credentials_json` [_auth_oauth2_google_credentials_json]

Your credentials information as raw JSON.

::::{note}
Only one of the credentials settings can be set at once. If none is provided, loading default credentials from the environment will be attempted via ADC. For more information about how to provide Google credentials, please refer to [https://cloud.google.com/docs/authentication](https://cloud.google.com/docs/authentication).
::::



### `auth.oauth2.google.jwt_file` [_auth_oauth2_google_jwt_file]

The JWT Account Key file for Google.

::::{note}
Only one of the credentials settings can be set at once. If none is provided, loading default credentials from the environment will be attempted via ADC. For more information about how to provide Google credentials, please refer to [https://cloud.google.com/docs/authentication](https://cloud.google.com/docs/authentication).
::::



### `auth.oauth2.google.jwt_json` [_auth_oauth2_google_jwt_json]

The JWT Account Key file as raw JSON.

::::{note}
Only one of the credentials settings can be set at once. If none is provided, loading default credentials from the environment will be attempted via ADC. For more information about how to provide Google credentials, please refer to [https://cloud.google.com/docs/authentication](https://cloud.google.com/docs/authentication).
::::



### `auth.oauth2.google.delegated_account` [_auth_oauth2_google_delegated_account]

Email of the delegated account used to create the credentials (usually an admin). Used in combination with `auth.oauth2.google.jwt_file` or `auth.oauth2.google.jwt_json`.


### `auth.oauth2.okta.jwk_file` [_auth_oauth2_okta_jwk_file]

The RSA JWK Private Key file for your Okta Service App which is used for interacting with Okta Org Auth Server to mint tokens with okta.* scopes.

::::{note}
Only one of the credentials settings can be set at once. For more information please refer to [https://developer.okta.com/docs/guides/implement-oauth-for-okta-serviceapp/main/](https://developer.okta.com/docs/guides/implement-oauth-for-okta-serviceapp/main/)
::::



### `auth.oauth2.okta.jwk_json` [_auth_oauth2_okta_jwk_json]

The RSA JWK Private Key JSON for your Okta Service App which is used for interacting with Okta Org Auth Server to mint tokens with okta.* scopes.

::::{note}
Only one of the credentials settings can be set at once. For more information please refer to [https://developer.okta.com/docs/guides/implement-oauth-for-okta-serviceapp/main/](https://developer.okta.com/docs/guides/implement-oauth-for-okta-serviceapp/main/)
::::



### `auth.oauth2.okta.jwk_pem` [_auth_oauth2_okta_jwk_pem]

The RSA JWK private key PEM block for your Okta Service App which is used for interacting with Okta Org Auth Server to mint tokens with okta.* scopes.

::::{note}
Only one of the credentials settings can be set at once. For more information please refer to [https://developer.okta.com/docs/guides/implement-oauth-for-okta-serviceapp/main/](https://developer.okta.com/docs/guides/implement-oauth-for-okta-serviceapp/main/)
::::



### `auth.oauth2.okta.dpop_key_pem` [_auth_oauth2_okta_dpop_key_pem]

```{applies_to}
stack: ga 9.2.0
```

The Demonstrating Proof-of-Possession private key PEM block for your Okta authentication token. When this key is provided, Okta authentication will make use of the [Okta DPoP authentication flow](https://www.okta.com/blog/product-innovation/a-leap-forward-in-token-security-okta-adds-support-for-dpop/).



### `auth.jwt.enabled` [_auth_jwt_enabled]

```{applies_to}
stack: ga 9.5+
```

When set to `false`, disables the JWT authentication configuration. Default: `true`.

::::{note}
JWT authentication settings are disabled if either `enabled` is set to `false` or the `auth.jwt` section is missing. Only one kind of authentication can be enabled.
::::


### `auth.jwt.mode` [_auth_jwt_mode]

```{applies_to}
stack: ga 9.5+
```

How the signed JWT is used. Required. One of:

* `direct`: the JWT is sent as the bearer token (`Authorization: Bearer <jwt>`). No token request is made. This is how Snowflake key-pair authentication works.
* `grant`: the JWT is exchanged for an access token at `auth.jwt.token_url` using the OAuth2 JWT bearer grant (`grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer`). This is how DocuSign and Box work.
* `client_assertion`: the JWT authenticates the client to `auth.jwt.token_url`, which is asked for a token with the client credentials grant (`client_assertion_type=urn:ietf:params:oauth:client-assertion-type:jwt-bearer`). This is how Okta service apps work.

The access token or JWT is refreshed when it expires.

In `grant` and `client_assertion` modes the first token is requested when the input starts, and the input fails to start if the request fails.

The `iat` and `exp` claims of each JWT come from the clock of the host that runs Filebeat. In `grant` and `client_assertion` modes, if the token endpoint rejects the assertion with `invalid_grant` and its response has a `Date` header, the request is retried once with the time from that header, if that time is no more than 24 hours away from the local clock. If it is further away, the original error is returned. Nothing else corrects for a clock that differs from the server's: in `direct` mode, and when a server reports a bad assertion in another way, JWTs signed on a host with a clock that is too far out are rejected.

::::{note}
In `grant` and `client_assertion` modes, the token request and response bodies are written to the request trace log when `resource.tracer` is enabled. They contain the signed assertion, `client.secret` if it is set, and the access token.
::::


### `auth.jwt.private_key` [_auth_jwt_private_key]

```{applies_to}
stack: ga 9.5+
```

The private key used to sign the JWT, in PEM form. Required. These forms are supported:

* PKCS#8, plain (`BEGIN PRIVATE KEY`) or encrypted (`BEGIN ENCRYPTED PRIVATE KEY`).
* PKCS#1 RSA (`BEGIN RSA PRIVATE KEY`), as generated by DocuSign. It must not be encrypted.
* SEC 1 elliptic curve (`BEGIN EC PRIVATE KEY`). It must not be encrypted.

The older PEM encryption (a `Proc-Type: 4,ENCRYPTED` header) is not supported. To use such a key, convert it to encrypted PKCS#8, for example with `openssl pkcs8 -topk8 -v2 aes256`.

The key is parsed when the input starts, so a bad key or passphrase is reported at startup.


### `auth.jwt.passphrase` [_auth_jwt_passphrase]

```{applies_to}
stack: ga 9.5+
```

The passphrase for decrypting `auth.jwt.private_key` when it is an encrypted PKCS#8 key. Leave empty for unencrypted keys.


### `auth.jwt.algorithm` [_auth_jwt_algorithm]

```{applies_to}
stack: ga 9.5+
```

The signing algorithm. One of `RS256`, `RS384`, `RS512`, `ES256`, `ES384` or `ES512`. The key must be of the matching type. Default: `RS256`.


### `auth.jwt.key_id` [_auth_jwt_key_id]

```{applies_to}
stack: ga 9.5+
```

If set, added to the JWT header as the `kid` value.


### `auth.jwt.lifetime` [_auth_jwt_lifetime]

```{applies_to}
stack: ga 9.5+
```

The time between the `iat` and `exp` claims of each JWT. In `direct` mode the default is `59m`, just under the one hour maximum that Snowflake accepts. In the other modes the JWT is used once to get a token, and the default is `45s`, just under the 60 second maximum that Box accepts.


### `auth.jwt.jti` [_auth_jwt_jti]

```{applies_to}
stack: ga 9.5+
```

If `true`, a random `jti` claim is added to each JWT. Default: `false`.


### `auth.jwt.claims` [_auth_jwt_claims]

```{applies_to}
stack: ga 9.5+
```

The claims of the JWT, as a map. `claims.iss` is required and must be a non-empty string. `iat`, `exp` and `jti` are set automatically and must not be included. In `grant` and `client_assertion` modes `aud` defaults to `auth.jwt.token_url`.

Top-level string values may contain the placeholder `%{public_key_sha256}`, which is replaced by the fingerprint of the public key in the form `SHA256:<base64>`. Placeholders in nested values are not expanded.

Claim names cannot contain `.`, because the configuration treats a dot as a path separator.

The placeholder uses `%{...}` rather than `${...}` because the configuration interpolates `${...}` itself.

For example, for Snowflake key-pair authentication:

```yaml
auth.jwt:
  mode: direct
  private_key: ${SNOWFLAKE_PRIVATE_KEY}
  passphrase: ${SNOWFLAKE_PASSPHRASE}
  claims:
    iss: MYORG-MYACCOUNT.MYUSER.%{public_key_sha256}
    sub: MYORG-MYACCOUNT.MYUSER
```

The account and user names must be in upper case. For the account identifier, `.` must be replaced with `-`, and an account locator must not include the region. The user name is the `LOGIN_NAME` of the Snowflake user, not its `NAME`, and it can contain periods. Snowflake can reject a token that has another value for the user with the general error `390144`, "JWT token is invalid".

Snowflake's REST API rejects a request that has no `Accept` header, with error `391902`, and the input does not add one. Set it with `resource.headers`. Snowflake infers the type of the token, so the `X-Snowflake-Authorization-Token-Type` header is optional, but it can be sent in the same way:

```yaml
resource.headers:
  Accept:
    - application/json
  X-Snowflake-Authorization-Token-Type:
    - KEYPAIR_JWT
```

For DocuSign:

```yaml
auth.jwt:
  mode: grant
  token_url: https://account.docusign.com/oauth/token
  private_key: ${DOCUSIGN_PRIVATE_KEY}
  claims:
    iss: <integration key>
    sub: <user ID>
    aud: account.docusign.com
    scope: signature impersonation
```

For the DocuSign developer environment, use `https://account-d.docusign.com/oauth/token` as the `token_url` and `account-d.docusign.com` as `aud`.


### `auth.jwt.token_url` [_auth_jwt_token_url]

```{applies_to}
stack: ga 9.5+
```

The token endpoint. Required in `grant` and `client_assertion` modes, and not allowed in `direct` mode.


### `auth.jwt.client.id` [_auth_jwt_client_id]

```{applies_to}
stack: ga 9.5+
```

If set, sent as `client_id` in the token request. Not allowed in `direct` mode.


### `auth.jwt.client.secret` [_auth_jwt_client_secret]

```{applies_to}
stack: ga 9.5+
```

If set, sent as `client_secret` in the token request. Not allowed in `direct` mode.

::::{note}
The secret is sent in the request body, so it is written to the request trace log when `resource.tracer` is enabled.
::::


### `auth.jwt.scopes` [_auth_jwt_scopes]

```{applies_to}
stack: ga 9.5+
```

The scopes to request, sent as the `scope` parameter. Only allowed in `client_assertion` mode. In `grant` mode, use a `scope` claim.


### `auth.jwt.endpoint_params` [_auth_jwt_endpoint_params]

```{applies_to}
stack: ga 9.5+
```

Additional parameters sent in the token request. Not allowed in `direct` mode. The parameters set by the mode, such as `grant_type` and `assertion`, and `client_id` and `client_secret`, cannot be used.


### `auth.token.enabled` [_auth_token_enabled]

When set to `false`, disables the token authentication configuration. Default: `true`.

::::{note}
Token authentication settings are disabled if either `enabled` is set to `false` or the `auth.token` section is missing.
::::

::::{note}
Token authentication settings do not affect requests run with `.do_request()`, as explained in [HTTP]({{mito_docs}}@{{mito_version}}/lib#HTTP).
::::


### `auth.token.type` [_auth_token_type]

The type of token to authenticate with, for example "Token" or "Bearer".


### `auth.token.value` [_auth_token_value]

The token value to use.


### `auth.aws.enabled` [_auth_aws_enabled]

```{applies_to}
stack: ga 9.3.0
```

When set to `false`, disables the file AWS auth configuration. Default: `true`.

::::{note}
AWS auth settings are disabled if either `enabled` is set to `false` or the `auth.aws` section is missing.
::::

### `auth.aws.access_key_id` [_auth_aws_access_key_id]

```{applies_to}
stack: ga 9.3.0
```

The AWS access key ID. It should be used with [`auth.aws.secret_access_key`](#_auth_aws_secret_access_key).

### `auth.aws.secret_access_key` [_auth_aws_secret_access_key]

```{applies_to}
stack: ga 9.3.0
```

The AWS secret access key. It should be used with [`auth.aws.access_key_id`](#_auth_aws_access_key_id).

::::{note}
Use either direct keys ([`auth.aws.access_key_id`](#_auth_aws_access_key_id) and [`auth.aws.secret_access_key`](#_auth_aws_secret_access_key)) or a shared credentials file ([`auth.aws.shared_credential_file`](#_auth_aws_shared_credential_file)). If both are set, the direct keys take precedence.

If neither the direct keys nor the shared credentials file is set, AWS SDK [LoadDefaultConfig](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/config#LoadDefaultConfig) will be used.
::::

### `auth.aws.session_token` [_auth_aws_session_token]

```{applies_to}
stack: ga 9.3.0
```

The AWS session token that can be optionally set when direct keys ([`auth.aws.access_key_id`](#_auth_aws_access_key_id) and [`auth.aws.secret_access_key`](#_auth_aws_secret_access_key)) are used.

### `auth.aws.shared_credential_file` [_auth_aws_shared_credential_file]

```{applies_to}
stack: ga 9.3.0
```

The path of the AWS shared credentials file.

::::{note}
Use either direct keys ([`auth.aws.access_key_id`](#_auth_aws_access_key_id) and [`auth.aws.secret_access_key`](#_auth_aws_secret_access_key)) or a shared credentials file ([`auth.aws.shared_credential_file`](#_auth_aws_shared_credential_file)). If both are set, the direct keys take precedence.

If neither the direct keys nor the shared credentials file is set, AWS SDK [LoadDefaultConfig](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/config#LoadDefaultConfig) will be used.
::::

### `auth.aws.credential_profile_name` [_auth_aws_credential_profile_name]

```{applies_to}
stack: ga 9.3.0
```

The profile name of the AWS shared credentials file. This is optional and can be used with [`auth.aws.shared_credential_file`](#_auth_aws_shared_credential_file).

### `auth.aws.role_arn` [_auth_aws_role_arn]

```{applies_to}
stack: ga 9.3.0
```

The IAM Role ARN to assume. Assume-role authentication is layered on top of the base credentials, which may come from a direct access key, a shared credentials file, or the default SDK configuration. The assume-role request will use whichever credentials have already been established.

### `auth.aws.external_id` [_auth_aws_external_id]

```{applies_to}
stack: ga 9.3.0
```

Specifies the external ID to use for every IAM assume-role request. This is optional and can be used when [`auth.aws.role_arn`](#_auth_aws_role_arn) is configured.

### `auth.aws.assume_role.duration` [_auth_aws_assume_role_duration]

```{applies_to}
stack: ga 9.3.0
```

Specifies the duration of the credentials retrieved by the IAM assume-role. This is optional and can be used when [`auth.aws.role_arn`](#_auth_aws_role_arn) is configured.

### `auth.aws.assume_role.expiry_window` [_auth_aws_assume_expiry_window]

```{applies_to}
stack: ga 9.3.0
```

Specifies the credentials retrieved by the IAM assume-role to trigger refreshing prior to the credentials actually expiring. This is optional and can be used when [`auth.aws.role_arn`](#_auth_aws_role_arn) is configured.

### `auth.aws.service_name` [_auth_aws_service_name]

```{applies_to}
stack: ga 9.3.0
```

Specifies the AWS service name that will be used in the v4 signing process. This is optional and if not set it will be inferred by the request URL.

### `auth.aws.default_region` [_auth_aws_default_region]

```{applies_to}
stack: ga 9.3.0
```

Specifies the AWS region that will be used in the v4 signing process. This is optional and if not set it will be inferred by the request URL.

### `otel.trace` [_otel_trace]

```{applies_to}
stack: beta 9.4.0
```

OpenTelemetry tracing is activated using OTel-standard environment variables. You can use input settings to override the default span attribute redaction behavior.

To turn off trace export for this input, set the `BEATS_OTEL_TRACES_DISABLE` environment variable. This variable is specific to {{beats}} and isn't part of the OTel specification. It takes a comma-separated list of input names, matched exactly and case-sensitively. For this input, include `cel`:

```sh
export BEATS_OTEL_TRACES_DISABLE="cel"
```

When the input's name is in that list, the input doesn't create a span exporter and doesn't export spans, even if `OTEL_TRACES_EXPORTER` is set. The other tracing variables are still read, so an invalid value, such as an unsupported exporter name or a malformed `OTEL_EXPORTER_OTLP_HEADERS` value, still causes the input to fail. Spans are still created, and trace and span IDs still appear in logs. Leaving the variable unset, empty, or without `cel` in it keeps the behavior described above.

By default, the value of an HTTP header or query string parameter will be redacted in span attributes if its name contains a word that suggests sensitive data and its full name isn't in a list of known-safe names.

The following settings can override the default behavior for specific full names.

### `otel.trace.redacted` [_otel_trace_redacted]

A list of headers and query string parameters that should have their values redacted in OpenTelemetry tracing span attributes. Not case sensitive.

### `otel.trace.unredacted` [_otel_trace_unredacted]

A list of headers and query string parameters that should not have their values redacted in OpenTelemetry tracing span attributes. Not case sensitive.

### `resource.url` [resource-parameters]

The URL of the HTTP API. Required.

The API endpoint may be accessed via unix socket and Windows named pipes by adding  `+unix` or `+npipe` to the URL scheme, for example, `http+unix:///var/socket/`.


### `resource.headers` [_resource_headers]

```{applies_to}
stack: ga 8.18.1
```

Headers to be added to all requests. Headers are added before authentication headers, so any collision between headers in this configuration and authentication headers will result in the colliding headers here not being included in requests. Header values must be provided as an array.

```yaml
filebeat.inputs:
# Fetch your public IP every minute.
- type: cel
  interval: 1m
  resource.url: https://api.ipify.org/?format=text
  resource.headers:
    Custom-Header:
      - Value
    Other-Custom-Header:
      - Other value
  resource.proxy_url: http://proxy.example:8080
  program: |
    {
        "events": [{"ip": string(get(state.url).Body)}]
    }
```

### `resource.timeout` [_resource_timeout]

Duration before declaring that the HTTP client connection has timed out. Valid time units are `ns`, `us`, `ms`, `s`, `m`, `h`. Default: `30s`.


### `resource.ssl` [_resource_ssl]

This specifies SSL/TLS configuration. If the ssl section is missing, the host’s CAs are used for HTTPS connections. See [SSL](/reference/filebeat/configuration-ssl.md) for more information.


### `resource.proxy_url` [_resource_proxy_url]

This specifies proxy configuration in the form of `http[s]://<user>:<password>@<server name/ip>:<port>`. Proxy headers may be configured using the `resource.proxy_headers` field which accepts a set of key/value pairs.

```yaml
filebeat.inputs:
# Fetch your public IP every minute.
- type: cel
  interval: 1m
  resource.url: https://api.ipify.org/?format=text
  resource.proxy_url: http://proxy.example:8080
  program: |
    {
        "events": [{"ip": string(get(state.url).Body)}]
    }
```


### `resource.keep_alive.disable` [_resource_keep_alive_disable]

This specifies whether to disable keep-alives for HTTP end-points. Default: `true`.


### `resource.keep_alive.max_idle_connections` [_resource_keep_alive_max_idle_connections]

The maximum number of idle connections across all hosts. Zero means no limit. Default: `0`.


### `resource.keep_alive.max_idle_connections_per_host` [_resource_keep_alive_max_idle_connections_per_host]

The maximum idle connections to keep per-host. If zero, defaults to two. Default: `0`.


### `resource.keep_alive.idle_connection_timeout` [_resource_keep_alive_idle_connection_timeout]

The maximum amount of time an idle connection will remain idle before closing itself. Valid time units are `ns`, `us`, `ms`, `s`, `m`, `h`. Zero means no limit. Default: `0s`.


### `resource.retry.max_attempts` [_resource_retry_max_attempts]

The maximum number of retries for the HTTP client. Default: `5`.


### `resource.retry.wait_min` [_resource_retry_wait_min]

The minimum time to wait before a retry is attempted. Default: `1s`.


### `resource.retry.wait_max` [_resource_retry_wait_max]

The maximum time to wait before a retry is attempted. Default: `60s`.


### `resource.redirect.follow` [_resource_redirect_follow]

```{applies_to}
stack: ga 9.6.0
```

When set to `false` redirects are not followed and the redirect response is returned to the CEL program, which can then read its status code and `Location` header. Default: `true`.


### `resource.redirect.forward_headers` [_resource_redirect_forward_headers]

When set to `true` request headers are forwarded in case of a redirect. Headers listed in `redirect.sensitive_headers` are removed automatically on cross-origin or HTTPS-to-HTTP redirects. Default: `false`.


### `resource.redirect.headers_ban_list` [_resource_redirect_headers_ban_list]

When `redirect.forward_headers` is set to `true`, all headers *except* the ones defined in this list will be forwarded. Default: `[]`.


### `resource.redirect.sensitive_headers` [_resource_redirect_sensitive_headers]

```{applies_to}
stack: ga 9.3+
```

A list of header names that are automatically removed when a redirect crosses to a different host or downgrades from HTTPS to HTTP. This prevents credential leakage to unintended origins. Default: `["Authorization", "Proxy-Authorization", "Cookie"]`.

Set to `[]` to disable cross-origin header stripping and forward all headers regardless of the redirect target (not recommended unless the target shares the same authentication domain).


### `resource.redirect.max_redirects` [_resource_redirect_max_redirects]

The maximum number of redirects to follow for a request. Default: `10`.


### `resource.max_body_size` [_resource_max_body_size]

```{applies_to}
stack: ga 8.18.1
```

The maximum size of a response body that will be accepted by the client if non-zero. Bodies that are too large will result in an error, "response body too big". Default: `0`.


### `resource.rate_limit.limit` [resource-rate-limit]

The value of the response that specifies the maximum overall resource request rate.


### `resource.rate_limit.burst` [_resource_rate_limit_burst]

The maximum burst size. Burst is the maximum number of resource requests that can be made above the overall rate limit.


### `resource.tracer.enable` [_resource_tracer_enable]

It is possible to log HTTP requests and responses in a CEL program to a local file-system for debugging configurations. This option is enabled by setting `resource.tracer.enabled` to true and setting the `resource.tracer.filename` value. Additional options are available to tune log rotation behavior. To delete existing logs, set `resource.tracer.enabled` to false without unsetting the filename option.

Enabling this option compromises security and should only be used for debugging.

#### Credential masking [_resource_tracer_masking]
```{applies_to}
stack: ga 9.7+
```

::::{include} /reference/_snippets/filebeat-request-tracer-masking.md
::::

The tracer also masks the values of these settings wherever they appear in the trace, including in headers, URLs, and request and response bodies of any type, if they are at least eight characters long:

- `auth.basic.password`, `auth.digest.password`, and `auth.token.value`
- `auth.oauth2.client.secret` and `auth.oauth2.password`
- `auth.aws.secret_access_key` and `auth.aws.session_token`
- `auth.jwt.client.secret`
- Every value in `secret_state`
- The values of the fields in the `state` setting that `redact.fields` lists

The tracer does not know values that the program fetches while it runs.

::::{include} /reference/_snippets/filebeat-request-tracer-secret-masking.md
::::


### `resource.tracer.filename` [_resource_tracer_filename]

To differentiate the trace files generated from different input instances, a placeholder `*` can be added to the filename and will be replaced with the input instance id. For Example, `http-request-trace-*.ndjson`. The path must point to a target in the cel directory in the [Filebeat logs directory](https://www.elastic.co/docs/reference/beats/filebeat/directory-layout).

Setting `resource.tracer.filename` with `resource.tracer.enable` set to false will cause any existing trace logs matching the filename option to be deleted.


### `resource.tracer.maxsize` [_resource_tracer_maxsize]

This value sets the maximum size, in megabytes, the log file will reach before it is rotated. By default logs are allowed to reach 1MB before rotation. Individual request/response bodies will be truncated to 10% of this size.


### `resource.tracer.maxage` [_resource_tracer_maxage]

This specifies the number days to retain rotated log files. If it is not set, log files are retained indefinitely.


### `resource.tracer.maxbackups` [_resource_tracer_maxbackups]

The number of old logs to retain. If it is not set all old logs are retained subject to the `resource.tracer.maxage` setting.


### `resource.tracer.localtime` [_resource_tracer_localtime]

Whether to use the host’s local time rather that UTC for timestamping rotated log file names.


### `resource.tracer.compress` [_resource_tracer_compress]

This determines whether rotated logs should be gzip compressed.


### `redact` [cel-state-redact]

```{applies_to}
stack: ga 8.7.0
```

During debug level logging, the `state` object and the resulting evaluation result are included in logs. This may result in leaking of secrets. In order to prevent this, fields may be redacted or deleted from the logged `state`. The `redact` configuration allows users to configure this field redaction behavior. For safety reasons if the `redact` configuration is missing a warning is logged.

The `state.secret` field is always redacted automatically (see [`secret_state`](#secret-state-cel)). When `secret_state` is configured and `redact` is not, the missing-redact warning is suppressed.

In the case of no-required redaction an empty `redact.fields` configuration should be used to silence the logged warning.

```yaml
- type: cel
  redact:
    fields: ~
```

As an example, if a user-constructed Basic Authentication request is used in a CEL program the password can be redacted like so

```yaml
filebeat.inputs:
- type: cel
  resource.url: http://localhost:9200/_search
  state:
    user: user@domain.tld
    password: P@$$W0₹D
  redact:
    fields:
      - password
    delete: true
```

Note that fields under the `auth` configuration hierarchy are not exposed to the `state` and so do not need to be redacted. For this reason it is preferable to use these for authentication over the request construction shown above where possible.


### `redact.fields` [_redact_fields]

This specifies fields in the `state` to be redacted prior to debug logging. Fields listed in this array will be either replaced with a `*` or deleted entirely from messages sent to debug logs.

{applies_to}`stack: ga 9.7+` The values of these fields in the `state` setting are also masked in the request trace if they are at least eight characters long, so a value that is not a secret, such as a tenant identifier, is masked there too. See [Credential masking](#_resource_tracer_masking).


### `redact.delete` [_redact_delete]

This specifies whether fields should be replaced with a `*` or deleted entirely from messages sent to debug logs. If delete is `true`, fields will be deleted rather than replaced.


### `failure_dump.enabled` [_failure_dump_enabled]

```{applies_to}
stack: ga 8.18.0
```

It is possible to log CEL program evaluation failures to a local file-system for debugging configurations. This option is enabled by setting `failure_dump.enabled` to true and setting the `failure_dump.filename` value. To delete existing failure dumps, set `failure_dump.enabled` to false without unsetting the filename option.

Enabling this option compromises security and should only be used for debugging.


### `failure_dump.filename` [_failure_dump_filename]

```{applies_to}
stack: ga 8.18.0
```

This specifies a directory path to write failure dumps to. If it is not empty and a CEL program evaluation fails, the complete set of states for the CEL program’s evaluation will be written as a JSON file, along with the error that was reported. This option should only be used when debugging a failure as it imposes a significant performance impact on the input and may potentially use large quantities of memory to hold the full set of states. If a failure dump is configured, it is recommended that data input sizes be reduced to avoid excessive memory consumption, and making dumps that are intractable to analysis. To delete existing failure dumps, set `failure_dump.enabled` to false without unsetting the filename option.


### `record_coverage` [cel-record-coverage]

```{applies_to}
stack: ga 8.18.0
```

This specifies that CEL code evaluation coverage should be recorded and logged in debug logs. This is a developer-only option.


### `actions` [cel-actions]

```{applies_to}
stack: preview 9.7.0
```

When {{filebeat}} runs under {{agent}}, these are requests that {{agent}} can ask the input to make on demand, through Fleet `INPUT_ACTION` actions with input type `cel`. The request uses the input's HTTP client, auth, and `resource` settings. It is sent once, without retries, and redirects are returned rather than followed. The request URL must use the scheme and host of `resource.url`.

Each action has a `name` and a `request` with `method` (default `GET`), `url`, optional `headers`, and optional `body`. These fields are Go templates with `[[` `]]` delimiters, with these values available: `.url` (`resource.url`), `.state` (`state`, with `secret_state` at `.state.secret`), and `.params` (the parameters sent with the action).

```yaml
actions:
  - name: create_issue
    request:
      method: POST
      url: '[[ .url ]]/repos/[[ .params.repo | pathEscape ]]/issues'
      headers:
        Authorization: 'Bearer [[ .state.secret.api_key ]]'
      body: '{"title": [[ json .params.title ]]}'
```

The action result has the response `status_code`, `headers` as a list of `name`/`value` pairs, `body` as a string of at most 256 KiB, and `truncated`. If the request couldn't be made, the result has an `error` instead.


### `action_requests` [cel-action-requests]

```{applies_to}
stack: preview 9.7.0
```

When set to `true`, {{agent}} can send a complete request with the `request` action. Its parameters are `method`, `url`, `headers`, and `body`. The URL must use the scheme and host of `resource.url`. The input drops any `Authorization`, `Proxy-Authorization`, and `Cookie` headers sent with the action, and adds the credentials from its own `auth` configuration. The result has the same shape as for `actions`. Default: `false`.


## Metrics [_metrics_5]

This input exposes metrics under the [HTTP monitoring endpoint](/reference/filebeat/http-endpoint.md). These metrics are exposed under the `/inputs` path. They can be used to observe the activity of the input.

| Metric | Description |
| --- | --- |
| `resource` | URL or path of the input resource. |
| `cel_executions` | Number times the CEL program has been executed. |
| `batches_received_total` | Number of event arrays received. |
| `events_received_total` | Number of events received. |
| `batches_published_total` | Number of event arrays published. |
| `events_published_total` | Number of events published. |
| `cel_processing_time` | Histogram of the elapsed successful CEL program processing times in nanoseconds. |
| `batch_processing_time` | Histogram of the elapsed successful batch processing times in nanoseconds (time of receipt to time of ACK for non-empty batches). |
| `http_request_total` | Total number of processed requests. |
| `http_request_errors_total` | Total number of request errors. |
| `http_request_delete_total` | Total number of `DELETE` requests. |
| `http_request_get_total` | Total number of `GET` requests. |
| `http_request_head_total` | Total number of `HEAD` requests. |
| `http_request_options_total` | Total number of `OPTIONS` requests. |
| `http_request_patch_total` | Total number of `PATCH` requests. |
| `http_request_post_total` | Total number of `POST` requests. |
| `http_request_put_total` | Total number of `PUT` requests. |
| `http_request_body_bytes_total` | Total of the requests body size. |
| `http_request_body_bytes` | Histogram of the requests body size. |
| `http_response_total` | Total number of responses received. |
| `http_response_errors_total` | Total number of response errors. |
| `http_response_1xx_total` | Total number of `1xx` responses. |
| `http_response_2xx_total` | Total number of `2xx` responses. |
| `http_response_3xx_total` | Total number of `3xx` responses. |
| `http_response_4xx_total` | Total number of `4xx` responses. |
| `http_response_5xx_total` | Total number of `5xx` responses. |
| `http_response_body_bytes_total` | Total of the responses body size. |
| `http_response_body_bytes` | Histogram of the responses body size. |
| `http_round_trip_time` | Histogram of the round trip time. |


## Developer tools [_developer_tools]

A stand-alone CEL environment that implements the majority of the CEL input’s Comment Expression Language functionality is available in the [Elastic Mito](https://github.com/elastic/mito) repository. This tool may be used to help develop CEL programs to be used by the input. Installation is available from source by running `go install github.com/elastic/mito/cmd/mito@latest` and requires a Go toolchain.


## Common options [filebeat-input-cel-common-options]

The following configuration options are supported by all inputs.


#### `enabled` [_enabled_4]

Use the `enabled` option to enable and disable inputs. By default, enabled is set to true.


#### `tags` [_tags_4]

A list of tags that Filebeat includes in the `tags` field of each published event. Tags make it easy to select specific events in Kibana or apply conditional filtering in Logstash. These tags will be appended to the list of tags specified in the general configuration.

Example:

```yaml
filebeat.inputs:
- type: cel
  . . .
  tags: ["json"]
```


#### `fields` [filebeat-input-cel-fields]

Optional fields that you can specify to add additional information to the output. For example, you might add fields that you can use for filtering log data. Fields can be scalar values, arrays, dictionaries, or any nested combination of these. By default, the fields that you specify here will be grouped under a `fields` sub-dictionary in the output document. To store the custom fields as top-level fields, set the `fields_under_root` option to true. If a duplicate field is declared in the general configuration, then its value will be overwritten by the value declared here.

```yaml
filebeat.inputs:
- type: cel
  . . .
  fields:
    app_id: query_engine_12
```


#### `fields_under_root` [fields-under-root-cel]

If this option is set to true, the custom [fields](#filebeat-input-cel-fields) are stored as top-level fields in the output document instead of being grouped under a `fields` sub-dictionary. If the custom field names conflict with other field names added by Filebeat, then the custom fields overwrite the other fields.


#### `processors` [_processors_4]

A list of processors to apply to the input data.

See [Processors](/reference/filebeat/filtering-enhancing-data.md) for information about specifying processors in your config.


#### `pipeline` [_pipeline_4]

The ingest pipeline ID to set for the events generated by this input.

::::{note}
The pipeline ID can also be configured in the Elasticsearch output, but this option usually results in simpler configuration files. If the pipeline is configured both in the input and output, the option from the input is used.
::::


::::{important}
The `pipeline` is always lowercased. If `pipeline: Foo-Bar`, then the pipeline name in {{es}} needs to be defined as `foo-bar`.
::::



#### `keep_null` [_keep_null_4]

If this option is set to true, fields with `null` values will be published in the output document. By default, `keep_null` is set to `false`.


#### `index` [_index_4]

If present, this formatted string overrides the index for events from this input (for elasticsearch outputs), or sets the `raw_index` field of the event’s metadata (for other outputs). This string can only refer to the agent name and version and the event timestamp; for access to dynamic fields, use `output.elasticsearch.index` or a processor.

Example value: `"%{[agent.name]}-myindex-%{+yyyy.MM.dd}"` might expand to `"filebeat-myindex-2019.11.01"`.


#### `publisher_pipeline.disable_host` [_publisher_pipeline_disable_host_4]

By default, all events contain `host.name`. This option can be set to `true` to disable the addition of this field to all events. The default value is `false`.

