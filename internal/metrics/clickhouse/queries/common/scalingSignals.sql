-- Median and maximum over time of the busiest pod's usage, and the median of the
-- usage of all pods.
SELECT
    container,
    quantileExactInclusive(0.5)(busiest_cpu) AS cpu_p50,
    max(busiest_cpu) AS cpu_max,
    quantileExactInclusive(0.5)(total_cpu) AS cpu_total_p50,
    quantileExactInclusive(0.5)(busiest_mem) AS mem_p50,
    max(busiest_mem) AS mem_max,
    quantileExactInclusive(0.5)(total_mem) AS mem_total_p50
FROM (
    SELECT
        container,
        ts,
        max(cpu) AS busiest_cpu,
        sumOrNull(cpu) AS total_cpu,
        max(mem) AS busiest_mem,
        sumOrNull(mem) AS total_mem
    FROM (
        {{template "podUsage" .}}
    )
    GROUP BY container, ts
)
GROUP BY container
ORDER BY container
