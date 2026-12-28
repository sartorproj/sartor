-- CPU and memory samples of every container in the queried clusters and
-- namespaces, from cAdvisor.
{{define "fleetUsageFilter"}}
    Attributes['container'] NOT IN ('', 'POD')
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
    if(name = 'container_cpu_usage_seconds_total', 'cpu_seconds', 'memory_bytes') AS metric,
    t,
    v
FROM (
    {{points "usageMetrics" "fleetUsageFilter"}}
)
