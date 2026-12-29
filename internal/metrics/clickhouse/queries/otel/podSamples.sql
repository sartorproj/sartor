-- Start times of the workload's pods over the window; 0 when unknown. The pods
-- are those of the k8s_cluster receiver, and the k8sattributes processor adds
-- the start time.
{{define "podSampleMetrics"}}'k8s.pod.phase'{{end}}
SELECT
    ResourceAttributes['k8s.pod.name'] AS pod,
    series,
    'pod_created' AS metric,
    t,
    if(isNaN(v), v, toFloat64(toUnixTimestamp(parseDateTimeBestEffortOrZero(ResourceAttributes['k8s.pod.start_time'])))) AS v
FROM (
    {{points "podSampleMetrics" "podFilter"}}
) AS points
