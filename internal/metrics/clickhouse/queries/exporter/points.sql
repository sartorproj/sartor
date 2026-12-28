-- Data points in the tables of the OpenTelemetry ClickHouse exporter: those of
-- the given metrics that match the filter and are at most lookback seconds
-- before a step of the grid. The first bit of Flags marks the end of a series,
-- for example a Prometheus stale marker; its value is not a sample, so v is NaN.
{{define "pointsWhere"}}
    MetricName IN ({{.Metrics}})
    AND TimeUnix > toDateTime({start:UInt32} - {lookback:UInt32})
    AND TimeUnix <= toDateTime({end:UInt32})
    AND ({step:UInt32} - toUnixTimestamp(TimeUnix) % {step:UInt32}) % {step:UInt32} < {lookback:UInt32}
    AND ({{.Filter}})
{{end}}
{{define "pointsColumns"}}
    MetricName AS name,
    ResourceAttributes,
    Attributes,
    cityHash64(ResourceAttributes, Attributes) AS series,
    toUnixTimestamp(TimeUnix) AS t,
    if(bitAnd(Flags, 1) = 1, nan, Value) AS v
{{end}}
SELECT {{template "pointsColumns" .}}
FROM {{.Database}}.{{.SumTable}}
WHERE AggregationTemporality = 2 AND {{template "pointsWhere" .}}
UNION ALL
SELECT {{template "pointsColumns" .}}
FROM {{.Database}}.{{.GaugeTable}}
WHERE {{template "pointsWhere" .}}
