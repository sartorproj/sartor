Nodes that can't be removed

| | |
|---|---|
| Savings | $300 per month once 2 nodes can be removed |
| Nodes | 4, of which 2 are held |
| Autoscalers | Karpenter 1.14.0 (3 nodes) |
| Prices | list prices as of 2026-12-31 |

The amounts are list prices of whole nodes. They can be about the same resources as the savings above, so don't add them up. Each node counts once in the total, but in the row of every blocker that holds it.

### What keeps them

| Object | Blocker | Autoscaler | Nodes | Saved per month | With all fixed | Why not more |
|---|---|---|---|---|---|---|
| shop/Deployment/app-0 | do-not-disrupt | Karpenter | 1 | $150 | $150 | - |
| shop/Deployment/app-1 | do-not-disrupt | Karpenter | 1 | $150 | $150 | - |

### Notes about nodes

- shop/Deployment/app-0: Pods of Deployment shop/app-0 have the annotation karpenter.sh/do-not-disrupt: "true", so Karpenter doesn't remove their nodes.
- shop/Deployment/app-0: Remove the annotation from the pods, or set it to how long they need after they start, such as 4h. The pods can be restarted on another node at any time.
- shop/Deployment/app-1: Pods of Deployment shop/app-1 have the annotation karpenter.sh/do-not-disrupt: "true", so Karpenter doesn't remove their nodes.
- shop/Deployment/app-1: Remove the annotation from the pods, or set it to how long they need after they start, such as 4h. The pods can be restarted on another node at any time.
