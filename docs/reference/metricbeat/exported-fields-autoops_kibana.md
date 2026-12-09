---
mapped_pages:
  - https://www.elastic.co/guide/en/beats/metricbeat/current/exported-fields-autoops_kibana.html
applies_to:
  stack: beta
  serverless: beta
---

% This file is generated! See dev-tools/mage/generate_fields_docs.go

# AutoOps Kibana fields [exported-fields-autoops_kibana]

AutoOps Kibana module

## autoops_kibana [_autoops_kibana]

Fields of the AutoOps Kibana module.

**`autoops_kibana.otlp`**
:   One OTLP metrics export request, protobuf encoded and then base64 encoded, with the metrics a metricset collected from a Kibana process, or the metric that says why it could not.

    type: keyword

Field is not indexed.


## kibana_alerting_health [_kibana_alerting_health]

```{applies_to}
stack: beta
```

Health of the alerting framework of a Kibana process. Its metrics are in `autoops_kibana.otlp`.

## kibana_cluster_rules_actions [_kibana_cluster_rules_actions]

```{applies_to}
stack: beta
```

Overdue rule and action tasks of the Kibana cluster. Its metrics are in `autoops_kibana.otlp`.

## kibana_node_rules_actions [_kibana_node_rules_actions]

```{applies_to}
stack: beta
```

Rule and action runs of a Kibana process. Its metrics are in `autoops_kibana.otlp`.

## kibana_stats [_kibana_stats]

```{applies_to}
stack: beta
```

Statistics of a Kibana process. Its metrics are in `autoops_kibana.otlp`.

## kibana_task_manager_btu [_kibana_task_manager_btu]

```{applies_to}
stack: beta
```

Background task utilization of the task manager of a Kibana process. Its metrics are in `autoops_kibana.otlp`.

## kibana_task_manager_metrics [_kibana_task_manager_metrics]

```{applies_to}
stack: beta
```

Claims, task runs and overdue tasks of the task manager of a Kibana process. Its metrics are in `autoops_kibana.otlp`.

