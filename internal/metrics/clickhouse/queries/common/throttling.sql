-- CPU throttling of the workload's containers over the window, and what it was
-- measured under. throttled_percent is the share of throttled CPU periods over
-- all pods, coverage the share of the steps with usage under a CPU limit that it
-- was measured in, and cpu_limit the average limit. oldest_sample is the first
-- time with memory usage. requested is 1 when requests are reported: without a
-- limit next to them, the container has none.
WITH
    rates AS (
        SELECT
            pod,
            container,
            series,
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
        WHERE ts >= {start:UInt32} AND ts <= {end:UInt32}
            AND NOT (metric IN ('throttled_periods', 'periods', 'cpu_seconds') AND isNaN(v))
        GROUP BY pod, container, series, metric, ts
        HAVING NOT isNaN(last)
    ),
    -- Both counters of a cgroup have the same attributes. One without the other
    -- says nothing about the share.
    counters AS (
        SELECT
            pod,
            container,
            ts,
            maxOrNullIf(rate, metric = 'throttled_periods') AS throttled,
            maxOrNullIf(rate, metric = 'periods') AS elapsed,
            if(throttled IS NULL, NULL, elapsed) AS periods,
            maxOrNullIf(if(metric = 'cpu_seconds', rate, last), metric IN ('cpu_seconds', 'cpu_cores')) AS cpu,
            maxOrNullIf(last, metric = 'cpu_limit') AS cpu_limit,
            max(metric = 'memory_bytes') AS sampled,
            -- With a single sample there is no rate to expect either.
            max(metric = 'memory_bytes' AND seconds > 0) AS in_use,
            max(metric = 'request') AS requested
        FROM rates
        GROUP BY pod, container, series, ts
    ),
    pods AS (
        SELECT
            pod,
            container,
            ts,
            sumOrNullIf(counters.throttled, counters.periods IS NOT NULL) AS throttled,
            sumOrNull(counters.periods) AS periods,
            max(counters.cpu_limit) AS cpu_limit,
            max(counters.sampled) AS sampled,
            max(counters.requested) AS requested,
            max(counters.in_use) AND NOT (requested AND cpu_limit IS NULL) AS expected,
            -- Counters that stand still while the container uses CPU are stale.
            ifNull(periods > 0 OR (periods = 0 AND max(counters.cpu) < 0.001), 0) AS measured,
            -- The other metrics tell better than the pod's name whether it
            -- belongs to the workload.
            max(max(counters.sampled OR counters.requested OR counters.cpu_limit IS NOT NULL)) OVER (PARTITION BY pod) AS known
        FROM counters
        GROUP BY pod, container, ts
    ),
    steps AS (
        SELECT
            container,
            ts,
            sumOrNullIf(pods.throttled, known AND measured) AS throttled,
            sumOrNullIf(pods.periods, known AND measured) AS periods,
            max(pods.cpu_limit) AS cpu_limit,
            max(pods.sampled) AS sampled,
            max(pods.requested) AS requested,
            countIf(expected) AS expected_pods,
            countIf(expected AND measured) AS measured_pods
        FROM pods
        GROUP BY container, ts
    )
SELECT
    container,
    if(sumOrNull(periods) = 0, 0, 100 * sumOrNull(throttled) / sumOrNull(periods)) AS throttled_percent,
    sum(measured_pods) / nullIf(sum(expected_pods), 0) AS coverage,
    avg(cpu_limit) AS cpu_limit,
    minOrNullIf(ts, sampled) AS oldest_sample,
    max(requested) AS requested
FROM steps
GROUP BY container
ORDER BY container
