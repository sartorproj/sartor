-- Minimum, median and maximum over time of the workload's desired replica count.
SELECT
    min(replicas) AS min_replicas,
    quantileExactInclusive(0.5)(replicas) AS median_replicas,
    max(replicas) AS max_replicas
FROM (
    SELECT ts, argMax(v, t) AS replicas
    FROM (
        SELECT t, v, {{template "gridPoints"}} AS ts
        FROM (
            {{template "replicaSamples" .}}
        )
    )
    WHERE ts >= {start:UInt32} AND ts <= {end:UInt32}
    GROUP BY ts
    HAVING NOT isNaN(replicas)
)
HAVING count() > 0
