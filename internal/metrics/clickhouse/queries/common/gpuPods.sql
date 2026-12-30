-- The most GPUs that each pod used at the same time: busy, or with more than a
-- small share of their memory in use. And at how many steps several pods had the
-- same GPU.
SELECT
    if(
        subject.1 = 'used',
        map('gpu_stat', 'used', 'gpu_namespace', subject.2, 'gpu_pod', subject.3),
        map('gpu_stat', 'overlap', 'gpu_uuid', subject.2, 'GPU_I_ID', subject.3)
    ) AS labels,
    toFloat64(if(subject.1 = 'used', max(gpus), countIf(pods > 1))) AS value
FROM (
    SELECT
        subject,
        step,
        uniqExactIf(
            (uuid, instance),
            ifNull(step_activity >= {busyShare:Float64}, false)
            OR ifNull(step_used > {idleMemoryShare:Float64} * step_total, false)
        ) AS gpus,
        uniqExactIf((namespace, pod), step_measured) AS pods
    FROM (
        {{template "gpuActivity" .}}
    )
    ARRAY JOIN
        activity AS step_activity,
        memory_used AS step_used,
        memory_total AS step_total,
        measured AS step_measured,
        arrayEnumerate(measured) AS step
    ARRAY JOIN [('used', namespace, pod), ('overlap', uuid, instance)] AS subject
    GROUP BY subject, step
)
GROUP BY subject
HAVING value > 0
