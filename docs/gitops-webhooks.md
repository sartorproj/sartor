# Webhooks for Flux and Argo CD

Flux and Argo CD look for new commits at an interval. After you merge a pull or merge request of Sartor, it can take minutes until the cluster has the new values. With a webhook, the Git provider tells Flux or Argo CD about each push, and the change is applied at once.

Sartor takes no part in this. It never starts a sync, needs no permission for Flux or Argo CD, and `argocd.syncOnMerge` of the [Atelier](configuration.md#argocdconfig) has no effect. The webhook works for every push, not only for those of Sartor.

The Git provider must reach the webhook address over HTTPS. If the cluster can't be reached from there, keep the interval and make it shorter if needed.

## Flux

The [notification controller](https://fluxcd.io/flux/components/notification/receivers/) of Flux receives webhooks. You need a token, a `Receiver`, and an address.

1. Create a token in the namespace of the source:

```bash
TOKEN=$(openssl rand -hex 32)
kubectl -n flux-system create secret generic git-webhook-token --from-literal=token="$TOKEN"
```

2. Create a `Receiver` that names the `GitRepository` with the files Sartor changes. For GitHub:

```yaml
apiVersion: notification.toolkit.fluxcd.io/v1
kind: Receiver
metadata:
  name: git-push
  namespace: flux-system
spec:
  type: github
  events: ["ping", "push"]
  secretRef:
    name: git-webhook-token
  resources:
    - apiVersion: source.toolkit.fluxcd.io/v1
      kind: GitRepository
      name: flux-system
```

For GitLab, use these two values instead:

```yaml
  type: gitlab
  events: ["Push Hook"]
```

3. Make the Service `webhook-receiver` in `flux-system` (port 80) reachable for the Git provider, with an Ingress or a Gateway route for the path prefix `/hook/`.

4. Read the path of the receiver. The address of the webhook is the host of step 3 followed by this path:

```bash
kubectl -n flux-system get receiver git-push -o jsonpath='{.status.webhookPath}{"\n"}'
```

5. Add the webhook to the repository:

| | GitHub | GitLab |
|---|---|---|
| Where | Settings, Webhooks | Settings, Webhooks |
| Address | Payload URL | URL |
| Token | Secret | Secret token |
| Events | Just the push event | Push events, for the branch that Flux reads |
| Content type | `application/json` | |

What happens after a push:

- Flux fetches the `GitRepository`, and every `Kustomization` that uses it is applied. A changed `HelmRelease` is upgraded right after that.
- Values in a ConfigMap are only picked up at once when the ConfigMap has the label `reconcile.fluxcd.io/watch: Enabled`. Otherwise the release is upgraded at the next `spec.interval` of the `HelmRelease`.

To check it, merge a change and look at the revision:

```bash
flux get sources git
flux get kustomizations
```

If the revision stays the same, look at the deliveries of the webhook at the Git provider and at `kubectl -n flux-system logs deploy/notification-controller`. A delivery with a wrong token is answered with status 400.

## Argo CD

The API server of Argo CD [receives webhooks](https://argo-cd.readthedocs.io/en/stable/operator-manual/webhook/) at `/api/webhook`.

1. Add a webhook to the repository with the address `https://<argocd-host>/api/webhook`, a secret of your choice, and push events only. On GitHub, set the content type to `application/json`; the default one doesn't work.

2. Give Argo CD the same secret, with the key for your provider:

```bash
# GitHub
kubectl -n argocd patch secret argocd-secret --type merge \
  -p '{"stringData": {"webhook.github.secret": "<secret>"}}'

# GitLab
kubectl -n argocd patch secret argocd-secret --type merge \
  -p '{"stringData": {"webhook.gitlab.secret": "<secret>"}}'
```

A push then refreshes the Applications that use the repository. Argo CD only applies the change by itself when the Application has [automated sync](https://argo-cd.readthedocs.io/en/stable/user-guide/auto_sync/). Otherwise it shows the Application as `OutOfSync` until someone syncs it.

ApplicationSets with a Git generator need [their own webhook](https://argo-cd.readthedocs.io/en/stable/operator-manual/applicationset/Generators-Git/#webhook-configuration). Changed values don't need it, only new or removed Applications do.
