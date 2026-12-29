-- The cluster of a data point; empty without a cluster attribute.
if(
    {clusterAttribute:String} = '',
    '',
    if(
        ResourceAttributes[{clusterAttribute:String}] != '',
        ResourceAttributes[{clusterAttribute:String}],
        Attributes[{clusterAttribute:String}]
    )
)
