-- What is free on each node that takes any pod: ready, schedulable, without taints
-- and without GPUs. Requests count while a pod is pending or running. From
-- kube-state-metrics.
{{define "gpuRoomMetrics"}}
    'kube_node_status_capacity', 'kube_node_status_allocatable', 'kube_node_status_condition',
    'kube_node_spec_unschedulable', 'kube_node_spec_taint',
    'kube_pod_status_phase', 'kube_pod_container_resource_requests'
{{end}}
{{define "gpuRoomFilter"}}
    (
        MetricName IN ('kube_node_spec_unschedulable', 'kube_node_spec_taint')
        OR (MetricName = 'kube_node_status_capacity' AND {{template "gpuResource"}})
        OR (MetricName = 'kube_node_status_condition' AND Attributes['condition'] = 'Ready' AND Attributes['status'] = 'true')
        OR (MetricName = 'kube_pod_status_phase' AND Attributes['phase'] IN ('Pending', 'Running'))
        OR (
            MetricName IN ('kube_node_status_allocatable', 'kube_pod_container_resource_requests')
            AND Attributes['resource'] IN ('cpu', 'memory')
        )
    )
    AND {{template "clusterFilter" .}}
{{end}}
SELECT map('node', node, 'resource', resource) AS labels, sum(if(metric = 'kube_node_status_allocatable', amount, -amount)) AS value
FROM (
    SELECT metric, node, resource, namespace, pod, container, max(room.value) AS amount
    FROM (
        SELECT
            metric,
            attributes['node'] AS node,
            attributes['resource'] AS resource,
            attributes['namespace'] AS namespace,
            attributes['pod'] AS pod,
            attributes['container'] AS container,
            latest.value AS value,
            max(metric = 'kube_pod_status_phase' AND latest.value = 1)
                OVER (PARTITION BY attributes['namespace'], attributes['pod']) AS active,
            max(metric = 'kube_node_status_condition' AND latest.value = 1) OVER (PARTITION BY attributes['node']) AS ready,
            max(
                metric = 'kube_node_spec_taint'
                OR (metric IN ('kube_node_spec_unschedulable', 'kube_node_status_capacity') AND latest.value > 0)
            ) OVER (PARTITION BY attributes['node']) AS excluded
        FROM (
        SELECT name AS metric, any(Attributes) AS attributes, ts, argMax(v, t) AS value
        FROM (
            SELECT *, {{template "gridPoints"}} AS ts
            FROM (
                {{points "gpuRoomMetrics" "gpuRoomFilter"}}
            )
        )
        WHERE ts >= {start:UInt32} AND ts <= {end:UInt32}
        GROUP BY name, series, ts
        HAVING NOT isNaN(value)
        ) AS latest
    ) AS room
    WHERE node != '' AND ready AND NOT excluded
        AND (metric = 'kube_node_status_allocatable' OR (metric = 'kube_pod_container_resource_requests' AND active))
    GROUP BY metric, node, resource, namespace, pod, container
)
GROUP BY node, resource
HAVING max(metric = 'kube_node_status_allocatable')
