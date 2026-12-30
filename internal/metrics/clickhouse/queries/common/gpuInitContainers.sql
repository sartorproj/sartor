-- Where the pods whose init containers request GPUs were, and which of their init
-- containers are sidecars, from kube-state-metrics. A pod that was replaced by one
-- with the same name has another uid.
{{define "gpuInitContainerMetrics"}}
    'kube_pod_info', 'kube_pod_init_container_info', 'kube_pod_init_container_resource_requests'
{{end}}
{{define "gpuInitContainerFilter"}}
    has({namespaces:Array(String)}, Attributes['namespace'])
    AND (MetricName != 'kube_pod_init_container_resource_requests' OR {{template "gpuResource"}})
    AND {{template "clusterFilter" .}}
{{end}}
SELECT mapUpdate(map('gpu_metric', metric, 'namespace', namespace, 'pod', pod), detail) AS labels, 1 AS value
FROM (
    SELECT
        metric,
        namespace,
        pod,
        detail,
        countIf(metric = 'kube_pod_init_container_resource_requests') OVER (PARTITION BY namespace, pod, uid) > 0 AS requested
    FROM (
        SELECT
            name AS metric,
            Attributes['namespace'] AS namespace,
            Attributes['pod'] AS pod,
            Attributes['uid'] AS uid,
            if(
                name = 'kube_pod_info',
                map('node', Attributes['node']),
                map('container', Attributes['container'], 'restart_policy', Attributes['restart_policy'])
            ) AS detail
        FROM (
            {{points "gpuInitContainerMetrics" "gpuInitContainerFilter"}}
        )
        WHERE NOT isNaN(v)
        GROUP BY metric, namespace, pod, uid, detail
    )
)
WHERE requested AND metric != 'kube_pod_init_container_resource_requests'
GROUP BY metric, namespace, pod, detail
