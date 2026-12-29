-- P95 and P99 over time of the busiest pod's usage, and the first time with
-- memory usage.
SELECT
    container,
    quantileExactInclusive(0.95)(busiest_cpu) AS cpu_p95,
    quantileExactInclusive(0.99)(busiest_cpu) AS cpu_p99,
    quantileExactInclusive(0.95)(busiest_mem) AS mem_p95,
    quantileExactInclusive(0.99)(busiest_mem) AS mem_p99,
    minOrNullIf(ts, busiest_mem IS NOT NULL) AS oldest_sample
FROM (
    SELECT container, ts, max(cpu) AS busiest_cpu, max(mem) AS busiest_mem
    FROM (
        {{template "podUsage" .}}
    )
    GROUP BY container, ts
)
GROUP BY container
ORDER BY container
