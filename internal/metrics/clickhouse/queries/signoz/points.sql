-- Data points in the tables of SigNoz's collector: those of the given metrics
-- that match the filter and are at most lookback seconds before a step of the
-- grid. A series has a row with its attributes for every hour it has samples in.
-- The first bit of flags marks the end of a series, so v is NaN.
{{define "selectedSeries"}}
    SELECT
        metric_name AS MetricName,
        fingerprint,
        resource_attrs AS ResourceAttributes,
        attrs AS Attributes
    FROM {{.Database}}.{{.TimeSeriesTable}}
    WHERE metric_name IN ({{.Metrics}})
        AND temporality IN ('Cumulative', 'Unspecified')
        AND unix_milli >= intDiv({start:UInt32} - {lookback:UInt32}, 3600) * 3600000
        AND unix_milli <= toInt64({end:UInt32}) * 1000
        AND ({{.Filter}})
    LIMIT 1 BY fingerprint
{{end}}
SELECT
    MetricName AS name,
    ResourceAttributes,
    Attributes,
    fingerprint AS series,
    t,
    v
FROM (
    SELECT
        fingerprint,
        toUInt32(intDiv(unix_milli, 1000)) AS t,
        if(bitAnd(flags, 1) = 1, nan, value) AS v
    FROM {{.Database}}.{{.SamplesTable}}
    WHERE metric_name IN ({{.Metrics}})
        AND temporality IN ('Cumulative', 'Unspecified')
        AND unix_milli >= (toInt64({start:UInt32}) - {lookback:UInt32} + 1) * 1000
        AND unix_milli < (toInt64({end:UInt32}) + 1) * 1000
        AND ({step:UInt32} - intDiv(unix_milli, 1000) % {step:UInt32}) % {step:UInt32} < {lookback:UInt32}
        AND fingerprint GLOBAL IN (SELECT fingerprint FROM ({{template "selectedSeries" .}}))
) AS samples
GLOBAL INNER JOIN ({{template "selectedSeries" .}}) AS selected USING (fingerprint)
