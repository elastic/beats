---
mapped_pages:
  - https://www.elastic.co/guide/en/beats/metricbeat/current/exported-fields-autoops_kibana.html
applies_to:
  stack: beta 9.6.1
  serverless: beta
---

% This file is generated! See dev-tools/mage/generate_fields_docs.go

# AutoOps Kibana fields [exported-fields-autoops_kibana]

The AutoOps Kibana module collects metrics from Kibana for the Elastic AutoOps service.

## autoops_kibana [_autoops_kibana]

Fields of the AutoOps Kibana module.

**`autoops_kibana.otlp`**
:   An OpenTelemetry Protocol (OTLP) metrics export request, encoded with Protocol Buffers and then base64. It contains the metrics that a metricset collected from a Kibana instance or, if collection failed, a status metric that explains why.

    type: keyword

Field is not indexed.


## kibana_alerting_health [_kibana_alerting_health]

```{applies_to}
stack: beta 9.6.1
```

Alerting framework health for a Kibana instance, reported in `autoops_kibana.otlp`.

## kibana_cluster_rules_actions [_kibana_cluster_rules_actions]

```{applies_to}
stack: beta 9.6.1
```

Overdue rule and action tasks across all Kibana instances connected to the same Elasticsearch cluster, reported in `autoops_kibana.otlp`.

## kibana_node_rules_actions [_kibana_node_rules_actions]

```{applies_to}
stack: beta 9.6.1
```

Rule and action runs on a Kibana instance, including failures and timeouts, reported in `autoops_kibana.otlp`.

## kibana_stats [_kibana_stats]

```{applies_to}
stack: beta 9.6.1
```

Status, memory, event loop, CPU load, and HTTP request statistics for a Kibana instance, reported in `autoops_kibana.otlp`.

## kibana_task_manager_btu [_kibana_task_manager_btu]

```{applies_to}
stack: beta 9.6.1
```

Background task utilization of Task Manager on a Kibana instance, reported in `autoops_kibana.otlp`.

## kibana_task_manager_metrics [_kibana_task_manager_metrics]

```{applies_to}
stack: beta 9.6.1
```

Task claims, task runs, and overdue tasks of Task Manager on a Kibana instance, reported in `autoops_kibana.otlp`.

