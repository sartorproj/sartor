# Intent Profiles

An intent says how much headroom a workload gets above its usage. There are three samples of a FitProfile for them in [`config/samples`](../config/samples):

| Intent | For | Sample | Headroom for requests / limits | Largest change at once |
|--------|-----|--------|--------------------------------|------------------------|
| Eco | Workloads that may be interrupted, where saving counts most | `fitprofile-percentile-eco.yaml` | 10% / 20% | 100% |
| Balanced | Most production workloads | `fitprofile-percentile-balanced.yaml` | 20% / 30% | 50% |
| Critical | Services that must not run short | `fitprofile-percentile-critical.yaml` | 40% / 50% | 30% |

The critical sample also never goes below `100m` of CPU and `128Mi` of memory.

To use one, apply it and name it in the Tailoring:

```bash
kubectl apply -f https://raw.githubusercontent.com/sartorproj/sartor/main/config/samples/fitprofile-percentile-balanced.yaml
```

```yaml
spec:
  fitProfileRef:
    name: percentile-balanced
    namespace: default
```

All three use the [percentile strategy](recommendation-strategies.md#1-percentile-strategy-default). Change the numbers in your own copy, or use another strategy. With a server and agents, a [policy](policies.md) does the same for many workloads, with the presets `savings`, `balanced` and `conservative`.
