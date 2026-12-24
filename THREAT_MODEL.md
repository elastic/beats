# Threat model

See the [Security Policy](https://github.com/elastic/.github/blob/main/SECURITY.md) for Elastic projects and [Product Security at Elastic](https://www.elastic.co/product-security) for how to report a vulnerability. Do not report security vulnerabilities through GitHub issues.

This document adds context specific to this repository. It is written for people and automated tools that look for security flaws in Beats, so that they can tell a vulnerability from a bug and from behavior that is by design.

## What this project does and where untrusted input enters

This repository contains the Beats: Go programs that collect logs, metrics, network traffic, audit data and uptime results on a host and ship them to Elasticsearch, Logstash, Kafka, Redis or a file. Almost everything is one Go module (`github.com/elastic/beats/v7`). `libbeat/` and `pkg/` are the shared framework, each Beat (`filebeat/`, `metricbeat/`, `packetbeat/`, `auditbeat/`, `heartbeat/`, `winlogbeat/`) has its own directory, and `x-pack/` holds the Elastic-licensed extensions and the Beats that exist only there (`x-pack/osquerybeat`, `x-pack/dockerlogbeat`). A Beat runs in one of three ways:

- Standalone, configured by the operator with a YAML file, command-line flags, environment variables and a keystore.
- As a process managed by Elastic Agent, which sends it the configuration over a local control connection (`x-pack/libbeat/management`).
- As a receiver inside an OpenTelemetry Collector (`x-pack/filebeat/fbreceiver`, `x-pack/metricbeat/mbreceiver` and the other `*receiver` packages, with the supporting components under `x-pack/otel`).

A Beat usually runs with high privileges, often as root or Administrator, because it has to read other processes' log files, capture packets or receive audit events. A flaw that lets collected data influence what the Beat does therefore tends to have a high impact.

The trust boundary is the configuration. The operator who writes the configuration, or the Fleet policy that Elastic Agent delivers, is trusted. The data that a Beat collects is not. Where a listener can authenticate its clients, authentication is a second boundary: the Beat is meant to be deployed so that clients must authenticate before it accepts their data, and an endpoint that can be configured with authentication and is intentionally left open by the operator is outside this model. Many listeners cannot authenticate their peers at all (raw TCP, UDP, syslog, NetFlow, StatsD, Graphite). For those, whoever can reach the listening address is an untrusted peer, and the operator is expected to restrict who can reach it. Several listeners default to a loopback address, but not all of them: the NetFlow input, for example, listens on all interfaces by default.

Untrusted input:

- Anything a network peer can send to an input or metricset that listens on a network address, up to and including the authentication decision where there is one: the connection, TLS handshake, protocol framing, headers and credentials, decompression, and the parsing of the first request or datagram. For listeners with no authentication mechanism this is every byte they accept, so the parser is the attack surface. The listeners are:
  - Filebeat: `filebeat/input/net/tcp`, `filebeat/input/net/udp`, `filebeat/input/syslog` and `filebeat/input/unix`, with the shared servers in `filebeat/inputsource`; `x-pack/filebeat/input/http_endpoint` (basic authentication, a secret header, HMAC signatures, TLS); `x-pack/filebeat/input/lumberjack` (TLS with client certificates); `x-pack/filebeat/input/netflow`.
  - Metricbeat: the servers in `metricbeat/helper/server` and the metricsets built on them, `metricbeat/module/http/server`, `metricbeat/module/graphite/server` and `x-pack/metricbeat/module/statsd/server`, plus `metricbeat/module/prometheus/remote_write`. The HTTP ones support TLS and nothing else.
- Network traffic that Packetbeat captures. Anyone who can put a packet on a monitored interface controls the input to `packetbeat/decoder` and to the protocol parsers in `packetbeat/protos`, without ever addressing Packetbeat itself.
- Content that a Beat reads from the local system and that other parties can influence. The source is chosen by the operator, but its contents are not trusted:
  - Log lines and files read by the `filestream`, `log`, `container` and `journald` inputs, and the parsers and decoders applied to them (`libbeat/reader`, `x-pack/libbeat/reader`, the decoding processors in `libbeat/processors` and `x-pack/filebeat/processors`). A log line often contains text chosen by a remote, unauthenticated user of the application that wrote it.
  - Windows event log records (`winlogbeat/eventlog`, `winlogbeat/sys/wineventlog`) and Linux audit messages (`auditbeat/module/auditd`).
  - Files that Auditbeat inspects (`auditbeat/module/file_integrity`, including its executable parsers), and the process, user, package, login and socket data read by `x-pack/auditbeat/module/system` and by the Metricbeat `system` module.
  - Container and pod metadata, process names and command lines used to enrich events. The metadata that autodiscover turns into configuration is an exception, see the trusted input below.
- Responses from the systems a Beat polls: the services scraped by Metricbeat modules, the endpoints probed by Heartbeat monitors (`heartbeat/monitors/active`), and the APIs, queues and object stores read by Filebeat inputs such as `httpjson`, `cel`, `streaming`, `aws-s3`, `azure-eventhub`, `gcp-pubsub`, `kafka`, `mqtt` and `redis`. The operator chooses the endpoint, but a response can still be hostile, for example a malformed body, an unexpected redirect or a very large payload.

Partially trusted input:

- Responses from the output a Beat ships to (`libbeat/outputs/elasticsearch`, `libbeat/outputs/logstash`, `libbeat/outputs/kafka`, `libbeat/outputs/redis`), and from the Elasticsearch and Kibana endpoints used for setup and monitoring. The operator has already decided to send that destination all of the collected data, and usually the credentials for it, so a Beat cannot defend its availability against it: a response that crashes the Beat, stalls it, or makes it consume excessive memory or CPU is a bug, not a vulnerability. Report it as a public issue or pull request. Making the connection secure (TLS, certificate verification, a trusted network path) is the operator's responsibility.

  Confidentiality and integrity still hold for such input. A response from a configured output is in scope when it:
  - exposes or alters data or credentials beyond that destination, for example by redirecting authenticated requests to another host;
  - lets the destination run code or corrupt memory in the Beat;
  - or makes the Beat read or write local files it was not configured to touch.

  Something that someone who does not control the configured output can trigger (for example an attacker who can only influence the events that are shipped) is not covered by this category. Assess it as untrusted input.

Trusted input:

- Operator-controlled input. The configuration and everything it can reference: YAML files, `-E` settings and other flags, environment variables, the keystore (`pkg/keystore`), files named in the configuration (certificates, external input and module configurations loaded by `libbeat/cfgfile`), and the contents of `path.home`, `path.config` and `path.data`. This includes programs and expressions written in the configuration, such as JavaScript for the `script` processor (`libbeat/processors/script`), CEL programs and request templates (`x-pack/filebeat/input/cel`, `x-pack/filebeat/input/httpjson`), synthetic journeys for Heartbeat browser monitors (`x-pack/heartbeat/monitors/browser`), SQL queries (`x-pack/metricbeat/module/sql`), osquery queries (`x-pack/osquerybeat`), and output format strings (`libbeat/common/fmtstr`). An attacker who can change the configuration already controls the Beat.
- Elastic Agent and the Fleet policy it applies. A Beat managed by Elastic Agent takes its configuration, its actions and its credentials from the agent over the control connection in `x-pack/libbeat/management`. Whoever controls the agent or the policy controls the Beat. Elastic Agent and Fleet Server have their own repositories.
- Data from an authenticated client of a listener that supports authentication, and what then flows through the pipeline. An authenticated client is not an attacker for availability purposes. Separate clients are still separate principals: one client's data and credentials must not reach another.
- The discovery sources of autodiscover and what the hints builders derive from them (`libbeat/autodiscover`, `x-pack/libbeat/autodiscover/providers`, and `filebeat/autodiscover/builder/hints`, `metricbeat/autodiscover/builder/hints`, `heartbeat/autodiscover/builder/hints`): Kubernetes annotations under the `co.elastic` prefix, Docker container labels, and Nomad task metadata. When hints are enabled, a Beat by design starts inputs, modules and monitors that are selected and configured from this metadata, and they run with the permissions of the Beat. A Filebeat `raw` hint can supply a complete input configuration. A user who can write to a discovery source is treated like a user who can influence the configuration, and the operator is expected to restrict who can write to it or to leave hints disabled. Four limits are enforced in code and are in scope when they can be bypassed: hints have no access to the Beat keystore, a hint can resolve Kubernetes secrets only from the namespace of the workload it belongs to (`pkg/autodiscover/kubernetes/k8skeystore`), Filebeat rejects input types outside `hints.input_allow_list` when that option is enabled, and Filebeat sanitizes the module name taken from a hint. A crash or a resource leak caused by malformed metadata is an ordinary bug.

## Components that matter most / least

Most:

- Listeners with no authentication and the parsers behind them (see the list above), and the code that runs before authentication in the listeners that have it: request handling, body size limits and decompression in `x-pack/filebeat/input/http_endpoint` and `metricbeat/module/prometheus/remote_write`, and the TLS server settings in `pkg/transport/tlscommon`.
- `packetbeat/decoder`, `packetbeat/protos` and the flow and fragment handling around them. Every byte is attacker-controlled and the process usually has packet-capture privileges.
- Parsers for content that crosses a privilege boundary on the host: `libbeat/reader` (multiline, JSON, syslog, container formats), the syslog parser in `filebeat/input/syslog`, `x-pack/filebeat/input/netflow/decoder`, `x-pack/filebeat/processors/decode_cef`, the XML and CSV decoders and `decompress_gzip_field` in `libbeat/processors`, the executable parsers in `auditbeat/module/file_integrity`, and the event rendering in `winlogbeat/sys/wineventlog`.
- Anything that handles credentials: `pkg/keystore`, `pkg/transport/tlscommon`, the output clients under `libbeat/outputs`, the cloud and vendor inputs and modules under `x-pack/filebeat/input` and `x-pack/metricbeat/module`, and the redaction of secrets when configuration is logged, printed or included in diagnostics (`pkg/config`, `pkg/redact`). The questions are whether a credential can end up in a log line, an event, an error message or the monitoring endpoint, and whether it can be sent to a host other than the one it was configured for, for example by following a redirect or a pagination link taken from a response.
- Components that read files, run commands or open connections based on values that can come from collected data, for example an output that builds an index name, topic or key from an event field (`libbeat/outputs/outil`), a processor that performs a lookup for a field value (`libbeat/processors/dns`, `libbeat/processors/add_process_metadata`), an input that follows object names or URLs found in a notification or a response, and the inputs that start a helper process (`filebeat/input/journald`, `x-pack/filebeat/input/unifiedlogs`, `x-pack/osquerybeat`, `x-pack/heartbeat/monitors/browser`).
- Files and sockets that a privileged Beat creates where a less privileged local user could reach them: the registry and state stores (`libbeat/statestore`), the disk queue (`libbeat/publisher/queue/diskqueue`), Unix sockets and named pipes (`filebeat/input/unix`, `libbeat/api`, `x-pack/dockerlogbeat`), log files, and the ownership and permission checks on configuration files (`libbeat/common/config.go`). Symlink and path handling in the file inputs belongs here too.
- The monitoring HTTP endpoint (`libbeat/api`, `libbeat/pprof`). It is disabled by default, binds to `localhost:5066` when enabled and has no authentication. What matters is that it does not expose secrets and does not accept anything that changes the Beat's behavior.
- The autodiscover limits listed under trusted input.
- The Linux seccomp policy (`libbeat/common/seccomp`), which is defense in depth: a way around it is worth reporting, but is not a vulnerability on its own.

Least, still in scope but unlikely to matter: processors that only act on events already inside the pipeline with no outside input (for example `add_fields`, `rename`, `drop_fields`), the `console` and `discard` outputs, the `benchmark` input and module, and the Elasticsearch ingest pipelines, index templates and Kibana dashboards shipped with modules. Those assets run in Elasticsearch and Kibana, so a flaw in how they are executed belongs to those projects.

Generated code is in scope like any other code. Files such as `fields.go`, the `zsyscall_*.go` files and the Ragel-generated parsers are overwritten by `mage update` and `go generate`, so a fix made only in the generated file is lost the next time they run. When you find a flaw in one, say which generator or source file produces it and patch that as well.

Out of scope: `dev-tools/`, `script/`, `tools/`, `testing/`, `docs/`, `deploy/` (example manifests), `.buildkite/`, `.github/`, the `magefile.go` files and `scripts/` directories, every `tests/` and `testdata/` directory, and test-support packages such as `libbeat/common/transport/transptest`, `filebeat/input/inputtest`, `x-pack/otel/oteltest` and `x-pack/otel/oteltestcol`.

## How to exercise it

- Build one Beat from its own directory, for example `cd filebeat && go build .` or `DEV=true mage build`. The Elastic-licensed inputs and modules are only in the binaries built from `x-pack/<beat>`.
- Run it with a small configuration and a throwaway home directory: `./filebeat -e --strict.perms=false -c <file> --path.home <temp dir>`. To test a listener, configure it on a loopback address with the `console` output, for example:

  ```yaml
  filebeat.inputs:
    - type: tcp
      host: "localhost:9000"
  output.console:
    pretty: true
  ```

  Then send input with `nc`, `curl` or a small Go program, depending on the protocol.
- Packetbeat reads a capture file instead of an interface with `-I <file.pcap>`; add `-t` to replay it without delays. The protocol tests keep their captures under `packetbeat/tests/system/pcaps`.
- Run tests for the package you are looking at, for example `go test ./filebeat/input/syslog/...` from the repository root. Do not run the whole test suite: it takes very long, and the integration tests (`-tags integration`) and the Python system tests need Docker and external services.
- Fuzz targets exist for a few parsers. List them with `grep -rl 'func Fuzz' --include='*_test.go' .`, and run one with, for example, `go test ./x-pack/filebeat/processors/decode_cef/cef -run '^$' -fuzz FuzzUnpack -fuzztime 60s`. Most parsers have no fuzz target, so writing one is a good way to confirm a finding.
- Certificates, keys and passwords under `testdata/`, `tests/`, `testing/environments` and the `docker-compose.yml` files are throwaway fixtures for the tests.

## How you rate severity

Elastic Product Security rates severity with the Common Vulnerability Scoring System (CVSS) and publishes advisories as Elastic Security Advisories, as described in [Product Security at Elastic](https://www.elastic.co/product-security). When you score a finding, state the precondition it needs in the terms of this document: which input it enters through, whether that input is untrusted, partially trusted or trusted, and whether the listener involved has authentication configured. A finding that needs a non-default configuration should say which setting, and whether that setting is a common deployment or an explicit opt-out of a protection.

## What threats are out of scope

- Anything that needs control over the configuration, the command line, environment variables, the keystore, or the files in `path.home`, `path.config` and `path.data`, and anything that needs control over Elastic Agent or the Fleet policy. This includes what the programs written into the configuration can do: JavaScript in the `script` processor, CEL programs, `httpjson` templates, browser monitor journeys, SQL and osquery queries.
- Anything that needs the privileges the Beat itself runs with, or higher. That a Beat running as root can read sensitive files, capture traffic or query the container runtime is its purpose. A less privileged local user gaining something through a file, socket or pipe that the Beat creates is in scope.
- Inputs, modules or monitors being created, or their settings being influenced, through autodiscover metadata (hint annotations, labels, tags and similar) by someone who has write access to that discovery source. This is how hints-based autodiscover works. The exceptions are the limits listed under trusted input.
- Behavior the operator opted into explicitly, such as `ssl.verification_mode: none`, an output or listener without TLS, `--strict.perms=false`, or enabling the monitoring endpoint or `http.pprof` on a non-loopback address.
- A listener that supports authentication and runs with none configured. As the trust boundary above says, such an endpoint is outside this model. That covers both the fact that it accepts data from anyone and any flaw that can only be reached because it was left open, for example in the handling of a request body. A flaw in the code that runs before the authentication decision stays in scope, because it can be reached when authentication is configured too.
- A listener that has no authentication mechanism accepting data from anyone who can reach it. Who can reach it is the operator's deployment decision. A parser flaw reachable through such a listener is in scope, because the operator has no authentication to turn on.
- Anything that needs a valid client credential for a listener that has authentication configured. A payload from an authenticated client that crashes, stalls or exhausts memory in an input, a processor or an output is a bug and should be reported as one. The exception is a flaw that breaks isolation between clients.
- Availability impact caused by the output the operator configured. See partially trusted input above: it is a bug, not a vulnerability, unless it falls under one of the cases listed there.
- Resource use that stays within the configured limits, for example a listener accepting messages up to `max_message_size`, a full queue applying back-pressure, or UDP datagrams being dropped under load. Exceeding a limit, or unbounded growth where no limit exists, is in scope for untrusted input.
- The content of events. A Beat ships what its sources contain: it does not authenticate log lines, remove secrets that an application logged, or neutralize markup and control characters for whatever displays the events later. Forged or misleading log lines and fields are not a vulnerability in Beats. A processor that removes, masks or rewrites data leaving data unchanged that its configuration says it should change is a bug and should be reported as one.
- Event content appearing in the Beat's own logs at debug level, or in the separate event-data log file (`logging.event_data`) that outputs write raw events to on errors. Secrets from the configuration, such as passwords, API keys and tokens, appearing in logs, events, error messages, diagnostics or the monitoring endpoint are in scope at any log level.
- The monitoring endpoint exposing metrics and state on its default `localhost` address, and `http.pprof` exposing profiles when the operator enabled it. Both are by design.
- Weaknesses in a dependency, in the Go standard library or in a container base image that cannot be reached from this code. If one can, show the call path.
