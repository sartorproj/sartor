-- The latest value of the kube-state-metrics series that describe the workload,
-- its pods, and the autoscalers, quotas and limit ranges of its namespace.
{{define "stateMetrics"}}
    'kube_deployment_created', 'kube_statefulset_created', 'kube_daemonset_created',
    {{template "replicaMetrics" .}},
    'kube_pod_status_phase', 'kube_pod_container_info', 'kube_pod_container_resource_requests',
    'kube_pod_container_resource_limits', 'kube_pod_container_status_last_terminated_reason',
    {{template "namespaceMetrics" .}}
{{end}}
{{define "namespaceMetrics"}}
    'kube_resourcequota', 'kube_limitrange',
    'kube_horizontalpodautoscaler_info', 'kube_horizontalpodautoscaler_labels',
    'kube_horizontalpodautoscaler_spec_target_metric',
    'kube_horizontalpodautoscaler_spec_min_replicas', 'kube_horizontalpodautoscaler_spec_max_replicas',
    'kube_verticalpodautoscaler_labels', 'kube_verticalpodautoscaler_spec_updatepolicy_updatemode',
    'kube_verticalpodautoscaler_spec_resourcepolicy_container_policies_minallowed_cpu',
    'kube_verticalpodautoscaler_spec_resourcepolicy_container_policies_minallowed_memory',
    'kube_verticalpodautoscaler_spec_resourcepolicy_container_policies_maxallowed_cpu',
    'kube_verticalpodautoscaler_spec_resourcepolicy_container_policies_maxallowed_memory'
{{end}}
{{define "stateFilter"}}
    Attributes['namespace'] = {namespace:String}
    AND (
        MetricName IN ({{template "namespaceMetrics" .}})
        OR Attributes[lower({kind:String})] = {workload:String}
        OR match(Attributes['pod'], {podRegex:String})
    )
    AND {{template "clusterFilter" .}}
{{end}}
SELECT metric, labels, max(latest) AS value
FROM (
    SELECT
        name AS metric,
        mapFilter((label, _) -> label NOT IN ('instance', 'job', 'uid', 'namespace'), any(Attributes)) AS labels,
        argMax(v, t) AS latest
    FROM (
        {{points "stateMetrics" "stateFilter"}}
    )
    GROUP BY name, series
    HAVING NOT isNaN(latest)
)
GROUP BY metric, labels
