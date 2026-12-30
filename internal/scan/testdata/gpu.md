## GPUs

| | |
|---|---|
| Savings | $38,714 per month once 1 node is removed and 1 node is replaced by a smaller type |
| Efficiency gain | 2,920 GPU hours a month become free on nodes that stay. This doesn't lower the bill. |
| Low confidence | 1,460 GPU hours a month more, not counted above |

The amounts are list or configured prices of whole nodes, with their CPU and memory, so don't add them to the net savings above. Before you remove a node, check the minimum size of its pool, PodDisruptionBudgets, local storage, node selectors and volume zones: Sartor can't see them.

### GPU workloads

| Workload | Pods | GPUs per pod | GPU | Busy | Recommendation | Confidence | Saved per month | Freed GPU hours |
|---|---|---|---|---|---|---|---|---|
| ml/Deployment/notebook | 1 | 8 | A100 80 GB | 0% | idle, remove the GPU | high | $20,036 | - |
| ml/Deployment/server | 1 | 1 | A100 80 GB | 30% | smaller GPU, L40S | medium | $18,678 | - |
| ml/Deployment/training | 1 | 8 | A100 80 GB | 70% | 4 per pod | medium | - | 2,920 |
| ml/Deployment/new-model | 1 | 2 | A100 80 GB | unknown | not measured | - | - | - |

### GPU workloads with low confidence, not in the savings

| Workload | Pods | GPUs per pod | GPU | Busy | Recommendation | Confidence | Saved per month | Freed GPU hours |
|---|---|---|---|---|---|---|---|---|
| ml/Deployment/batch-server | 1 | 2 | A100 80 GB | less than 1% | idle, remove the GPU | low | - | 1,460 |

### GPU nodes whose workloads need less

| Node | Pool | GPUs | Machine | Result | Saved per month |
|---|---|---|---|---|---|
| gpu-1 | gpu | 8 x A100 80 GB | p4de.24xlarge | freed | $20,036 |
| gpu-2 | shared | 8 x A100 80 GB | p4de.24xlarge | replace by 1 x g6e.xlarge | $18,678 |
| gpu-3 | shared | 8 x A100 80 GB | p4de.24xlarge | stays | - |

### Notes about GPUs

- ml/Deployment/notebook: Its GPUs are busy 0% of the time. Remove the GPU request, or stop it.
- ml/Deployment/notebook: A GPU that is kept ready on purpose looks the same as one that is not needed.
- ml/Deployment/server: Its memory and activity fit on a smaller GPU: L40S.
- ml/Deployment/server: Test it first: requests take longer on a slower GPU, which metrics can't predict.
- ml/Deployment/training: A pod never uses more than 4 of its 8 GPUs at the same time. Request 4.
- ml/Deployment/batch-server: Its GPUs are busy less than 1% of the time. Remove the GPU request, or stop it.
- ml/Deployment/batch-server: Confidence is low (45 of 100). The GPUs were busy 60% of the time in the longer window, and 0.5% in the analysis window.
- ml/Deployment/batch-server: A GPU that is kept ready on purpose looks the same as one that is not needed.
- ml/Deployment/new-model: It hasn't run long enough to judge its use.
- node gpu-1: This leaves no GPU node in node pool gpu; check the minimum size of the pool.
- node gpu-3: Other pods still need a GPU there, and no cheaper machine was found for them.
