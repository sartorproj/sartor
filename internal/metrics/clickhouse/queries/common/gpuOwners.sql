-- What owns the pods, ReplicaSets and Jobs in the given namespaces, from
-- kube-state-metrics.
{{define "gpuOwnerMetrics"}}'kube_pod_info', 'kube_pod_owner', 'kube_replicaset_owner', 'kube_job_owner'{{end}}
{{define "gpuOwnerFilter"}}
    has({namespaces:Array(String)}, Attributes['namespace']) AND {{template "clusterFilter" .}}
{{end}}
SELECT
    mapUpdate(
        mapFilter(
            (label, _) -> label IN (
                'namespace', 'pod', 'replicaset', 'job_name', 'owner_kind', 'owner_name', 'owner_is_controller',
                'created_by_kind', 'created_by_name'
            ),
            Attributes
        ),
        map('gpu_metric', name)
    ) AS labels,
    1 AS value
FROM (
    {{points "gpuOwnerMetrics" "gpuOwnerFilter"}}
)
WHERE NOT isNaN(v)
GROUP BY labels
