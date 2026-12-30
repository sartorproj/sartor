-- How each pod used each GPU: a row for both, with the values at the steps from
-- start to end, NULL where there are none. The activity, from 0 to 1, is that of the
-- graphics engine, else the coarser GPU utilization, which MIG instances don't have.
-- The video engines only count when they are busy, because alone they don't tell that
-- a GPU is idle. The memory is in bytes. Its total is the sum of its parts when the
-- exporter doesn't report it.
{{define "gpuValues"}}arrayResize(maxForEachIf(values, {{.}}), intDiv({end:UInt32} - {start:UInt32}, {step:UInt32}) + 1){{end}}
SELECT
    namespace,
    pod,
    container,
    uuid,
    instance,
    measured,
    arrayMap(
        (engine, util, util_ratio, video, video_ratio) -> multiIf(
            ifNull(coalesce(video / 100, video_ratio) >= {busyShare:Float64}, false),
            greatest(coalesce(video / 100, video_ratio), coalesce(engine, util / 100, util_ratio, 0)),
            coalesce(engine, util / 100, util_ratio)
        ),
        engine, util, util_ratio, video, video_ratio
    ) AS activity,
    arrayMap((mib, bytes) -> coalesce(mib * 1048576, bytes), used, used_bytes) AS memory_used,
    arrayMap(
        (capacity, used, free, reserved) -> coalesce(
            capacity,
            if(
                (used IS NOT NULL) + (free IS NOT NULL) + (reserved IS NOT NULL) > 1,
                ifNull(used, 0) + ifNull(free, 0) + ifNull(reserved, 0),
                NULL
            )
        ),
        capacity,
        memory_used,
        arrayMap((mib, bytes) -> coalesce(mib * 1048576, bytes), free, free_bytes),
        arrayMap((mib, bytes) -> coalesce(mib * 1048576, bytes), reserved, reserved_bytes)
    ) AS memory_total
FROM (
    SELECT
        namespace,
        pod,
        container,
        uuid,
        instance,
        {{template "gpuValues" "metric IN ('DCGM_FI_PROF_GR_ENGINE_ACTIVE', 'DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO')"}} AS engine,
        {{template "gpuValues" "metric = 'DCGM_FI_DEV_GPU_UTIL' AND instance = ''"}} AS util,
        {{template "gpuValues" "metric = 'DCGM_FI_DEV_GPU_UTIL_RATIO' AND instance = ''"}} AS util_ratio,
        {{template "gpuValues" "metric IN ('DCGM_FI_DEV_ENC_UTIL', 'DCGM_FI_DEV_DEC_UTIL') AND instance = ''"}} AS video,
        {{template "gpuValues" "metric IN ('DCGM_FI_DEV_ENC_UTIL_RATIO', 'DCGM_FI_DEV_DEC_UTIL_RATIO') AND instance = ''"}} AS video_ratio,
        {{template "gpuValues" "metric = 'DCGM_FI_DEV_FB_USED'"}} AS used,
        {{template "gpuValues" "metric = 'DCGM_FI_DEV_FB_USED_BYTES'"}} AS used_bytes,
        {{template "gpuValues" "metric = 'DCGM_FI_DEV_FB_FREE'"}} AS free,
        {{template "gpuValues" "metric = 'DCGM_FI_DEV_FB_FREE_BYTES'"}} AS free_bytes,
        {{template "gpuValues" "metric = 'DCGM_FI_DEV_FB_RESERVED'"}} AS reserved,
        {{template "gpuValues" "metric = 'DCGM_FI_DEV_FB_RESERVED_BYTES'"}} AS reserved_bytes,
        {{template "gpuValues" "metric = 'DCGM_FI_DEV_FB_CAPACITY_BYTES'"}} AS capacity,
        arrayMap(
            x -> x IS NOT NULL,
            arrayResize(
                maxForEachIf(values, metric IN ({{template "gpuDeviceMetrics"}})),
                intDiv({end:UInt32} - {start:UInt32}, {step:UInt32}) + 1
            )
        ) AS measured
    FROM (
        {{template "gpuSamples" .}}
    )
    GROUP BY namespace, pod, container, uuid, instance
)
