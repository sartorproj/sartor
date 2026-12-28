-- Kind and name of a pod's workload, from the k8sattributes processor.
multiIf(
    ResourceAttributes['k8s.deployment.name'] != '', ('Deployment', ResourceAttributes['k8s.deployment.name']),
    ResourceAttributes['k8s.statefulset.name'] != '', ('StatefulSet', ResourceAttributes['k8s.statefulset.name']),
    ResourceAttributes['k8s.daemonset.name'] != '', ('DaemonSet', ResourceAttributes['k8s.daemonset.name']),
    ('', '')
)
