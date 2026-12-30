-- The workload's Jobs in the window, from kube-state-metrics: when each was
-- created and how it ended. A Job that was deleted and created again under the
-- same name counts each time.
{{define "runJobMetrics"}}'kube_job_created', 'kube_job_owner', 'kube_job_complete', 'kube_job_failed'{{end}}
{{define "runJobFilter"}}
    Attributes['namespace'] = {namespace:String}
    AND match(Attributes['job_name'], {jobRegex:String})
    AND {{template "clusterFilter" .}}
{{end}}
SELECT
    job,
    created,
    multiIf(
        max(metric = 'kube_job_complete'), 'Succeeded',
        max(metric = 'kube_job_failed'), 'Failed',
        maxIf(t, metric = 'kube_job_created') > {end:UInt32} - 300, 'Unfinished',
        'Unknown'
    ) AS state
FROM (
    SELECT
        name AS metric,
        t,
        Attributes['job_name'] AS job,
        maxIf(points.v, name = 'kube_job_created') OVER (PARTITION BY Attributes['job_name'] ORDER BY t) AS created,
        max(
            name = 'kube_job_owner' AND Attributes['owner_kind'] = {kind:String} AND has({workloads:Array(String)}, Attributes['owner_name'])
        ) OVER (PARTITION BY Attributes['job_name']) AS owned
    FROM (
        {{points "runJobMetrics" "runJobFilter"}}
    ) AS points
    -- Both conditions have a series for each status, of which one is 1.
    WHERE NOT isNaN(v) AND (name NOT IN ('kube_job_complete', 'kube_job_failed') OR (v = 1 AND Attributes['condition'] = 'true'))
)
WHERE created > 0 AND (owned OR {podsBy:String} != 'Job')
GROUP BY job, created
ORDER BY job, created
