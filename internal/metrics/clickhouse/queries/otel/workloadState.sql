-- State of the workload and its pods, and the autoscalers and quotas of its
-- namespace, from the k8s_cluster receiver as series of kube-state-metrics.
{{define "stateMetrics"}}
    {{template "replicaMetrics" .}},
    'k8s.pod.phase', 'k8s.container.restarts', 'k8s.container.cpu_request', 'k8s.container.memory_request',
    'k8s.container.cpu_limit', 'k8s.container.memory_limit',
    {{template "namespaceMetrics" .}}
{{end}}
{{define "namespaceMetrics"}}
    'k8s.hpa.min_replicas', 'k8s.hpa.max_replicas', 'k8s.resource_quota.hard_limit'
{{end}}
{{define "stateFilter"}}
    (
        MetricName IN ({{template "namespaceMetrics" .}})
        AND ResourceAttributes['k8s.namespace.name'] = {namespace:String}
        AND {{template "clusterFilter" .}}
    )
    OR ({{template "podFilter" .}})
{{end}}
SELECT
    state.1 AS metric,
    mapFilter((_, label) -> label != '', state.2) AS labels,
    max(state.3) AS value
FROM (
    SELECT
        name,
        any(ResourceAttributes) AS r,
        any(Attributes) AS a,
        argMax(v, t) AS latest,
        map('pod', r['k8s.pod.name'], 'container', r['k8s.container.name']) AS container,
        map('horizontalpodautoscaler', r['k8s.hpa.name']) AS hpa
    FROM (
        {{points "stateMetrics" "stateFilter"}}
    )
    GROUP BY name, series
    HAVING NOT isNaN(latest)
)
ARRAY JOIN multiIf(
    name = 'k8s.pod.phase', [
        ('kube_pod_status_phase', map('pod', r['k8s.pod.name'], 'phase', transform(latest, [1, 2], ['Pending', 'Running'], 'Other')), 1.)
    ],
    name = 'k8s.container.restarts', [
        ('kube_pod_container_info', container, 1.),
        ('kube_pod_container_status_last_terminated_reason', mapUpdate(container, map('reason', r['k8s.container.status.last_terminated_reason'])), 1.)
    ],
    name IN ('k8s.container.cpu_request', 'k8s.container.memory_request'), [
        ('kube_pod_container_resource_requests', mapUpdate(container, map('resource', extract(name, '(cpu|memory)'))), latest)
    ],
    name IN ('k8s.container.cpu_limit', 'k8s.container.memory_limit'), [
        ('kube_pod_container_resource_limits', mapUpdate(container, map('resource', extract(name, '(cpu|memory)'))), latest)
    ],
    name = 'k8s.resource_quota.hard_limit', [
        -- The receiver reports CPU in millicores.
        ('kube_resourcequota', map('resourcequota', r['k8s.resourcequota.name'], 'type', 'hard', 'resource', a['resource']), if(endsWith(a['resource'], '.cpu'), latest / 1000, latest))
    ],
    name = 'k8s.hpa.min_replicas', [('kube_horizontalpodautoscaler_spec_min_replicas', hpa, latest)],
    name = 'k8s.hpa.max_replicas', [
        ('kube_horizontalpodautoscaler_spec_max_replicas', hpa, latest),
        ('kube_horizontalpodautoscaler_info', mapUpdate(hpa, map('scaletargetref_kind', r['k8s.hpa.scaletargetref.kind'], 'scaletargetref_name', r['k8s.hpa.scaletargetref.name'])), 1.)
    ],
    [
        (concat('kube_', lower({kind:String}), '_created'), CAST(map(), 'Map(String, String)'), 1.),
        (transform({kind:String}, ['Deployment', 'StatefulSet'], ['kube_deployment_spec_replicas', 'kube_statefulset_replicas'], 'kube_daemonset_status_desired_number_scheduled'), CAST(map(), 'Map(String, String)'), latest)
    ]
) AS state
GROUP BY metric, labels
