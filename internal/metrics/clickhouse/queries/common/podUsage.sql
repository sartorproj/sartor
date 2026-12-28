-- Usage of each pod's containers on a grid of step seconds from start to end.
-- A grid point covers the lookback before it, like a PromQL rate(...[5m]) or
-- instant selector. CPU is the rate of the CPU time counter, or else the
-- average of the usage gauge. Memory is the latest sample. A NaN sample ends its
-- series. Duplicate series of a pod count once.
SELECT
    container,
    pod,
    ts,
    coalesce(maxOrNullIf(rate, metric = 'cpu_seconds'), maxOrNullIf(average, metric = 'cpu_cores')) AS cpu,
    maxOrNullIf(last, metric = 'memory_bytes' AND NOT isNaN(last)) AS mem
FROM (
    SELECT
        container,
        pod,
        metric,
        ts,
        {lookback:UInt32} AS rate_window,
        {{template "counterRate" .}},
        avg(v) AS average
    FROM (
        SELECT
            container,
            pod,
            series,
            metric,
            t,
            v,
            arrayJoin(range(
                toUInt32(intDiv(t + {step:UInt32} - 1, {step:UInt32}) * {step:UInt32}),
                toUInt32(t + {lookback:UInt32}),
                {step:UInt32}
            )) AS ts
        FROM (
            {{template "usageSamples" .}}
        )
    )
    WHERE ts >= {start:UInt32} AND ts <= {end:UInt32} AND NOT (metric != 'memory_bytes' AND isNaN(v))
    GROUP BY container, pod, series, metric, ts
)
GROUP BY container, pod, ts
