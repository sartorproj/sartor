-- The GPU requests of containers and init containers at any step, from
-- kube-state-metrics. Those of init containers have no node.
{{define "gpuRequestMetrics"}}'kube_pod_container_resource_requests', 'kube_pod_init_container_resource_requests'{{end}}
{{define "gpuRequestFilter"}}{{template "gpuResource"}} AND {{template "clusterFilter" .}}{{end}}
{{define "gpuResource"}}match(Attributes['resource'], '^nvidia_com_(gpu|gpu_shared|mig_.+)$'){{end}}
SELECT
    map(
        'gpu_metric', metric, 'namespace', namespace, 'pod', pod, 'container', container, 'resource', resource, 'node', node
    ) AS labels,
    max(value) AS value
FROM (
    SELECT
        metric,
        any(namespace) AS namespace,
        any(pod) AS pod,
        any(container) AS container,
        any(resource) AS resource,
        any(node) AS node,
        ts,
        argMax(v, t) AS value
    FROM (
        SELECT
            name AS metric,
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
    GROUP BY metric, series, ts
    HAVING NOT isNaN(value)
)
GROUP BY metric, namespace, pod, container, resource, node
