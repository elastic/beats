# filestream scale benchmark

`filestream-bench` asks one question about a Filebeat build: can it ingest a
backlog of N small files, delivering every line exactly once, within a memory
cap and a time limit, with the default filestream configuration?

It is both a gate and a trend. A run passes or fails against its limits, and
every run records enough to show a regression before it fails, and to explain
it.

```mermaid
flowchart TD
    trigger(["Weekly or manual"])
    build["Build"]
    subgraph vm ["One VM per job"]
        run["filestream-bench"]
        corpus[("Corpus")]
        subgraph leaf ["cgroup: memory cap"]
            fb["Filebeat"]
        end
        sink[("Sink")]
        verdict["Verdict"]
        res[("results.json")]
    end
    status["Job status"]
    report["Report"]
    ann["Annotation"]
    cmp["compare"]

    trigger --> build --> run --> corpus --> fb --> sink --> verdict --> res
    run -->|"start, stop"| fb
    leaf -->|"OOM kill"| verdict
    leaf -->|"memory"| res
    verdict -->|"exit 3: soft-fail"| status
    res --> report --> ann
    res -.->|"two builds"| cmp

    classDef pr fill:#dbeafe,stroke:#1d4ed8,stroke-width:2px,color:#0f172a
    classDef ext fill:#f1f5f9,stroke:#64748b,stroke-width:1px,stroke-dasharray:5 4,color:#0f172a
    class trigger,build,report pr
    class run,corpus,fb,sink,verdict,res,status,ann,cmp ext
    style vm fill:#eff6ff,stroke:#1d4ed8,stroke-width:2px,color:#0f172a
    style leaf fill:#ffffff,stroke:#64748b,stroke-width:1px,color:#0f172a
```

## Why it works this way

- **The output decides.** Filebeat writes each line to a file. Every line
  carries a unique ID, and the harness checks the output against the original
  lines byte for byte, not Filebeat's self-reported counters.
- **A hard memory cap.** Filebeat runs alone in a cgroup v2 with `memory.max`
  and no swap, as under a container limit. Going over the cap is an OOM kill.
  The harness runs in a sibling cgroup, on other CPUs with `--cpus`.
- **Whole cores.** `--cpus N` gives Filebeat every thread of a core before the
  next core.
- **A cold backlog on disk.** Every run writes a new set of files and evicts
  them from the page cache, so Filebeat reads from disk as it would after an
  outage. The harness refuses tmpfs.
- **Memory after delivery.** Filebeat keeps polling idle files and closes them
  only after `close.on_state_change.inactive`. A `--hold` longer than that
  measures memory while idle, and what Filebeat still keeps once every file
  has closed.
- **The working set as the headline.** Memory use minus inactive file cache is
  the number container tools report. Each run also records anonymous memory,
  the kernel's peak, and heap profiles.
- **A clean stop.** Filebeat must exit with code 0 soon after SIGTERM.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | Every run passed. |
| 1 | A run failed: OOM kill, timeout, lost, duplicated or malformed lines, or an unclean shutdown. |
| 2 | The tool or the host could not run or measure. |
| 3 | A `--goal` run was OOM-killed or timed out. This is expected until the work lands; any other failure still exits 1. |

## Quick start

Enforced runs need Linux with cgroup v2 and systemd to delegate a cgroup: the
user manager, or the system manager as root.

```bash
cd filebeat && mage build && cd ..
go build -o build/filestream-bench ./filebeat/testing/filestreambench/cmd/filestream-bench

# A small uncapped run checks the setup
build/filestream-bench run --filebeat filebeat/filebeat

# A run against a goal, three times
build/filestream-bench run --filebeat filebeat/filebeat --goal --files 100k \
    --memory-max 1GiB --time-limit 5m --hold 6m --cpus 4 --reps 3

build/filestream-bench report build/filestreambench
```

## Results

Each run writes a directory with `results.json`, a per-second `samples.csv`,
heap profiles, and Filebeat's configuration and logs.

`report` prints one table per file count and one row per configuration, with
the median across runs and the range in brackets.

## Comparing builds

`compare BASE HEAD` marks a change only when the medians differ clearly and
the ranges of several runs per side do not overlap.

## On Buildkite

The `beats-filestream-benchmark` pipeline runs weekly on `main`. Each job runs
one configuration on its own VM.

To benchmark a pull request, push its branch to `elastic/beats` and start a
build:

```bash
bk build create -p elastic/beats-filestream-benchmark -b <branch> -c <commit>
```

Compare memory with the latest weekly build (assuming same merge base):

```bash
bk artifacts download -p elastic/beats-filestream-benchmark --build <main build> --path 'build/filestreambench/**/results.json'
bk artifacts download -p elastic/beats-filestream-benchmark --build <PR build> --path 'build/filestreambench/**/results.json'
build/filestream-bench compare artifacts-build-<main build> artifacts-build-<PR build>
```
