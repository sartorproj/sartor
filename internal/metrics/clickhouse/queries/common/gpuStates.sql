-- The phase and age of the pods in the given namespaces and the replicas that their
-- workloads should have, from kube-state-metrics.
{{define "gpuStateMetrics"}}
    'kube_pod_status_phase', 'kube_pod_created', 'kube_deployment_spec_replicas', 'kube_statefulset_replicas',
    'kube_daemonset_status_desired_number_scheduled', 'kube_replicaset_spec_replicas'
{{end}}
{{define "gpuStateFilter"}}
    has({namespaces:Array(String)}, Attributes['namespace'])
    AND Attributes['phase'] IN ('', 'Pending', 'Running', 'Succeeded')
    AND {{template "clusterFilter" .}}
{{end}}
SELECT labels, max(states.value) AS value
FROM (
    SELECT
        mapUpdate(
            mapFilter(
                (label, _) -> label IN ('namespace', 'pod', 'phase', 'deployment', 'statefulset', 'daemonset', 'replicaset'),
                attributes
            ),
            map('gpu_metric', metric)
        ) AS labels,
        latest.value AS value
    FROM (
        SELECT name AS metric, any(Attributes) AS attributes, ts, argMax(v, t) AS value
        FROM (
            SELECT *, {{template "gridPoints"}} AS ts
            FROM (
                {{points "gpuStateMetrics" "gpuStateFilter"}}
            )
        )
        WHERE ts >= {start:UInt32} AND ts <= {end:UInt32}
        GROUP BY name, series, ts
        HAVING NOT isNaN(value)
    ) AS latest
    WHERE metric != 'kube_pod_status_phase' OR latest.value = 1
) AS states
GROUP BY labels
