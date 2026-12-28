-- Keeps the data points of the queried cluster; its attribute may be on the
-- resource or on the data point.
(
    {clusterAttribute:String} = ''
    OR ResourceAttributes[{clusterAttribute:String}] = {cluster:String}
    OR Attributes[{clusterAttribute:String}] = {cluster:String}
)
