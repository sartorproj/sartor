-- Why the containers of the workload ended, and their memory limits and
-- requests, from kube-state-metrics.
{{define "terminationMetrics"}}
    'kube_pod_container_status_terminated_reason', 'kube_pod_container_resource_limits', 'kube_pod_container_resource_requests'
{{end}}
{{define "terminationFilter"}}
    {{template "containerFilter" .}}
    AND Attributes['resource'] IN ('', 'memory')
{{end}}
SELECT
    Attributes['pod'] AS pod,
    Attributes['container'] AS container,
    multiIf(
        name = 'kube_pod_container_resource_limits', 'memory_limit',
        name = 'kube_pod_container_resource_requests', 'memory_request',
        Attributes['reason'] = 'OOMKilled', 'oom_killed',
        'terminated'
    ) AS metric,
    t,
    v
FROM (
    {{points "terminationMetrics" "terminationFilter"}}
)
