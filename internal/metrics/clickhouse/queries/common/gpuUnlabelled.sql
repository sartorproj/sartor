-- The metrics that have data points without the cluster attribute.
{{define "gpuUnlabelledMetrics"}}
    {{template "gpuDeviceMetrics"}},
    'kube_node_status_capacity', 'kube_node_status_allocatable', 'kube_node_created', 'kube_node_info', 'kube_node_labels',
    'kube_pod_info', 'kube_pod_status_phase', 'kube_pod_created', 'kube_pod_owner', 'kube_replicaset_owner', 'kube_job_owner',
    'kube_pod_container_resource_requests', 'kube_pod_init_container_resource_requests', 'kube_pod_init_container_info'
{{end}}
{{define "gpuUnlabelledFilter"}}{{template "clusterName" .}} = ''{{end}}
SELECT map('gpu_metric', name) AS labels, 1 AS value
FROM (
    {{points "gpuUnlabelledMetrics" "gpuUnlabelledFilter"}}
)
WHERE NOT isNaN(v)
GROUP BY name
