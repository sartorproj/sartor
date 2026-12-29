-- Requests, limits and phase of every pod in the queried clusters and
-- namespaces, from kube-state-metrics. The metric container has a sample for
-- every container; active is 1 for a pending or running pod.
{{define "fleetRequestMetrics"}}
    'kube_pod_container_resource_requests', 'kube_pod_container_resource_limits',
    'kube_pod_container_info', 'kube_pod_status_phase'
{{end}}
{{define "fleetRequestFilter"}}
    Attributes['resource'] IN ('', 'cpu', 'memory')
    AND Attributes['phase'] IN ('', 'Pending', 'Running')
    AND (
        empty({namespaces:Array(String)})
        OR has({namespaces:Array(String)}, Attributes['namespace'])
    )
    AND {{template "fleetFilter" .}}
{{end}}
SELECT
    {{template "clusterName" .}} AS cluster,
    Attributes['namespace'] AS namespace,
    Attributes['pod'] AS pod,
    ('', '') AS owner,
    Attributes['container'] AS container,
    series,
    multiIf(
        name = 'kube_pod_status_phase', 'active',
        name = 'kube_pod_container_info', 'container',
        name = 'kube_pod_container_resource_requests', concat(Attributes['resource'], '_request'),
        concat(Attributes['resource'], '_limit')
    ) AS metric,
    t,
    v
FROM (
    {{points "fleetRequestMetrics" "fleetRequestFilter"}}
)
