-- The workload's pods in the window, with what created them and when, from
-- kube-state-metrics.
{{define "runPodMetrics"}}'kube_pod_owner', 'kube_pod_created'{{end}}
SELECT
    Attributes['pod'] AS pod,
    anyIf(Attributes['owner_kind'], name = 'kube_pod_owner') AS owner_kind,
    anyIf(Attributes['owner_name'], name = 'kube_pod_owner') AS owner,
    maxIf(v, name = 'kube_pod_created') AS created
FROM (
    {{points "runPodMetrics" "podFilter"}}
)
WHERE NOT isNaN(v)
GROUP BY pod
ORDER BY pod
