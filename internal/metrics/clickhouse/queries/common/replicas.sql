-- Latest desired replica count of the workload.
SELECT argMax(v, t) AS value
FROM (
    {{template "replicaSamples" .}}
)
WHERE NOT isNaN(v)
HAVING count() > 0
