-- Whether a container belongs to the queried workloads. owner is the kind and
-- name of the pod's workload, if a sample tells; otherwise the pod's name does,
-- which can fit one workload of each kind. Kinds of custom resources are named by
-- how their pods are named. A workload in the table workloads has
-- one row per container, or a single row with an empty one for all of them.
(
    {allWorkloads:Bool}
    OR arrayExists(
        o -> (cluster, namespace, o.1, o.2, container) IN workloads
            OR (cluster, namespace, o.1, o.2, '') IN workloads,
        if(
            owner.1 != '',
            [owner],
            [
                ('Deployment', extract(pod, '^(.+)-[bcdfghjklmnpqrstvwxz2456789]{1,10}-[bcdfghjklmnpqrstvwxz2456789]{5}$')),
                ('StatefulSet', extract(pod, '^(.+)-(0|[1-9][0-9]{0,3})$')),
                ('DaemonSet', extract(pod, '^(.+)-[bcdfghjklmnpqrstvwxz2456789]{5}$')),
                ('by ReplicaSet', extract(pod, '^(.+)-[bcdfghjklmnpqrstvwxz2456789]{1,10}-[bcdfghjklmnpqrstvwxz2456789]{5}$')),
                ('by itself', extract(pod, '^(.+)-(0|[1-9][0-9]{0,3})$')),
                ('Job', extract(pod, '^(.+)-[bcdfghjklmnpqrstvwxz2456789]{5}$')),
                ('CronJob', extract(pod, '^(.+)-[0-9]{8,10}-[bcdfghjklmnpqrstvwxz2456789]{5}$')),
                ('by Job', extract(pod, '^(.+)-[bcdfghjklmnpqrstvwxz2456789]{5}-[bcdfghjklmnpqrstvwxz2456789]{5}$'))
            ]
        )
    )
)
