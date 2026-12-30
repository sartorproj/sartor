-- OOM kills that ended a container which was not started again, so that they are
-- no restart. known is 1 when the reasons of terminations are reported.
SELECT
    container,
    countIf(killed_at IS NOT NULL) AS oom_kills,
    max(killed_at) AS last_oom,
    maxOrNullIf(memory, killed_at IS NOT NULL) AS oom_memory,
    max(terminated) AS known
FROM (
    SELECT
        pod,
        container,
        minOrNullIf(t, metric = 'oom_killed' AND v = 1) AS killed_at,
        coalesce(maxOrNullIf(v, metric = 'memory_limit'), maxOrNullIf(v, metric = 'memory_request')) AS memory,
        max(metric IN ('terminated', 'oom_killed')) AS terminated
    FROM (
        {{template "terminationSamples" .}}
    )
    WHERE NOT isNaN(v)
    GROUP BY pod, container
)
WHERE container != ''
GROUP BY container
ORDER BY container
