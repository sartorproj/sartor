-- CPU periods and usage of the workload's containers, from cAdvisor, and their
-- CPU limits and requests, from kube-state-metrics.
{{define "throttlingMetrics"}}
    'container_cpu_cfs_throttled_periods_total', 'container_cpu_cfs_periods_total',
    'container_cpu_usage_seconds_total', 'container_memory_working_set_bytes',
    'kube_pod_container_resource_limits', 'kube_pod_container_resource_requests'
{{end}}
{{define "throttlingFilter"}}
    {{template "containerFilter" .}}
    AND (MetricName != 'kube_pod_container_resource_limits' OR Attributes['resource'] = 'cpu')
{{end}}
SELECT
    Attributes['pod'] AS pod,
    Attributes['container'] AS container,
    cityHash64(mapSort(ResourceAttributes), mapSort(Attributes)) AS series,
    multiIf(
        name = 'container_cpu_cfs_throttled_periods_total', 'throttled_periods',
        name = 'container_cpu_cfs_periods_total', 'periods',
        name = 'container_cpu_usage_seconds_total', 'cpu_seconds',
        name = 'container_memory_working_set_bytes', 'memory_bytes',
        name = 'kube_pod_container_resource_limits', 'cpu_limit',
        'request'
    ) AS metric,
    t,
    v
FROM (
    {{points "throttlingMetrics" "throttlingFilter"}}
)
