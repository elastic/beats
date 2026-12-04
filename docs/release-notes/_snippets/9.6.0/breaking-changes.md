## 9.6.0 [beats-9.6.0-breaking-changes]


**All**

::::{dropdown} Remove the `enable_krb5_fast` option from the top-level Kafka configuration. Use `kerberos.enable_krb5_fast` instead.
The top-level `enable_krb5_fast` option of the Kafka output was removed. It was kept as a deprecated fallback after the Kerberos FAST setting moved to the shared `kerberos` configuration, and `kerberos.enable_krb5_fast` is the only supported way to set it now.

For more information, check [#52530](https://github.com/elastic/beats/pull/52530).

**Impact**<br>Beats no longer read `enable_krb5_fast` from the top level of the Kafka output configuration, so the setting has no effect. Kerberos authentication to Kafka no longer uses FAST, which can cause authentication to fail if your Kerberos environment requires it.

**Action**<br>Remove `enable_krb5_fast` from the top level of your Kafka output configuration and set `kerberos.enable_krb5_fast` in the `kerberos` settings of the output instead, for example `output.kafka.kerberos.enable_krb5_fast: true`.
::::

**Filebeat**

::::{dropdown} Deprecate and ignore `prospector.scanner.fingerprint.enabled` in the filestream input. Scanner fingerprinting now follows `file_identity`.
Scanner fingerprinting is now enabled if and only if the `fingerprint`
file identity (the default when `file_identity` is omitted) is used.
Previously, setting `prospector.scanner.fingerprint.enabled: false` with
`file_identity` omitted caused silent data loss: every matched file
received the same empty fingerprint ID, so all files collapsed into a
single registry entry and only one of them was harvested. The same
setting with an explicit `file_identity.fingerprint` made the input fail
to start.


For more information, check [#52147](https://github.com/elastic/beats/pull/52147) [#51559](https://github.com/elastic/beats/issues/51559).

**Impact**<br>The `prospector.scanner.fingerprint.enabled` setting is ignored, and
Filebeat logs a deprecation warning when its value contradicts the
configured `file_identity`.

Inputs that set `prospector.scanner.fingerprint.enabled: false` with the
`fingerprint` file identity now compute real fingerprints. Files
previously caught in the data-loss combination have no valid registry
entries, so they are re-ingested from the beginning; inputs that
previously failed to start now run.

Inputs that combined a non-fingerprint file identity (`native`, `path`,
or `inode_marker`) with `prospector.scanner.fingerprint.enabled: true` no
longer compute fingerprints. Their file identity and registry entries are
unchanged, but the fingerprinting side effects stop: files smaller than
the fingerprint size (`offset`+`length`) are now ingested immediately
instead of being held back, events no longer carry the
`log.file.fingerprint` field (matching its documentation), files are no
longer deduplicated or matched across renames by content, and take_over
from a fingerprint-identity input no longer migrates states (changing the
file identity away from `fingerprint` was never supported).


**Action**<br>Remove `prospector.scanner.fingerprint.enabled` from your configuration
and choose the behavior through `file_identity`: keep the default
`fingerprint` identity to use fingerprinting, or configure a different
identity, for example `file_identity.native: ~`, to disable it.

::::

**Libbeat**

::::{dropdown} Remove the experimental `--plugin` flag for loading external Go plugins.
Removed the experimental `--plugin` flag, which loaded external Go plugins at
startup. The feature was opt-in, logged an "experimental" warning when used,
and was never promoted to a stable feature; no plugins were ever shipped.


For more information, check [#51320](https://github.com/elastic/beats/pull/51320) [#44903](https://github.com/elastic/beats/issues/44903).

**Impact**<br>The `--plugin` flag is no longer recognized. Anyone who used it to load their
own compiled Go plugins can no longer do so.


**Action**<br>Remove the `--plugin` flag from your startup command. The feature was
experimental and has no replacement.

::::

**Metricbeat**

::::{dropdown} Remove the deprecated `system.hostfs` setting. Use the `hostfs` setting instead.
The `system.hostfs` setting of the `system` and `linux` modules was removed. It was deprecated in favor of the module-level `hostfs` setting. Integrations managed by Elastic Agent already use `hostfs`.

For more information, check [#52238](https://github.com/elastic/beats/pull/52238).

**Impact**<br>Metricbeat no longer reads `system.hostfs`. A module that still sets it falls back to the default root file system (`/`), so a Metricbeat running in a container collects metrics for the container instead of the host.

**Action**<br>Replace `system.hostfs` with `hostfs` in the configuration of the `system` and `linux` modules.
::::

**Metricbeat, Libbeat**

::::{dropdown} Report cgroup v1 CPU throttling time in microseconds instead of nanoseconds.
On cgroups v1 the kernel reports cpu.stat's throttled_time in nanoseconds,
but the value was stored unconverted in the microsecond field, so
`system.process.cgroup.cpu.stats.throttled.us` was 1000x too large on v1
hosts while being correct on v2 hosts. The value is now converted to
microseconds at the parse site, so the field means the same thing on every
host.

The beat self-monitoring metric `beat.cgroup.cpu.stats.throttled.ns` keeps
reporting nanoseconds; on cgroups v2 it was 1000x too small because the
microsecond value was reported as-is, and it is now converted as well.


For more information, check [#53312](https://github.com/elastic/beats/pull/53312).

**Impact**<br>On cgroups v1 hosts, `system.process.cgroup.cpu.stats.throttled.us` drops by
a factor of 1000, and values collected before and after the upgrade are not
comparable. On cgroups v2 hosts the beat self-monitoring metric
`beat.cgroup.cpu.stats.throttled.ns` grows by a factor of 1000. Nothing
changes for `system.process.cgroup.cpu.stats.throttled.us` on cgroups v2,
which was already correct. On cgroups v1 the value of
`beat.cgroup.cpu.stats.throttled.ns` is unchanged except that it is now
truncated to whole microseconds, losing up to 999ns of a counter that is
typically in the seconds range.


**Action**<br>Review dashboards, alerting rules and queries that read
`system.process.cgroup.cpu.stats.throttled.us` from cgroups v1 hosts, or
`beat.cgroup.cpu.stats.throttled.ns` from cgroups v2 hosts, and remove any
scaling that compensated for the wrong unit.

::::
