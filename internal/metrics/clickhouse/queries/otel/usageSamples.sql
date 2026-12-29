-- CPU and memory samples of the workload's containers, from the kubeletstats
-- receiver. A pod belongs to the workload when the k8sattributes processor
-- says so; pods without an owner attribute are matched by name. A pod of a Job
-- can only belong to that Job or to what created it.
{{define "usageMetrics"}}
    'container.cpu.time', 'container.cpu.usage', 'container.memory.working_set'
{{end}}
{{define "podFilter"}}
    ResourceAttributes['k8s.namespace.name'] = {namespace:String}
    AND (
        (
            -- Other kinds have no attribute, and k8s.cluster.name is not a Cluster.
            {kind:String} IN ('Deployment', 'StatefulSet', 'DaemonSet', 'Job', 'CronJob')
            AND has({workloads:Array(String)}, ResourceAttributes[concat('k8s.', lower({kind:String}), '.name')])
        )
        OR (
            ResourceAttributes['k8s.deployment.name'] = ''
            AND ResourceAttributes['k8s.statefulset.name'] = ''
            AND ResourceAttributes['k8s.daemonset.name'] = ''
            AND (
                {podsBy:String} = ''
                OR (
                    ResourceAttributes['k8s.cronjob.name'] = ''
                    AND ({podsBy:String} = 'Job' OR ResourceAttributes['k8s.job.name'] = '')
                )
            )
            AND match(ResourceAttributes['k8s.pod.name'], {podRegex:String})
        )
    )
    AND {{template "clusterFilter" .}}
{{end}}
{{define "containerFilter"}}
    ResourceAttributes['k8s.container.name'] != ''
    AND {{template "podFilter" .}}
{{end}}
SELECT
    ResourceAttributes['k8s.container.name'] AS container,
    ResourceAttributes['k8s.pod.name'] AS pod,
    series,
    multiIf(
        name = 'container.cpu.time', 'cpu_seconds',
        name = 'container.cpu.usage', 'cpu_cores',
        'memory_bytes'
    ) AS metric,
    t,
    v
FROM (
    {{points "usageMetrics" "containerFilter"}}
)
