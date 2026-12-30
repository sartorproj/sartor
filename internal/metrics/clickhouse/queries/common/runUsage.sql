-- Usage of every container of the workload's pods in the whole window, also of
-- pods that ran for a short time. cpu is the highest value the kubelet reports,
-- or else the highest rate between two samples: a rate over a fixed window would
-- be too low for a pod that ran for less, and is NULL with one sample. The rate
-- comes second, because a collector can give a counter the time at which it
-- asked for it instead of when it was measured. That is several seconds off,
-- which matters between two samples.
SELECT
    pod,
    container,
    minOrNullIf(t, metric = 'memory_bytes') AS first_sample,
    maxOrNullIf(t, metric = 'memory_bytes') AS last_sample,
    uniqExactIf(t, metric = 'memory_bytes') AS samples,
    coalesce(maxOrNullIf(v, metric = 'cpu_cores'), maxOrNullIf(rate, metric = 'cpu_seconds')) AS cpu,
    maxOrNullIf(v, metric = 'memory_bytes') AS mem
FROM (
    SELECT
        pod,
        container,
        metric,
        t,
        v,
        lagInFrame(toNullable(t)) OVER previous AS previous_t,
        lagInFrame(toNullable(v)) OVER previous AS previous_v,
        if(
            metric = 'cpu_seconds' AND t > previous_t AND t - previous_t <= 300,
            -- A counter that went down was reset by a container restart.
            if(v >= previous_v, v - previous_v, v) / (t - previous_t),
            NULL
        ) AS rate
    FROM (
        SELECT pod, container, metric, series, t, max(all_samples.v) AS v
        FROM (
            {{template "usageSamples" .}}
        ) AS all_samples
        WHERE NOT isNaN(all_samples.v)
        GROUP BY pod, container, metric, series, t
    ) AS samples
    WINDOW previous AS (PARTITION BY pod, container, metric, series ORDER BY t ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)
)
WHERE container != ''
GROUP BY pod, container
ORDER BY pod, container
