-- The given quantile over time of the busiest pod's memory.
SELECT container, quantileExactInclusive({quantile:Float64})(busiest_mem) AS value
FROM (
    SELECT container, ts, max(mem) AS busiest_mem
    FROM (
        {{template "podUsage" .}}
    )
    GROUP BY container, ts
)
GROUP BY container
ORDER BY container
