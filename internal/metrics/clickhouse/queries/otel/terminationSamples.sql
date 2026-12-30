-- Why the containers of the workload ended, and their memory limits and
-- requests, from the k8s_cluster receiver. The reason is an optional metric.
{{define "terminationMetrics"}}
    'k8s.container.status.reason', 'k8s.container.memory_limit', 'k8s.container.memory_request'
{{end}}
SELECT
    ResourceAttributes['k8s.pod.name'] AS pod,
    ResourceAttributes['k8s.container.name'] AS container,
    multiIf(
        name = 'k8s.container.memory_limit', 'memory_limit',
        name = 'k8s.container.memory_request', 'memory_request',
        Attributes['k8s.container.status.reason'] = 'OOMKilled', 'oom_killed',
        'terminated'
    ) AS metric,
    t,
    v
FROM (
    {{points "terminationMetrics" "containerFilter"}}
)
