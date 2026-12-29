-- Requests, limits and phase of every pod in the queried clusters and
-- namespaces, from the k8s_cluster receiver. The metric container has a sample
-- for every container; active is 1 for a pending or running pod.
{{define "fleetRequestMetrics"}}
    'k8s.container.cpu_request', 'k8s.container.memory_request', 'k8s.container.cpu_limit',
    'k8s.container.memory_limit', 'k8s.container.restarts', 'k8s.pod.phase'
{{end}}
{{define "fleetRequestFilter"}}
    (
        empty({namespaces:Array(String)})
        OR has({namespaces:Array(String)}, ResourceAttributes['k8s.namespace.name'])
    )
    AND {{template "fleetFilter" .}}
{{end}}
SELECT
    {{template "clusterName" .}} AS cluster,
    ResourceAttributes['k8s.namespace.name'] AS namespace,
    ResourceAttributes['k8s.pod.name'] AS pod,
    {{template "owner" .}} AS owner,
    ResourceAttributes['k8s.container.name'] AS container,
    series,
    multiIf(
        name = 'k8s.pod.phase', 'active',
        name = 'k8s.container.restarts', 'container',
        replaceOne(name, 'k8s.container.', '')
    ) AS metric,
    t,
    if(name = 'k8s.pod.phase' AND NOT isNaN(points.v), toFloat64(points.v IN (1, 2)), points.v) AS v
FROM (
    {{points "fleetRequestMetrics" "fleetRequestFilter"}}
) AS points
