-- Restarts of the workload's containers, from the k8s_cluster receiver, with the
-- reason of the last termination and the memory at the same time. The reason is
-- an optional resource attribute of the receiver; the start time of the pod is
-- added by the k8sattributes processor.
{{define "restartMetrics"}}
    'k8s.container.restarts', 'k8s.container.memory_limit', 'k8s.container.memory_request'
{{end}}
SELECT
    ResourceAttributes['k8s.pod.name'] AS pod,
    ResourceAttributes['k8s.pod.uid'] AS uid,
    ResourceAttributes['k8s.container.name'] AS container,
    '' AS counter,
    signal.1 AS metric,
    t,
    signal.2 AS v
FROM (
    {{points "restartMetrics" "containerFilter"}}
) AS points
ARRAY JOIN if(
    name = 'k8s.container.restarts',
    arrayConcat(
        [('restarts', points.v)],
        if(
            ResourceAttributes['k8s.container.status.last_terminated_reason'] = '',
            [],
            [('oom_killed', toFloat64(ResourceAttributes['k8s.container.status.last_terminated_reason'] = 'OOMKilled'))]
        ),
        if(
            ResourceAttributes['k8s.pod.start_time'] = '',
            [],
            [('pod_created', toFloat64(toUnixTimestamp(parseDateTimeBestEffortOrZero(ResourceAttributes['k8s.pod.start_time']))))]
        )
    ),
    [(replaceOne(name, 'k8s.container.', ''), points.v)]
) AS signal
