-- CPU limits and requests of the workload's containers, from the k8s_cluster
-- receiver, and their memory samples. The kubeletstats receiver does not report
-- throttling (throttled_periods and periods).
{{define "throttlingMetrics"}}
    'k8s.container.cpu_limit', 'k8s.container.cpu_request', 'k8s.container.memory_request',
    'container.memory.working_set'
{{end}}
SELECT
    ResourceAttributes['k8s.container.name'] AS container,
    series,
    multiIf(
        name = 'k8s.container.cpu_limit', 'cpu_limit',
        name = 'container.memory.working_set', 'memory_bytes',
        'request'
    ) AS metric,
    t,
    v
FROM (
    {{points "throttlingMetrics" "containerFilter"}}
)
