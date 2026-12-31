# Getting Started with Sartor

This guide will help you get Sartor up and running in your Kubernetes cluster.

## Prerequisites

Before installing Sartor, ensure you have:

- **Kubernetes Cluster** (v1.11.3 or later)
- **Prometheus** with container metrics exposed
- **GitHub or GitLab repository** access (only needed for Git write-back)
- **kubectl** configured to access your cluster

## Installation

To see what Sartor would save before you install it, run the read-only [`sartor scan`](scan.md) with your kubeconfig.

### With a coding agent

The skill [`sartor-setup`](../skills/sartor-setup/SKILL.md) lets your coding agent install Sartor with you, and connect it to chat, alerts and Git. It looks at your cluster first, and asks before each step that changes something. Tokens never go through the chat: you store them yourself, with a script that asks for them in your terminal.

It has the open [format for agent skills](https://agentskills.io), which many agents read. Copy it to where yours looks for skills, and say "Set up Sartor":

```bash
git clone --depth 1 https://github.com/sartorproj/sartor.git
mkdir -p ~/.agents/skills
cp -r sartor/skills/sartor-setup ~/.agents/skills/
```

Many agents read `~/.agents/skills`, and Claude Code reads `~/.claude/skills`. If yours has no skills, ask it to read `SKILL.md` in the copied directory and follow it.

The agent works with the rights of your kubeconfig. Its rules are instructions, and nothing enforces them, so read each command before you agree. For more safety, start with a kubeconfig that can only read.

### Option 1: Helm (Recommended)

The chart is an OCI artifact, so there is no repository to add. It needs Helm 3.8 or later:

```bash
helm install sartor oci://ghcr.io/sartorproj/charts/sartor \
  --namespace sartor-system --create-namespace --wait
```

Add `--version` for a certain version of the chart. `--wait` is needed on the first install when the chart also creates the Atelier (`atelier.create`): Helm then waits until the API server knows the new CRDs.

To open pull requests, add `--set controller.gitWriteback.enabled=true`. To install the API server and the UI too, add `--set server.enabled=true --set ui.enabled=true`. The [chart's README](https://github.com/sartorproj/sartorproj-helm#readme) lists all values and describes upgrades.

### Option 2: From source

In a checkout of this repository, with a published image:

```bash
make install
make deploy IMG=ghcr.io/sartorproj/sartor:<version>
```

This installs into the namespace `sartorproj-system`. Use it instead of `sartor-system` below, also in the Atelier: the controller only reads Secrets from its own namespace.

Release tags (`v*`) publish multi-arch (`linux/amd64`, `linux/arm64`) distroless images that run as UID/GID `65532`:

| Image | Dockerfile | Entrypoint |
|-------|------------|------------|
| `ghcr.io/sartorproj/sartor` | `Dockerfile` | `/manager` (`/controller` is a symlink) |
| `ghcr.io/sartorproj/sartor-server` | `Dockerfile.server` | `/server` |
| `ghcr.io/sartorproj/sartor-agent` | `Dockerfile.agent` | `/agent` |

Tags are the version without the leading `v` (e.g. `0.1.0`), `major.minor`, the raw git tag (e.g. `v0.1.0`) and `latest` for non-pre-releases.
To build your own: `make docker-build docker-push IMG=<registry>/sartor:<tag>` (or `docker-buildx` for multi-arch). The other images have their own variables: `make docker-buildx-server SERVER_IMG=<registry>/sartor-server:<tag>` and `make docker-buildx-agent AGENT_IMG=<registry>/sartor-agent:<tag>`.

## Configuration

### Step 1: Create Git Provider Secret

```bash
kubectl create secret generic github-token \
  --from-literal=token=YOUR_GITHUB_TOKEN \
  -n sartor-system
```

For GitLab, use a token with the scope `api` and set `type: gitlab` in the Atelier below; see [GitLab](configuration.md#gitlab) for the role it needs, self-hosted instances and private certificates.

### Step 2: Create Atelier

```yaml
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Atelier
metadata:
  name: default
spec:
  prometheus:
    url: http://prometheus.monitoring.svc.cluster.local:9090
  gitProvider:
    type: github
    secretRef:
      name: github-token
      namespace: sartor-system
  prSettings:
    cooldownPeriod: 168h  # 7 days
    minChangePercent: 20
  safetyRails:
    minCPU: "10m"
    minMemory: "64Mi"
```

Apply it:

```bash
kubectl apply -f atelier.yaml
```

### Step 3: Create Your First Tailoring

```yaml
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Tailoring
metadata:
  name: my-app
  namespace: production
spec:
  target:
    kind: Deployment
    name: my-app
  fitProfileRef:
    name: percentile-balanced
    namespace: default  # config/samples/fitprofile-percentile-balanced.yaml
  writeBack:
    type: raw
    repository: "myorg/manifests"
    path: "apps/my-app/deployment.yaml"
    branch: "main"
  analysisWindow: 168h  # 7 days
```

Apply it:

```bash
kubectl apply -f tailoring.yaml
```

Pull requests (merge requests on GitLab) are only opened when the controller runs with `--enable-git-writeback` (chart value `controller.gitWriteback.enabled`). Without it, recommendations are only written to the Tailoring status.

## Verification

Check that Sartor is working:

```bash
# Check controller is running
kubectl get pods -n sartor-system

# Check Atelier status
kubectl get atelier default -o yaml

# Check Tailoring status
kubectl get tailoring my-app -n production -o yaml

# Check the pull request: prState, prUrl, mergedAt and the PRMerged condition
kubectl get tailoring my-app -n production -o jsonpath='{.status.prState} {.status.prUrl}{"\n"}'
```

## Next Steps

- Learn about [Intent Profiles](intent-profiles.md)
- Choose the [write-back type](configuration.md#writebackconfig) for your files
- Let [Flux or Argo CD pick up merges at once](gitops-webhooks.md)
- Explore the [API Reference](api-reference.md)

## Troubleshooting

See the [Troubleshooting Guide](troubleshooting.md) for common issues.
