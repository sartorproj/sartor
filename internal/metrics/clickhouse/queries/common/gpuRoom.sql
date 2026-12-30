-- What is free on each node that takes any pod: ready, schedulable, without taints
-- and without GPUs. While a pod is pending or running, it holds the requests of its
-- containers, or of its largest init container if that is more, and those of its
-- sidecars. Only kube_pod_info tells the nodes of init containers. From
-- kube-state-metrics.
{{define "gpuRoomMetrics"}}
    'kube_node_status_capacity', 'kube_node_status_allocatable', 'kube_node_status_condition',
    'kube_node_spec_unschedulable', 'kube_node_spec_taint',
    'kube_pod_info', 'kube_pod_status_phase', 'kube_pod_container_resource_requests',
    'kube_pod_init_container_resource_requests', 'kube_pod_init_container_info'
{{end}}
{{define "gpuRoomFilter"}}
    (
        MetricName IN ('kube_node_spec_unschedulable', 'kube_node_spec_taint', 'kube_pod_info')
        OR (MetricName = 'kube_node_status_capacity' AND {{template "gpuResource"}})
        OR (MetricName = 'kube_node_status_condition' AND Attributes['condition'] = 'Ready' AND Attributes['status'] = 'true')
        OR (MetricName = 'kube_pod_status_phase' AND Attributes['phase'] IN ('Pending', 'Running'))
        OR (MetricName = 'kube_pod_init_container_info' AND Attributes['restart_policy'] = 'Always')
        OR (
            MetricName IN (
                'kube_node_status_allocatable', 'kube_pod_container_resource_requests',
                'kube_pod_init_container_resource_requests'
            )
            AND Attributes['resource'] IN ('cpu', 'memory')
        )
    )
    AND {{template "clusterFilter" .}}
{{end}}
SELECT map('node', node, 'resource', resource) AS labels, sum(allocatable - greatest(containers, largest_init) - sidecars) AS value
FROM (
    SELECT
        node,
        resource,
        maxIf(amount, metric = 'kube_node_status_allocatable') AS allocatable,
        sumIf(amount, metric = 'kube_pod_container_resource_requests') AS containers,
        maxIf(amount, metric = 'kube_pod_init_container_resource_requests' AND NOT is_sidecar) AS largest_init,
        sumIf(amount, metric = 'kube_pod_init_container_resource_requests' AND is_sidecar) AS sidecars,
        max(metric = 'kube_node_status_allocatable') AS known,
        max(max(metric = 'kube_node_status_condition' AND amount = 1)) OVER (PARTITION BY node) AS ready,
        max(max(
            metric = 'kube_node_spec_taint'
            OR (metric IN ('kube_node_spec_unschedulable', 'kube_node_status_capacity') AND amount > 0)
        )) OVER (PARTITION BY node) AS excluded
    FROM (
        SELECT metric, node, resource, namespace, pod, container, is_sidecar, max(room.value) AS amount
        FROM (
            SELECT
                metric,
                attributes['resource'] AS resource,
                attributes['namespace'] AS namespace,
                attributes['pod'] AS pod,
                attributes['container'] AS container,
                latest.value AS value,
                max(metric = 'kube_pod_status_phase' AND latest.value = 1)
                    OVER (PARTITION BY attributes['namespace'], attributes['pod']) AS active,
                max(metric = 'kube_pod_init_container_info')
                    OVER (PARTITION BY attributes['namespace'], attributes['pod'], attributes['container']) AS is_sidecar,
                if(
                    metric = 'kube_pod_init_container_resource_requests',
                    groupUniqArrayIf(attributes['node'], metric = 'kube_pod_info')
                        OVER (PARTITION BY attributes['namespace'], attributes['pod']),
                    [attributes['node']]
                ) AS nodes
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
        ARRAY JOIN nodes AS node
        WHERE node != '' AND (metric LIKE 'kube_node_%' OR (metric LIKE '%_resource_requests' AND active))
        GROUP BY metric, node, resource, namespace, pod, container, is_sidecar
    )
    GROUP BY node, resource, namespace, pod
)
WHERE ready AND NOT excluded
GROUP BY node, resource
HAVING max(known)
