-- CPU usage of all pods together at each step, of one container or of all.
SELECT ts, sum(usage.cpu) AS cpu
FROM (
    {{template "podUsage" .}}
) AS usage
WHERE usage.cpu IS NOT NULL AND ({container:String} = '' OR container = {container:String})
GROUP BY ts
ORDER BY ts
