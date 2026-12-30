-- How each pod used each GPU: the steps with activity, the ones at which the GPU
-- was busy, the P99 activity, and the peak and total memory.
SELECT
    map(
        'gpu_namespace', namespace, 'gpu_pod', pod, 'gpu_container', container, 'gpu_uuid', uuid, 'GPU_I_ID', instance,
        'gpu_stat', stat.1
    ) AS labels,
    stat.2 AS value
FROM (
    SELECT
        namespace,
        pod,
        container,
        uuid,
        instance,
        arrayJoin([
            ('steps', toNullable(toFloat64(arrayCount(x -> x IS NOT NULL, activity)))),
            ('busy', toFloat64(arrayCount(x -> ifNull(x >= {busyShare:Float64}, false), activity))),
            ('p99', arrayReduce('quantileExactInclusive(0.99)', activity)),
            ('memory', arrayReduce('max', memory_used)),
            ('memoryTotal', arrayReduce('max', memory_total))
        ]) AS stat
    FROM (
        {{template "gpuActivity" .}}
    )
)
WHERE value IS NOT NULL
