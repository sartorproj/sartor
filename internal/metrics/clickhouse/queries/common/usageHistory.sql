-- Usage of the busiest pod at each step.
SELECT container, ts, max(cpu) AS cpu, max(mem) AS mem
FROM (
    {{template "podUsage" .}}
)
GROUP BY container, ts
ORDER BY container, ts
