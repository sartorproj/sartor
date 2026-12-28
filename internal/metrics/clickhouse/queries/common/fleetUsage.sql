-- Total usage of the queried workloads by cluster, averaged over each step.
--
-- CPU is the sum of the rates over the step. Memory is totaled every 5 minutes
-- and then averaged over the times with data, so a pod counts for as long as it
-- ran. A CPU usage gauge is averaged like memory; it is only used for
-- containers without a CPU time counter. Duplicate series count once.
SELECT
    step_ts AS ts,
    cluster,
    sumOrNullIf(gauge_cores, rate IS NULL) / length(groupUniqArrayArrayIf(cores_at, rate IS NULL)) AS gauge_cpu,
    if(sumOrNull(rate) IS NULL AND gauge_cpu IS NULL, NULL, ifNull(sumOrNull(rate), 0) + ifNull(gauge_cpu, 0)) AS cpu,
    sumOrNull(bytes) / length(groupUniqArrayArray(bytes_at)) AS mem
FROM (
    SELECT
        cluster,
        namespace,
        pod,
        any(owner) AS owner,
        container,
        toUInt32(intDiv(ts + {step:UInt32} - 1, {step:UInt32}) * {step:UInt32}) AS step_ts,
        maxOrNullIf(value, metric = 'cpu_seconds') AS rate,
        sumOrNullIf(value, metric = 'cpu_cores') AS gauge_cores,
        groupArrayIf(ts, metric = 'cpu_cores' AND value IS NOT NULL) AS cores_at,
        sumOrNullIf(value, metric = 'memory_bytes') AS bytes,
        groupArrayIf(ts, metric = 'memory_bytes' AND value IS NOT NULL) AS bytes_at
    FROM (
        SELECT
            cluster,
            namespace,
            pod,
            any(owner) AS owner,
            container,
            metric,
            ts,
            max(if(metric = 'cpu_seconds', rate, if(isNaN(last), NULL, last))) AS value
        FROM (
            SELECT
                any(cluster) AS cluster,
                any(namespace) AS namespace,
                any(pod) AS pod,
                any(owner) AS owner,
                any(container) AS container,
                metric,
                ts,
                {step:UInt32} AS rate_window,
                {{template "counterRate" .}}
            FROM (
                SELECT
                    *,
                    least({step:UInt32}, 300) AS grid,
                    arrayJoin(if(
                        metric = 'cpu_seconds',
                        [toUInt32(intDiv(t + {step:UInt32} - 1, {step:UInt32}) * {step:UInt32})],
                        range(toUInt32(intDiv(t + grid - 1, grid) * grid), toUInt32(t + 300), toUInt32(grid))
                    )) AS ts
                FROM (
                    {{template "fleetUsageSamples" .}}
                )
            )
            WHERE ts > {start:UInt32} - {step:UInt32} AND ts <= {end:UInt32} AND NOT (metric = 'cpu_seconds' AND isNaN(v))
            GROUP BY series, metric, ts
        )
        GROUP BY cluster, namespace, pod, container, metric, ts
    )
    GROUP BY cluster, namespace, pod, container, step_ts
)
WHERE {{template "fleetSelected" .}}
GROUP BY cluster, step_ts
ORDER BY cluster, step_ts
