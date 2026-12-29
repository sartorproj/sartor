-- CPU limits and requests of the workload's containers, from the k8s_cluster
-- receiver, their usage, from the kubeletstats receiver, and their CPU periods.
-- Neither receiver reports the periods, but the prometheus receiver does when it
-- scrapes cAdvisor.
{{define "throttlingMetrics"}}
    'k8s.container.cpu_limit', 'k8s.container.cpu_request', 'k8s.container.memory_request',
    'container.memory.working_set', 'container.cpu.time', 'container.cpu.usage',
    {{template "cfsMetrics"}}
{{end}}
-- The prometheus receiver drops _total with trim_metric_suffixes.
{{define "cfsMetrics"}}
    'container_cpu_cfs_throttled_periods_total', 'container_cpu_cfs_throttled_periods',
    'container_cpu_cfs_periods_total', 'container_cpu_cfs_periods'
{{end}}
-- Namespace, pod and container of cAdvisor's labels, which the groupbyattrs
-- processor can move to the resource. The k8s attributes of the resource describe
-- the scraped target, for example cAdvisor's own pod.
{{define "cfsLabels"}}
    if(
        Attributes['pod'] != '',
        (Attributes['namespace'], Attributes['pod'], Attributes['container']),
        (ResourceAttributes['namespace'], ResourceAttributes['pod'], ResourceAttributes['container'])
    )
{{end}}
-- The pods of the workload are among those whose name starts with its name, which
-- Kubernetes cuts to 58 characters in generated names.
{{define "throttlingFilter"}}
    if(
        MetricName IN ({{template "cfsMetrics"}}),
        tupleElement({{template "cfsLabels"}}, 1) = {namespace:String}
        AND arrayExists(name -> startsWith(tupleElement({{template "cfsLabels"}}, 2), substring(name, 1, 58)), {workloads:Array(String)})
        AND tupleElement({{template "cfsLabels"}}, 3) NOT IN ('', 'POD')
        AND {{template "clusterFilter" .}},
        {{template "containerFilter" .}}
    )
{{end}}
SELECT
    if(name IN ({{template "cfsMetrics"}}), {{template "cfsLabels"}}, ('', ResourceAttributes['k8s.pod.name'], ResourceAttributes['k8s.container.name'])) AS labels,
    labels.2 AS pod,
    labels.3 AS container,
    -- SigNoz stores the attributes in any order.
    cityHash64(mapSort(ResourceAttributes), mapSort(Attributes)) AS series,
    multiIf(
        name IN ('container_cpu_cfs_throttled_periods_total', 'container_cpu_cfs_throttled_periods'), 'throttled_periods',
        name IN ('container_cpu_cfs_periods_total', 'container_cpu_cfs_periods'), 'periods',
        name = 'k8s.container.cpu_limit', 'cpu_limit',
        name = 'container.memory.working_set', 'memory_bytes',
        name = 'container.cpu.time', 'cpu_seconds',
        name = 'container.cpu.usage', 'cpu_cores',
        'request'
    ) AS metric,
    t,
    v
FROM (
    {{points "throttlingMetrics" "throttlingFilter"}}
)
