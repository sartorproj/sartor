-- Restarts and OOM kills of the workload's containers in the window. An OOM kill
-- is a restart after a termination with the reason OOMKilled. oom_events counts
-- the kernel's OOM kills, which include processes in a container that keeps
-- running. terminations is 1 when the reason of a termination is known.
SELECT
    container,
    sumOrNullIf(increase, restart_count IS NOT NULL) AS restarts,
    sumOrNullIf(increase, restart_count IS NOT NULL AND oom_killed = 1) AS oom_kills,
    sumOrNullIf(increase, event_count IS NOT NULL) AS oom_events,
    maxOrNullIf(since, increase > 0 AND oom_killed = 1) AS last_oom,
    maxOrNullIf(coalesce(memory, memory_before), increase > 0 AND oom_killed = 1) AS oom_memory,
    max(oom_killed IS NOT NULL AND counter = '') AS terminations
FROM (
    SELECT
        container,
        counter,
        counts.restarts AS restart_count,
        counts.oom_events AS event_count,
        since,
        memory,
        argMax(memory, since) OVER (PARTITION BY pod, container ORDER BY since ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) AS memory_before,
        if(counts.oom_events IS NULL, terminated, 1) AS oom_killed,
        max(created) OVER (PARTITION BY pod, uid) AS pod_created,
        lagInFrame(ifNull(counts.restarts, counts.oom_events)) OVER (
            PARTITION BY pod, uid, container, counter ORDER BY ifNull(counts.restarts, counts.oom_events)
            ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW
        ) AS previous,
        -- The first count may be from before the window, unless the pod is newer.
        multiIf(
            previous IS NOT NULL, previous,
            pod_created >= {start:UInt32}, 0,
            ifNull(counts.restarts, counts.oom_events)
        ) AS base,
        ifNull(counts.restarts, counts.oom_events) - base AS increase
    FROM (
        SELECT
            pod,
            uid,
            container,
            counter,
            scrape.restarts AS restarts,
            scrape.oom_events AS oom_events,
            min(t) AS since,
            max(terminated) AS terminated,
            argMin(memory, t) AS memory,
            max(created) AS created
        FROM (
            SELECT
                pod,
                uid,
                container,
                counter,
                t,
                maxOrNullIf(v, metric = 'restarts') AS restarts,
                maxOrNullIf(v, metric = 'oom_events') AS oom_events,
                maxOrNullIf(v, metric = 'oom_killed') AS terminated,
                coalesce(maxOrNullIf(v, metric = 'memory_limit'), maxOrNullIf(v, metric = 'memory_request')) AS memory,
                maxOrNullIf(v, metric = 'pod_created') AS created
            FROM (
                {{template "restartSamples" .}}
            )
            WHERE NOT isNaN(v)
            GROUP BY pod, uid, container, counter, t
        ) AS scrape
        GROUP BY pod, uid, container, counter, restarts, oom_events
    ) AS counts
)
WHERE container != ''
GROUP BY container
ORDER BY container
