-- Usage of one container aggregated over the workload's pods, and the number
-- of pods with samples, at each step.
SELECT
    ts,
    multiIf(
        {aggregation:String} = 'max', max(usage),
        {aggregation:String} = 'sum', sum(usage),
        avg(usage)
    ) AS value,
    count() AS pods
FROM (
    SELECT pod, ts, if({resource:String} = 'cpu', cpu, mem) AS usage
    FROM (
        {{template "podUsage" .}}
    )
    WHERE container = {container:String}
)
WHERE usage IS NOT NULL
GROUP BY ts
ORDER BY ts
