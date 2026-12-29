-- Minimum, median and maximum over time of the number of pods with memory usage,
-- for workloads without a metric for their replica count.
SELECT
    min(pods) AS min_replicas,
    quantileExactInclusive(0.5)(pods) AS median_replicas,
    max(pods) AS max_replicas
FROM (
    SELECT ts, uniqExact(pod) AS pods
    FROM (
        {{template "podUsage" .}}
    )
    WHERE mem IS NOT NULL
    GROUP BY ts
)
HAVING count() > 0
