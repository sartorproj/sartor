-- Restarts of the workload's containers, with the reason of the last termination
-- and the memory at the same time, from kube-state-metrics; OOM events from
-- cAdvisor, which counts them for every container ID.
{{define "restartMetrics"}}
    'kube_pod_container_status_restarts_total', 'kube_pod_container_status_last_terminated_reason',
    'kube_pod_container_resource_limits', 'kube_pod_container_resource_requests',
    'kube_pod_created', 'container_oom_events_total'
{{end}}
{{define "restartFilter"}}
    {{template "podFilter" .}}
    AND Attributes['resource'] IN ('', 'memory')
    AND (MetricName = 'kube_pod_created' OR Attributes['container'] NOT IN ('', 'POD'))
{{end}}
SELECT
    Attributes['pod'] AS pod,
    Attributes['uid'] AS uid,
    Attributes['container'] AS container,
    if(name = 'container_oom_events_total', Attributes['id'], '') AS counter,
    multiIf(
        name = 'kube_pod_container_status_restarts_total', 'restarts',
        name = 'kube_pod_container_status_last_terminated_reason', 'oom_killed',
        name = 'kube_pod_container_resource_limits', 'memory_limit',
        name = 'kube_pod_container_resource_requests', 'memory_request',
        name = 'kube_pod_created', 'pod_created',
        'oom_events'
    ) AS metric,
    t,
    if(metric = 'oom_killed' AND Attributes['reason'] != 'OOMKilled' AND NOT isNaN(points.v), 0, points.v) AS v
FROM (
    {{points "restartMetrics" "restartFilter"}}
) AS points
