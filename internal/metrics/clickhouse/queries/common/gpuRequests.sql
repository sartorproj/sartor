-- The GPU requests at any step, from kube-state-metrics.
{{define "gpuRequestMetrics"}}'kube_pod_container_resource_requests'{{end}}
{{define "gpuRequestFilter"}}{{template "gpuResource"}} AND {{template "clusterFilter" .}}{{end}}
{{define "gpuResource"}}match(Attributes['resource'], '^nvidia_com_(gpu|gpu_shared|mig_.+)$'){{end}}
SELECT
    map('namespace', namespace, 'pod', pod, 'container', container, 'resource', resource, 'node', node) AS labels,
    max(value) AS value
FROM (
    SELECT
        any(namespace) AS namespace,
        any(pod) AS pod,
        any(container) AS container,
        any(resource) AS resource,
        any(node) AS node,
        ts,
        argMax(v, t) AS value
    FROM (
        SELECT
            Attributes['namespace'] AS namespace,
            Attributes['pod'] AS pod,
            Attributes['container'] AS container,
            Attributes['resource'] AS resource,
            Attributes['node'] AS node,
            series,
            t,
            v,
            {{template "gridPoints"}} AS ts
        FROM (
            {{points "gpuRequestMetrics" "gpuRequestFilter"}}
        )
    )
    WHERE ts >= {start:UInt32} AND ts <= {end:UInt32}
    GROUP BY series, ts
    HAVING NOT isNaN(value)
)
GROUP BY namespace, pod, container, resource, node
