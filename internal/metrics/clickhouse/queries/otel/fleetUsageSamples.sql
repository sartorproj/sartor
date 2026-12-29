-- CPU and memory samples of every container in the queried clusters and
-- namespaces, from the kubeletstats receiver.
{{define "fleetUsageFilter"}}
    ResourceAttributes['k8s.container.name'] != ''
    AND (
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
        name = 'container.cpu.time', 'cpu_seconds',
        name = 'container.cpu.usage', 'cpu_cores',
        'memory_bytes'
    ) AS metric,
    t,
    v
FROM (
    {{points "usageMetrics" "fleetUsageFilter"}}
)
