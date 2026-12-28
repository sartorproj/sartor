-- What happened to the workload's pods in the window: when the newest version
-- and the oldest pod that exists now were created, how many pods there were,
-- and how many of those that are gone lived for less than shortLifetime.
-- Without creation times of ReplicaSets, the version of a Deployment is as old
-- as its first pod in the window.
SELECT
    coalesce(max(newest_replicaset), if({kind:String} = 'Deployment', max(first_pod), NULL)) AS last_rollout,
    min(oldest_running) AS oldest_pod,
    nullIf(sum(known_pods), 0) AS pods,
    if(max(first_pod) IS NULL, NULL, sum(short_lived)) AS short_lived_pods
FROM (
    SELECT
        maxOrNullIf(created, metric = 'replicaset_created' AND running) AS newest_replicaset,
        minOrNullIf(first_created, metric = 'pod_created') AS first_pod,
        minOrNullIf(created, metric = 'pod_created' AND running) AS oldest_running,
        countIf(metric = 'pod_created') AS known_pods,
        countIf(metric = 'pod_created' AND NOT running AND age < {shortLifetime:UInt32}) AS short_lived
    FROM (
        -- A pod of a StatefulSet that was replaced is the same pod.
        SELECT
            pod,
            metric,
            max(fresh) AS running,
            coalesce(maxOrNullIf(created, fresh), max(created)) AS created,
            min(series_pods.created) AS first_created,
            max(age) AS age
        FROM (
            SELECT
                pod,
                metric,
                NOT isNaN(argMax(v, t)) AND max(t) > {end:UInt32} - {lookback:UInt32} AS fresh,
                maxOrNullIf(v, v > 0) AS created,
                maxOrNullIf(t - v, v > 0) AS age
            FROM (
                {{template "podSamples" .}}
            )
            GROUP BY pod, metric, series
        ) AS series_pods
        GROUP BY pod, metric
    )
    GROUP BY if({kind:String} = 'Deployment', replaceRegexpOne(pod, '-[^-]*$', ''), '')
)
HAVING count() > 0
