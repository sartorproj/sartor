-- The pending and running pods on the nodes with GPUs, what created them, and the
-- requests of their containers and init containers, from kube-state-metrics.
{{define "gpuNodePodMetrics"}}
    'kube_node_status_capacity', 'kube_pod_info', 'kube_pod_status_phase', 'kube_pod_container_resource_requests',
    'kube_pod_init_container_resource_requests', 'kube_pod_init_container_info'
{{end}}
{{define "gpuNodePodFilter"}}
    ({{template "gpuResource"}} OR (Attributes['resource'] IN ('', 'cpu', 'memory') AND MetricName != 'kube_node_status_capacity'))
    AND Attributes['phase'] IN ('', 'Pending', 'Running')
    AND {{template "clusterFilter" .}}
{{end}}
SELECT
    mapUpdate(map('gpu_metric', metric, 'namespace', namespace, 'pod', pod), detail) AS labels,
    if(metric IN ('kube_pod_info', 'kube_pod_init_container_info'), 1, sum(container_value)) AS value
FROM (
    SELECT metric, namespace, pod, detail, container, max(pods.value) AS container_value
    FROM (
        SELECT
            metric,
            namespace,
            pod,
            attributes['container'] AS container,
            multiIf(
                metric = 'kube_pod_info',
                map('node', node, 'created_by_kind', attributes['created_by_kind'], 'created_by_name', attributes['created_by_name']),
                metric = 'kube_pod_container_resource_requests',
                map('node', node, 'resource', attributes['resource']),
                map(
                    'container', attributes['container'], 'resource', attributes['resource'],
                    'restart_policy', attributes['restart_policy']
                )
            ) AS detail,
            on_gpu_node.value AS value,
            if(
                metric IN ('kube_pod_info', 'kube_pod_container_resource_requests'),
                node != '' AND has_gpus,
                -- Init containers have no node.
                max(metric = 'kube_pod_info' AND node != '' AND has_gpus) OVER (PARTITION BY namespace, pod)
            ) AS selected,
            max(metric = 'kube_pod_status_phase' AND on_gpu_node.value = 1) OVER (PARTITION BY namespace, pod) AS active
        FROM (
            SELECT
                metric,
                attributes,
                attributes['namespace'] AS namespace,
                attributes['pod'] AS pod,
                attributes['node'] AS node,
                latest.value AS value,
                max(metric = 'kube_node_status_capacity' AND latest.value > 0) OVER (PARTITION BY attributes['node']) AS has_gpus
            FROM (
                SELECT name AS metric, any(Attributes) AS attributes, ts, argMax(v, t) AS value
                FROM (
                    SELECT *, {{template "gridPoints"}} AS ts
                    FROM (
                        {{points "gpuNodePodMetrics" "gpuNodePodFilter"}}
                    )
                )
                WHERE ts >= {start:UInt32} AND ts <= {end:UInt32}
                GROUP BY name, series, ts
                HAVING NOT isNaN(value)
            ) AS latest
        ) AS on_gpu_node
    ) AS pods
    WHERE metric NOT IN ('kube_node_status_capacity', 'kube_pod_status_phase') AND selected AND active
    GROUP BY metric, namespace, pod, detail, container
)
GROUP BY metric, namespace, pod, detail
