Base: filebeat version 9.7.0 (amd64), libbeat 9.7.0 [0 built 2026-12-06] (https://buildkite.com/elastic/beats-filestream-benchmark/builds/10): runs: 5

Head: filebeat version 9.7.0 (amd64), libbeat 9.7.0 [1 built 2026-12-07] (https://buildkite.com/elastic/beats-filestream-benchmark/builds/11): runs: 5; **2 different binaries**

#### 10k files

| Memory cap | CPUs | GOMEMLIMIT | Hold | Options | Verdict | T<br>(last line) | CPU until T | Read p50 | Working set peak | Working set peak<br>(until T) | Anon at stop |
|---|---|---|---|---|---|---|---|---|---|---|---|
| 8GiB | 4 | off | none | none | ✅ pass → n/a | 12s → n/a | 120% → n/a | 310µs → n/a | 600.0MiB → n/a | 480.0MiB → n/a | 290.0MiB → n/a |
| 8GiB | 4 | off | none | warm cache | n/a → ✅ pass | n/a → 12.5s | n/a → 120% | n/a → 310µs | n/a → 610.0MiB | n/a → 488.0MiB | n/a → 295.0MiB |

#### 100k files

| Memory cap | CPUs | GOMEMLIMIT | Hold | Verdict | T<br>(last line) | CPU until T | Read p50 | Working set peak | Working set peak<br>(until T) | Anon at stop |
|---|---|---|---|---|---|---|---|---|---|---|
| 8GiB | 4 | off | 6m | ✅ pass → ❌ 1 of 3 runs: timeout at 1m5s, 40% delivered | 52.6s → 40.6s (-22.9%) | 120% → 120% (+0.0%) | 310µs → 310µs (+0.0%) | 2.05GiB → 1.00GiB (**-51.2%**) | 1.64GiB → 849.6MiB (-49.4%) | 975.0MiB → 452.5MiB (-53.6%) |
| 1GiB | 4 | off | 6m | ⚠️ goal missed: oom_killed at 1m5s, 40% delivered → ✅ goal met | n/a → 4m0s | 120% → 120% (+0.0%) | 310µs → 310µs (+0.0%) | 1.00GiB → 900.0MiB (-12.1%) | n/a → 720.0MiB | n/a → 400.0MiB |

T and CPU until T are not marked unless base and head ran interleaved on one host: T follows the disk, and builds of the same code on different VMs differ by about 10%.
