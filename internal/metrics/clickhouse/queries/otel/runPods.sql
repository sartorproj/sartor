-- The workload's pods in the window, with their Job and start time, which the
-- k8sattributes processor adds. An empty owner_kind means that it doesn't.
{{define "runPodMetrics"}}'container.memory.working_set', 'k8s.pod.phase'{{end}}
SELECT
    ResourceAttributes['k8s.pod.name'] AS pod,
    if(owner = '', '', 'Job') AS owner_kind,
    max(ResourceAttributes['k8s.job.name']) AS owner,
    toUnixTimestamp(parseDateTimeBestEffortOrZero(max(ResourceAttributes['k8s.pod.start_time']))) AS created
FROM (
    {{points "runPodMetrics" "podFilter"}}
)
WHERE NOT isNaN(v)
GROUP BY pod
ORDER BY pod
