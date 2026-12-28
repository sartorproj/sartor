-- Desired replica count of the workload, from the k8s_cluster receiver.
{{define "replicaMetrics"}}
    multiIf(
        {kind:String} = 'Deployment', 'k8s.deployment.desired',
        {kind:String} = 'StatefulSet', 'k8s.statefulset.desired_pods',
        'k8s.daemonset.desired_scheduled_nodes'
    )
{{end}}
{{define "replicaFilter"}}
    ResourceAttributes['k8s.namespace.name'] = {namespace:String}
    AND ResourceAttributes[concat('k8s.', lower({kind:String}), '.name')] = {workload:String}
    AND {{template "clusterFilter" .}}
{{end}}
SELECT t, v
FROM (
    {{points "replicaMetrics" "replicaFilter"}}
)
