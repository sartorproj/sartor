-- Largest allocatable memory of a node, from kube-state-metrics.
{{define "nodeMetrics"}}'kube_node_status_allocatable'{{end}}
{{define "nodeFilter"}}Attributes['resource'] = 'memory' AND {{template "clusterFilter" .}}{{end}}
SELECT max(memory) AS value
FROM (
    SELECT argMax(v, t) AS memory
    FROM (
        {{points "nodeMetrics" "nodeFilter"}}
    )
    GROUP BY series
    HAVING NOT isNaN(memory)
)
HAVING count() > 0
