-- Total requests and limits of the queried workloads by cluster, and the number
-- of containers without a limit, at each step. Only containers of pending and
-- running pods count. A cluster without any container has no row.
SELECT
    ts,
    cluster,
    sumOrNullIf(cpu_request, counted) AS cpu_request,
    sumOrNullIf(mem_request, counted) AS mem_request,
    sumOrNullIf(cpu_limit, counted) AS cpu_limit,
    sumOrNullIf(mem_limit, counted) AS mem_limit,
    if(max(known) = 1, countIf(counted AND known = 1 AND containers.cpu_limit IS NULL), NULL) AS cpu_unlimited,
    if(max(known) = 1, countIf(counted AND known = 1 AND containers.mem_limit IS NULL), NULL) AS mem_unlimited
FROM (
    SELECT
        cluster,
        ts,
        cpu_request,
        mem_request,
        cpu_limit,
        mem_limit,
        known,
        max(active) OVER (PARTITION BY cluster, namespace, pod, ts) = 1 AND {{template "fleetSelected" .}} AS counted
    FROM (
        SELECT
            cluster,
            namespace,
            pod,
            any(owner) AS owner,
            container,
            ts,
            maxOrNullIf(value, metric = 'cpu_request') AS cpu_request,
            maxOrNullIf(value, metric = 'memory_request') AS mem_request,
            maxOrNullIf(value, metric = 'cpu_limit') AS cpu_limit,
            maxOrNullIf(value, metric = 'memory_limit') AS mem_limit,
            max(metric = 'container') AS known,
            maxIf(value, metric = 'active') AS active
        FROM (
            SELECT
                any(cluster) AS cluster,
                any(namespace) AS namespace,
                any(pod) AS pod,
                any(owner) AS owner,
                any(container) AS container,
                metric,
                ts,
                argMax(v, t) AS value
            FROM (
                SELECT
                    *,
                    arrayJoin(range(
                        toUInt32(intDiv(t + {step:UInt32} - 1, {step:UInt32}) * {step:UInt32}),
                        toUInt32(t + {lookback:UInt32}),
                        {step:UInt32}
                    )) AS ts
                FROM (
                    {{template "fleetRequestSamples" .}}
                )
            )
            WHERE ts >= {start:UInt32} AND ts <= {end:UInt32}
            GROUP BY series, metric, ts
            HAVING NOT isNaN(value)
        )
        GROUP BY cluster, namespace, pod, container, ts
    )
) AS containers
GROUP BY cluster, ts
ORDER BY cluster, ts
