-- CPU throttling of the workload's containers over the window, and what it was
-- measured under. throttled_percent is the share of throttled CPU periods over
-- all pods and cpu_limit the average limit. oldest_sample is the first time with
-- memory usage. requested is 1 when requests are reported: without a limit next
-- to them, the container has none.
SELECT
    container,
    100 * sumOrNull(throttled) / nullIf(sumOrNull(periods), 0) AS throttled_percent,
    avg(cpu_limit) AS cpu_limit,
    minOrNullIf(ts, sampled) AS oldest_sample,
    max(requested) AS requested
FROM (
    SELECT
        container,
        ts,
        sumOrNullIf(rate, metric = 'throttled_periods') AS throttled,
        sumOrNullIf(rate, metric = 'periods') AS periods,
        maxOrNullIf(last, metric = 'cpu_limit') AS cpu_limit,
        max(metric = 'memory_bytes') AS sampled,
        max(metric = 'request') AS requested
    FROM (
        SELECT
            container,
            metric,
            ts,
            {lookback:UInt32} AS rate_window,
            {{template "counterRate" .}}
        FROM (
            SELECT *, {{template "gridPoints"}} AS ts
            FROM (
                {{template "throttlingSamples" .}}
            )
        )
        WHERE ts >= {start:UInt32} AND ts <= {end:UInt32} AND NOT (metric IN ('throttled_periods', 'periods') AND isNaN(v))
        GROUP BY container, series, metric, ts
        HAVING NOT isNaN(last)
    )
    GROUP BY container, ts
)
GROUP BY container
ORDER BY container
