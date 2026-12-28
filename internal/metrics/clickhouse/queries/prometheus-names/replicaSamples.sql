-- Desired replica count of the workload, from kube-state-metrics.
{{define "replicaMetrics"}}
    multiIf(
        {kind:String} = 'Deployment', 'kube_deployment_spec_replicas',
        {kind:String} = 'StatefulSet', 'kube_statefulset_replicas',
        'kube_daemonset_status_desired_number_scheduled'
    )
{{end}}
{{define "replicaFilter"}}
    Attributes['namespace'] = {namespace:String}
    AND Attributes[lower({kind:String})] = {workload:String}
    AND {{template "clusterFilter" .}}
{{end}}
SELECT t, v
FROM (
    {{points "replicaMetrics" "replicaFilter"}}
)
