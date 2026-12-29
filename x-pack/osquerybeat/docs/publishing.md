# Result publishing

Osquerybeat publishes osquery results from two internal queues, each with its
own worker and its own output clients: one for scheduled queries and one for
live queries. The workers use blocking `beat.Client.Publish`, so under output
back-pressure they wait for queue slots alongside other receivers, as
publishing did before; what changes is where they wait. osqueryd's logger
callback only adds results to the scheduled queue and never waits for the
output, so a slow output can no longer hold the logger RPC until osqueryd
times out.

## Settings

The settings are read from the result input's
`osquery.elastic_options.publishing`:

```yaml
publishing:
  scheduled:
    max_events: 3200   # rows; unset or 0 uses the default
    max_age: 0         # unset or 0 disables it
  live:
    timeout: 60s       # unset or 0 uses the default
```

Negative values are rejected, and the policy that contains them is not
applied. Durations are Go durations such as `60s`, or bare integers in
seconds; a quoted number without a unit, such as `"60"`, is rejected.
`max_events` has no upper bound, like `queue.mem.events`, and the memory the
queue can use grows with it.

## Scheduled queue

The scheduled queue holds native scheduled results, RRULE-scheduled runs and
scheduled query profiles. An item is one query run: its rows plus its response
document. An RRULE run's profile is part of its item; a native run's profile is
collected by a separate bounded worker and queued as its own one-row item.

`max_events` limits the rows in the queue, like the memory queue's
`queue.mem.events`. Response and profile documents count as one row each. When
an item does not fit, the oldest queued items are dropped until it does:
queued profiles first, then results. An item larger than `max_events` is still
accepted whole once everything older has been dropped, so a large result is not
cut while the output is healthy. The item the worker is publishing does not
count against the limit and is never dropped for space. A policy change applies
the new limit; shrinking it drops the oldest items.

In a burst, rows are dropped only once libbeat's queue is full and more than
`max_events` rows (3200 by default) wait here; the queue does not wait before
it drops them, because a wait would hold osqueryd's logger RPC again.

A dropped differential result is lost for good. osqueryd updates its diff
baseline before it logs the result, so it does not report those added or
removed rows again. The same holds for an RRULE-scheduled differential query:
osquerybeat updates its baseline when the query runs, before the run is
queued. A snapshot query, the default, reports all its rows on its next run.

`max_age` drops items that waited longer than this when the worker reaches
them.

A policy change keeps the queued items. Each item carries the namespace and
query captured when it was queued. When the worker reaches it, it publishes it
through the clients of the current policy if that policy still has the query
with the same namespace and SQL, and drops it otherwise. A policy change retires
the previous clients. The item in flight keeps publishing on them while the new
policy still has its query with the same namespace and SQL; otherwise its rows
not yet handed to the output are dropped, and a publish waiting for the output
is cancelled. A publish can only be cancelled when the publishing pipeline
supports it (see below); otherwise one `Publish` call can still be blocked on
the retired clients until the output recovers or the pipeline closes.

The queue also survives osqueryd restarts, such as an options or extensions
change or a crash. The worker resolves a native result's column types when it
publishes the result, with the client of the osqueryd run that logged it or,
once that run has ended, of the current run. While no osqueryd runs, the worker
keeps that result at the head of the queue and waits; new items queue behind
it, and it can still be dropped for space, `max_age` or shutdown. When an
osqueryd run ends, queued items the current policy no longer publishes are
dropped. The rows and response of a native result whose column types osqueryd
could not resolve are dropped.

Shutdown drops the queued items and cancels a publish waiting for the output.
Without cancellation support it does not wait for a blocked `Publish`.

Cancellation works with the memory, slab and disk queues. A cancelled row is
counted as dropped and is not queued.

## Live queue

A live query action waits for its rows to be handed to the output. It gives up
when the output accepts none of them for `live.timeout`, counted from when the
query returns or from the last accepted row. A slow query does not use up the
timeout, and a large result is not cut while the output keeps accepting rows.
A row is accepted when it enters the output's queue, which has room again once
the output has delivered or dropped earlier events.

The whole wait is limited to 10 minutes, or to `live.timeout` if that is longer,
because other live queries wait behind it.

On the OTel runtime the action's own context can end first, at the Fleet action
timeout. That is 1 minute by default, or the query's own timeout if it sets
one, and it includes the time the query takes to run. `live.timeout` does not
extend it, so a query with a large result needs a longer query timeout there.

In each of these cases the action reports the rows handed over so far as its
count, with an error. The remaining rows are skipped and a publish waiting
for the output is cancelled; without cancellation support, a row already
inside a blocked `Publish` can still be delivered late. The action's
response document is published after its rows and is not dropped by the
timeout, so Kibana learns the outcome unless osquerybeat stops before the
response is published. Stopping cancels a response publish waiting for the
output, when the pipeline supports it. If osquerybeat is stopping, the
action reports an error instead of a count. If no results stream is configured,
the action reports that error instead.

Live actions run one at a time, so each one waits for those before it, for up
to their query time plus their publish time. With an output that accepts
nothing, the publish time is `live.timeout`; with one that keeps accepting rows,
it is at most the 10-minute limit. With several actions queued, these waits add
up. An action whose own context ends while it waits is not run.

An osqueryd restart does not wait for a running action. The action finishes
publishing the rows it has, and later actions use the new osqueryd.

A live query that fails but asked for a profile publishes the profile through
the live queue and can wait up to `live.timeout` for it before reporting the
query error.

## Metrics and logs

Each queue reports under `osquerybeat.publishing.scheduled` and
`osquerybeat.publishing.live`:

| Metric | Meaning |
|---|---|
| `dropped.<reason>` | Dropped items |
| `dropped_rows.<reason>` | Rows of the dropped items |
| `queue.items` | Items waiting in the queue |
| `queue.events` | Rows waiting in the queue |

Reasons:

| Reason | Queues | Meaning |
|---|---|---|
| `overflow` | scheduled | Dropped for space, oldest first and profiles first |
| `expired` | scheduled | Older than `max_age` when the worker reached it |
| `stale` | both | No current policy publishes it: the query was removed, moved to another namespace or changed SQL (also while it was in flight), osqueryd could not resolve its column types, no results stream is configured, or, for a profile or an action response, no profile or action response stream is configured |
| `shutdown` | both | Osquerybeat was stopping |
| `timeout` | live | The output accepted no row for `live.timeout`, the publish reached the 10-minute limit, or the action's context ended first |
| `rejected` | both | The queue refused the event, such as one the disk queue cannot serialize; reported under `dropped_rows` only |

For a live action, an item is the action's results and profile, and its rows
are the rows and profile not handed to the output. The live `queue.*` gauges
cover only the waiting action, not the action responses queued behind it. A
live action response dropped because osquerybeat is stopping, or because no
live clients or no action response stream are configured, counts as its own
item of one row. An event the pipeline discards while closing counts in
`dropped_rows.shutdown` only. An event the queue refuses counts in
`dropped_rows.rejected` only, and a live action leaves a refused row out of
its count. Without cancellation support a refused event is not reported as
such: the scheduled queue cannot tell it from one discarded while closing and
counts it as `shutdown`, and the live queue counts it as handed over. Each
queue logs at most one warning per minute about drops, naming the counter that
moved.

A scheduled profile dropped once it is queued is counted only under
`osquerybeat.publishing.scheduled`. The profile collection worker reports
under `osquerybeat.scheduled_query_profiles`: `dropped.queue_full`,
`dropped.stale` and `dropped.shutdown` count profiles dropped before they were
queued, `failed` counts failed collections, and `collected` counts profiles
collected and handed to the scheduled queue, not delivered.

## Behaviour changes

- An osquery policy that fails validation, for example one with invalid
  publishing settings, an invalid processor, an invalid ECS mapping or an
  invalid query schedule, is now rejected before any of it is applied. On the process runtime the
  osquery unit is marked failed, the previous policy keeps running, and the
  next valid policy clears the failure. Before, a configuration that failed
  to parse was ignored and the unit stayed healthy, and a policy osquerybeat
  could not apply, such as one with an invalid ECS mapping, stopped
  osquerybeat. On the OTel runtime the policy is the receiver's static
  configuration and is not checked this way: a configuration that fails to
  parse stops the receiver from starting, and one osquerybeat cannot apply
  makes the receiver report a failed status and stop, as before.
- Live query actions that fail now report their real `started_at` and
  `completed_at`.
- Live query action responses are published asynchronously by the live
  worker, after the action's rows, instead of synchronously when the action
  returns.
- When the output accepts no live query row for `live.timeout`, or the publish
  reaches the 10-minute limit, the remaining rows are skipped and the action
  reports a partial count with an error. Before, they were delivered
  eventually, once the blocked publish went through.
- Queued scheduled results survive osqueryd restarts (an options or
  extensions change, or a crash) and are published once osqueryd runs again.
- Results still queued when osquerybeat stops are dropped and counted as
  `shutdown`.
