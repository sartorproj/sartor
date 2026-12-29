-- CPU and memory samples of the workload's containers, from cAdvisor metrics
-- scraped by the prometheus receiver. Its labels are data point attributes.
-- The receiver stores a counter scraped without type information as a gauge.
{{define "usageMetrics"}}
    'container_cpu_usage_seconds_total', 'container_memory_working_set_bytes'
{{end}}
{{define "podFilter"}}
    Attributes['namespace'] = {namespace:String}
    AND match(Attributes['pod'], {podRegex:String})
    AND {{template "clusterFilter" .}}
{{end}}
{{define "containerFilter"}}
    Attributes['container'] NOT IN ('', 'POD')
    AND {{template "podFilter" .}}
{{end}}
SELECT
    Attributes['container'] AS container,
    Attributes['pod'] AS pod,
    series,
    if(name = 'container_cpu_usage_seconds_total', 'cpu_seconds', 'memory_bytes') AS metric,
    t,
    v
FROM (
    {{points "usageMetrics" "containerFilter"}}
)
