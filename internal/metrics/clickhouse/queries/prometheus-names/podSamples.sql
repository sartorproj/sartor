-- Creation times of the workload's pods over the window, and of the ReplicaSets
-- a Deployment has at the end of it, from kube-state-metrics.
{{define "podSampleMetrics"}}'kube_pod_created', 'kube_replicaset_created'{{end}}
{{define "podSampleFilter"}}
    (MetricName = 'kube_pod_created' AND {{template "podFilter" .}})
    OR (MetricName = 'kube_replicaset_created' AND {{template "replicaSetFilter" .}})
{{end}}
{{define "replicaSetOwnerMetrics"}}'kube_replicaset_owner'{{end}}
{{define "replicaSetOwnerFilter"}}
    Attributes['owner_kind'] = 'Deployment'
    AND Attributes['owner_name'] = {workload:String}
    AND {{template "replicaSetFilter" .}}
{{end}}
{{define "replicaSetFilter"}}
    {kind:String} = 'Deployment'
    AND Attributes['namespace'] = {namespace:String}
    AND TimeUnix > toDateTime({end:UInt32} - {lookback:UInt32})
    AND {{template "clusterFilter" .}}
{{end}}
SELECT
    Attributes['pod'] AS pod,
    series,
    if(name = 'kube_pod_created', 'pod_created', 'replicaset_created') AS metric,
    t,
    v
FROM (
    {{points "podSampleMetrics" "podSampleFilter"}}
)
WHERE name = 'kube_pod_created' OR Attributes['replicaset'] IN (
    SELECT Attributes['replicaset']
    FROM (
        {{points "replicaSetOwnerMetrics" "replicaSetOwnerFilter"}}
    )
    WHERE NOT isNaN(v)
)
