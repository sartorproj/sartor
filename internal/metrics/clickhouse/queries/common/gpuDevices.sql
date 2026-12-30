-- The first and last step with a sample of each GPU and metric.
SELECT
    map(
        'gpu_namespace', namespace, 'gpu_pod', pod, 'gpu_container', container, 'gpu_uuid', uuid, 'GPU_I_ID', instance,
        'GPU_I_PROFILE', profile, 'modelName', model, 'gpu_host', host, 'vgpu', vgpu, 'gpu_named', named,
        'gpu_metric', metric, 'gpu_stat', stat.1
    ) AS labels,
    toFloat64({start:UInt32} + (stat.2 - 1) * {step:UInt32}) AS value
FROM (
    SELECT
        namespace,
        pod,
        container,
        uuid,
        instance,
        profile,
        model,
        host,
        vgpu,
        named,
        metric,
        arrayJoin([
            ('first', min(arrayFirstIndex(x -> x IS NOT NULL, values))),
            ('last', max(arrayLastIndex(x -> x IS NOT NULL, values)))
        ]) AS stat
    FROM (
        {{template "gpuSamples" .}}
    )
    WHERE metric IN ({{template "gpuDeviceMetrics"}}) AND arrayExists(x -> x IS NOT NULL, values)
    GROUP BY namespace, pod, container, uuid, instance, profile, model, host, vgpu, named, metric
)
