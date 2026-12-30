-- What the DCGM exporter reports for each GPU or MIG instance, and the pod that
-- holds it: a row for each series, with its values at the steps from start to end,
-- NULL where it has none. A row for each step would hold the labels thousands of
-- times in memory, and so would every thread hold the whole period if the steps
-- weren't collected in parts of 288, a day. A scrape that doesn't honor the exporter's labels renames them to
-- exported_*, and versions before 2.0 had *_name. named tells that the pod is in
-- such a label, and can't be the exporter's own.
{{define "gpuDeviceMetrics"}}
    'DCGM_FI_PROF_GR_ENGINE_ACTIVE', 'DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO',
    'DCGM_FI_DEV_GPU_UTIL', 'DCGM_FI_DEV_GPU_UTIL_RATIO',
    'DCGM_FI_DEV_FB_USED', 'DCGM_FI_DEV_FB_USED_BYTES'
{{end}}
{{define "gpuMetrics"}}
    {{template "gpuDeviceMetrics"}},
    'DCGM_FI_DEV_ENC_UTIL', 'DCGM_FI_DEV_ENC_UTIL_RATIO', 'DCGM_FI_DEV_DEC_UTIL', 'DCGM_FI_DEV_DEC_UTIL_RATIO',
    'DCGM_FI_DEV_FB_FREE', 'DCGM_FI_DEV_FB_FREE_BYTES', 'DCGM_FI_DEV_FB_RESERVED', 'DCGM_FI_DEV_FB_RESERVED_BYTES',
    'DCGM_FI_DEV_FB_CAPACITY_BYTES'
{{end}}
SELECT
    any(namespace) AS namespace,
    any(pod) AS pod,
    any(container) AS container,
    any(uuid) AS uuid,
    any(instance) AS instance,
    any(profile) AS profile,
    any(model) AS model,
    any(host) AS host,
    any(vgpu) AS vgpu,
    any(named) AS named,
    metric,
    groupArray(part) AS parts,
    groupArray(part_values) AS values_of_parts,
    arrayResize(
        arrayFlatten(arrayMap(
            i -> arrayResize(values_of_parts[indexOf(parts, i)], 288),
            range(toUInt32(intDiv(intDiv({end:UInt32} - {start:UInt32}, {step:UInt32}), 288) + 1))
        )),
        intDiv({end:UInt32} - {start:UInt32}, {step:UInt32}) + 1
    ) AS values
FROM (
    SELECT
        any(namespace) AS namespace,
        any(pod) AS pod,
        any(container) AS container,
        any(uuid) AS uuid,
        any(instance) AS instance,
        any(profile) AS profile,
        any(model) AS model,
        any(host) AS host,
        any(vgpu) AS vgpu,
        any(named) AS named,
        series,
        metric,
        toUInt32(intDiv(ts - {start:UInt32}, {step:UInt32} * 288)) AS part,
        arrayMap(
            x -> if(isNaN(x), NULL, x),
            argMaxOrNullResample(0, 288, 1)(v, t, toUInt32(intDiv(ts - {start:UInt32}, {step:UInt32}) % 288))
        ) AS part_values
    FROM (
        SELECT
            arrayFirst(l -> l != '', [Attributes['exported_namespace'], Attributes['pod_namespace'], Attributes['namespace']]) AS namespace,
            arrayFirst(l -> l != '', [Attributes['exported_pod'], Attributes['pod_name'], Attributes['pod']]) AS pod,
            arrayFirst(l -> l != '', [Attributes['exported_container'], Attributes['container_name'], Attributes['container']]) AS container,
            arrayFirst(l -> l != '', [Attributes['UUID'], Attributes['uuid']]) AS uuid,
            Attributes['GPU_I_ID'] AS instance,
            Attributes['GPU_I_PROFILE'] AS profile,
            Attributes['modelName'] AS model,
            arrayFirst(l -> l != '', [Attributes['Hostname'], Attributes['hostname']]) AS host,
            Attributes['vgpu'] AS vgpu,
            concat(Attributes['exported_pod'], Attributes['pod_name']) AS named,
            series,
            name AS metric,
            t,
            v,
            {{template "gridPoints"}} AS ts
        FROM (
            {{points "gpuMetrics" "clusterFilter"}}
        )
    )
    GROUP BY series, metric, part
)
GROUP BY series, metric
