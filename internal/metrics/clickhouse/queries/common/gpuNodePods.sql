-- The pending and running pods on the nodes with GPUs, what created them, and their
-- requests, from kube-state-metrics.
{{define "gpuNodePodMetrics"}}
    'kube_node_status_capacity', 'kube_pod_info', 'kube_pod_status_phase', 'kube_pod_container_resource_requests'
{{end}}
{{define "gpuNodePodFilter"}}
    ({{template "gpuResource"}} OR (Attributes['resource'] IN ('', 'cpu', 'memory') AND MetricName != 'kube_node_status_capacity'))
    AND Attributes['phase'] IN ('', 'Pending', 'Running')
    AND {{template "clusterFilter" .}}
{{end}}
SELECT
    mapUpdate(
        map('gpu_metric', metric, 'namespace', namespace, 'pod', pod, 'node', node),
        if(
            metric = 'kube_pod_info',
            map('created_by_kind', detail.1, 'created_by_name', detail.2),
            map('resource', detail.1)
        )
    ) AS labels,
    if(metric = 'kube_pod_info', 1, sum(container_value)) AS value
FROM (
    SELECT metric, namespace, pod, node, detail, container, max(pods.value) AS container_value
    FROM (
        SELECT
            metric,
            attributes['namespace'] AS namespace,
            attributes['pod'] AS pod,
            attributes['node'] AS node,
            attributes['container'] AS container,
            if(
                metric = 'kube_pod_info',
                (attributes['created_by_kind'], attributes['created_by_name']),
                (attributes['resource'], '')
            ) AS detail,
            latest.value AS value,
            max(metric = 'kube_node_status_capacity' AND latest.value > 0) OVER (PARTITION BY attributes['node']) AS has_gpus,
            max(metric = 'kube_pod_status_phase' AND latest.value = 1)
                OVER (PARTITION BY attributes['namespace'], attributes['pod']) AS active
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
    ) AS pods
    WHERE metric IN ('kube_pod_info', 'kube_pod_container_resource_requests') AND node != '' AND has_gpus AND active
    GROUP BY metric, namespace, pod, node, detail, container
)
GROUP BY metric, namespace, pod, node, detail
