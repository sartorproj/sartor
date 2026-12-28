-- Keeps the data points of the queried clusters; namespaces are filtered by the
-- preset. An empty list selects all.
(
    empty({clusters:Array(String)})
    OR has({clusters:Array(String)}, {{template "clusterName" .}})
)
