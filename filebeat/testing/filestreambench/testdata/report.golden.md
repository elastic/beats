#### 10k files

| Verdict | Memory cap | CPUs | GOMEMLIMIT | Hold | Options | T<br>(last line) | Working set peak | Working set peak<br>(until T) | Anon at stop | Runs |
|---|---|---|---|---|---|---|---|---|---|---|
| ✅ pass | 8GiB | 4 | off | none | warm cache | 12.5s | 610.0MiB | 488.0MiB | 295.0MiB | 1 |

<details><summary>More measurements</summary>

|  | Memory cap | CPUs | GOMEMLIMIT | Hold | Options | Read p50 | Anon peak | memory.peak | CPU until T | CPU after T | Stop |
|---|---|---|---|---|---|---|---|---|---|---|---|
| ✅ | 8GiB | 4 | off | none | warm cache | 310µs | 590.0MiB | 710.0MiB | 120% | 15% | 1.5s |

</details>

#### 100k files

| Verdict | Memory cap | CPUs | GOMEMLIMIT | Hold | T<br>(last line) | Working set peak | Working set peak<br>(until T) | Anon at stop | Runs |
|---|---|---|---|---|---|---|---|---|---|
| ❌ 1 of 3 runs: timeout at 1m5s, 40% delivered | 8GiB | 4 | off | 6m | 40.6s [40.1s, 41s] | 1.00GiB [1.00GiB, 1.07GiB] | 849.6MiB [819.2MiB, 880.0MiB] | 452.5MiB [450.0MiB, 455.0MiB] | 3 |
| ✅ goal met | 1GiB | 4 | off | 6m | 4m0s | 900.0MiB | 720.0MiB | 400.0MiB | 1 |

<details><summary>More measurements</summary>

|  | Memory cap | CPUs | GOMEMLIMIT | Hold | Read p50 | Anon peak | memory.peak | CPU until T | CPU after T | Stop |
|---|---|---|---|---|---|---|---|---|---|---|
| ❌ | 8GiB | 4 | off | 6m | 310µs | 910.0MiB [900.0MiB, 950.0MiB] | 1.10GiB [1.10GiB, 1.17GiB] | 120% | 15% | 1.5s, killed 1/3 |
| ✅ | 1GiB | 4 | off | 6m | 310µs | 800.0MiB | 1000.0MiB | 120% | 15% | 1.5s |

</details>

Hosts:
- n2-standard-8, Intel(R) Xeon(R) CPU @ 2.80GHz, 8 CPUs, image ubuntu-2204: runs: 5

Filebeat: filebeat version 9.7.0 (amd64), libbeat 9.7.0 [1 built 2026-12-07] (https://buildkite.com/elastic/beats-filestream-benchmark/builds/11): runs: 5; **2 different binaries**
