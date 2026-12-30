-- The nodes with GPUs at the last step: their resources, age, machine and labels,
-- from kube-state-metrics. The machine also at the first step, because a replaced
-- node has two for a short time. And the age of the cluster's first namespace, to
-- tell clusters apart.
{{define "gpuNodeMetrics"}}
    'kube_node_status_capacity', 'kube_node_status_allocatable', 'kube_node_created', 'kube_node_info', 'kube_node_labels',
    'kube_namespace_created'
{{end}}
{{define "gpuNodeFilter"}}
    (Attributes['resource'] IN ('', 'cpu', 'memory') OR {{template "gpuResource"}})
    AND (MetricName != 'kube_namespace_created' OR Attributes['namespace'] = 'kube-system')
    AND {{template "clusterFilter" .}}
{{end}}
SELECT
    if(
        metric = 'kube_namespace_created',
        map('gpu_created', toString(any(node_value))),
        mapUpdate(
            mapFilter(
                (label, _) -> label IN ('node', 'resource', 'provider_id', 'system_uuid') OR has({nodeLabels:Array(String)}, label),
                attributes
            ),
            map('gpu_metric', metric, 'gpu_at', if(ts = {end:UInt32}, 'now', 'before'))
        )
    ) AS labels,
    max(node_value) AS value
FROM (
    SELECT
        *,
        nodes.value AS node_value,
        max(
            metric = 'kube_node_status_capacity' AND nodes.value > 0 AND ts = {end:UInt32} AND startsWith(attributes['resource'], 'nvidia')
        ) OVER (PARTITION BY attributes['node']) AS has_gpus
    FROM (
        SELECT name AS metric, any(Attributes) AS attributes, ts, argMax(v, t) AS value
        FROM (
            SELECT *, {{template "gridPoints"}} AS ts
            FROM (
                {{points "gpuNodeMetrics" "gpuNodeFilter"}}
            )
        )
        WHERE ts >= {start:UInt32} AND ts <= {end:UInt32}
        GROUP BY name, series, ts
        HAVING NOT isNaN(value)
    ) AS nodes
)
WHERE (ts = {end:UInt32} AND (has_gpus OR metric = 'kube_namespace_created'))
    OR (ts = {start:UInt32} AND has_gpus AND metric = 'kube_node_info')
GROUP BY metric, attributes, ts, if(metric = 'kube_namespace_created', node_value, 0)
