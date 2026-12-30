-- The clusters that have GPU metrics, nodes with GPUs or GPU requests.
{{define "gpuClusterMetrics"}}
    {{template "gpuDeviceMetrics"}}, 'kube_node_status_capacity', 'kube_pod_container_resource_requests',
    'kube_pod_init_container_resource_requests'
{{end}}
{{define "gpuClusterFilter"}}
    MetricName IN ({{template "gpuDeviceMetrics"}}) OR {{template "gpuResource"}}
{{end}}
SELECT map('cluster', cluster) AS labels, 1 AS value
FROM (
    SELECT {{template "clusterName" .}} AS cluster
    FROM (
        {{points "gpuClusterMetrics" "gpuClusterFilter"}}
    )
    WHERE NOT isNaN(v) AND (name != 'kube_node_status_capacity' OR v > 0)
)
GROUP BY cluster
