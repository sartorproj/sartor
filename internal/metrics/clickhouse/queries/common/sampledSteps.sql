-- The steps with samples of a container in the lookback before them. It tells the
-- gaps of usageSeries, which only looks at the last minutes of a step, from missed
-- scrapes.
SELECT DISTINCT {{template "gridPoints"}} AS ts
FROM (
    {{template "usageSamples" .}}
)
WHERE container = {container:String}
    AND (metric = 'memory_bytes') = ({resource:String} = 'memory')
    AND NOT isNaN(v)
    AND ts >= {start:UInt32} AND ts <= {end:UInt32}
