-- At how many steps the pods with GPU requests ran, and at which one last, from
-- kube-state-metrics.
{{define "gpuRunningMetrics"}}
    'kube_pod_status_phase', 'kube_pod_container_resource_requests', 'kube_pod_init_container_resource_requests'
{{end}}
{{define "gpuRunningFilter"}}
    has({namespaces:Array(String)}, Attributes['namespace'])
    AND (Attributes['phase'] = 'Running' OR {{template "gpuResource"}})
    AND {{template "clusterFilter" .}}
{{end}}
SELECT
    map('namespace', namespace, 'pod', pod, 'gpu_stat', stat.1) AS labels,
    toFloat64(stat.2) AS value
FROM (
    SELECT namespace, pod, arrayJoin([('steps', toUInt64(count())), ('last', toUInt64(max(ts)))]) AS stat
    FROM (
        SELECT namespace, pod, ts
        FROM (
            SELECT
                any(namespace) AS namespace,
                any(pod) AS pod,
                metric,
                ts,
                argMax(v, t) AS value
            FROM (
                SELECT
                    Attributes['namespace'] AS namespace,
                    Attributes['pod'] AS pod,
                    series,
                    name AS metric,
                    t,
                    v,
                    {{template "gridPoints"}} AS ts
                FROM (
                    {{points "gpuRunningMetrics" "gpuRunningFilter"}}
                )
            )
            WHERE ts >= {start:UInt32} AND ts <= {end:UInt32}
            GROUP BY series, metric, ts
            HAVING NOT isNaN(value)
        )
        GROUP BY namespace, pod, ts
        HAVING maxIf(value, metric = 'kube_pod_status_phase') = 1 AND countIf(metric != 'kube_pod_status_phase') > 0
    )
    GROUP BY namespace, pod
)
