-- The workload's Jobs in the window, from the k8s_cluster receiver: when each was
-- first seen and how it ended. Nothing says what created a Job, so its name has
-- to. A Job without active pods waits up to six minutes before it tries again.
-- One that is there from the beginning of the window is older than the window.
{{define "runJobMetrics"}}
    'k8s.job.active_pods', 'k8s.job.desired_successful_pods', 'k8s.job.failed_pods', 'k8s.job.successful_pods'
{{end}}
{{define "runJobFilter"}}
    ResourceAttributes['k8s.namespace.name'] = {namespace:String}
    AND match(ResourceAttributes['k8s.job.name'], {jobRegex:String})
    AND {{template "clusterFilter" .}}
{{end}}
SELECT
    job,
    if(first_seen <= {start:UInt32} - {lookback:UInt32} + 300, {start:UInt32} - {lookback:UInt32} - 1, first_seen) AS created,
    multiIf(
        active = 0 AND successful > 0 AND (desired IS NULL OR successful >= desired), 'Succeeded',
        active = 0 AND failed > 0 AND (last_active < {end:UInt32} - 360 OR last_seen <= {end:UInt32} - 300), 'Failed',
        last_seen > {end:UInt32} - 300, 'Unfinished',
        'Unknown'
    ) AS state
FROM (
    SELECT
        ResourceAttributes['k8s.job.name'] AS job,
        min(t) AS first_seen,
        max(t) AS last_seen,
        argMaxIf(v, t, name = 'k8s.job.active_pods') AS active,
        maxIf(t, name = 'k8s.job.active_pods' AND v > 0) AS last_active,
        maxIf(v, name = 'k8s.job.failed_pods') AS failed,
        maxIf(v, name = 'k8s.job.successful_pods') AS successful,
        maxOrNullIf(v, name = 'k8s.job.desired_successful_pods') AS desired
    FROM (
        {{points "runJobMetrics" "runJobFilter"}}
    )
    WHERE NOT isNaN(v)
    GROUP BY job, ResourceAttributes['k8s.job.uid']
)
ORDER BY job, created
