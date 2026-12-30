-- usageSeries for pods that end. A run can be shorter than a step, so the pods
-- are aggregated every few seconds, over the samples of the last recent seconds,
-- and the result is the highest value since the step before. CPU is that of
-- runUsage. resumed is NULL for a step without samples, or else the number of
-- its pods that also have samples in an earlier step.
SELECT
    toUInt32(intDiv(at + {step:UInt32} - 1, {step:UInt32}) * {step:UInt32}) AS ts,
    max(total) AS value,
    max(running) AS pods,
    maxOrNullIf(earlier, sampled > 0) AS resumed
FROM (
    SELECT
        at,
        multiIf(
            {aggregation:String} = 'max', max(usage),
            {aggregation:String} = 'sum', sum(usage),
            avg(usage)
        ) AS total,
        count(usage) AS running,
        countIf(ends_step) AS sampled,
        countIf(ends_step AND first_t + {step:UInt32} <= at) AS earlier
    FROM (
        SELECT
            pod,
            look.1 AS at,
            max(look.2) AS ends_step,
            coalesce(
                maxOrNullIf(v, NOT look.2 AND metric != 'cpu_seconds'),
                maxOrNullIf(rate, NOT look.2)
            ) AS usage,
            min(min(t)) OVER (PARTITION BY pod) AS first_t
        FROM (
            SELECT
                pod,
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
                ) AS rate,
                -- When the sample is looked at, and the end of its step, where it
                -- only counts for resumed.
                arrayJoin(arrayPushBack(
                    arrayMap(at -> (at, false), range(
                        toUInt32(intDiv(t + {every:UInt32} - 1, {every:UInt32}) * {every:UInt32}),
                        toUInt32(t + {recent:UInt32}),
                        {every:UInt32}
                    )),
                    (toUInt32(intDiv(t + {step:UInt32} - 1, {step:UInt32}) * {step:UInt32}), true)
                )) AS look
            FROM (
                -- The names of the pods would take most of the memory.
                SELECT cityHash64(all_samples.pod) AS pod, metric, series, t, v
                FROM (
                    {{template "usageSamples" .}}
                ) AS all_samples
                WHERE container = {container:String}
                    AND (metric = 'memory_bytes') = ({resource:String} = 'memory')
                    AND NOT isNaN(v)
            )
            WINDOW previous AS (PARTITION BY pod, metric, series ORDER BY t ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW)
        )
        WHERE at > {start:UInt32} - {step:UInt32} AND at <= {end:UInt32}
        GROUP BY pod, at
    )
    GROUP BY at
)
GROUP BY ts
ORDER BY ts
