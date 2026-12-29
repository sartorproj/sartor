-- Largest allocatable memory of a node, from the k8s_cluster receiver; it only
-- reports it with memory in allocatable_types_to_report.
{{define "nodeMetrics"}}'k8s.node.allocatable_memory'{{end}}
SELECT max(memory) AS value
FROM (
    SELECT argMax(v, t) AS memory
    FROM (
        {{points "nodeMetrics" "clusterFilter"}}
    )
    GROUP BY series
    HAVING NOT isNaN(memory)
)
HAVING count() > 0
