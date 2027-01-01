# Getting Started with Sartor

This guide will help you get Sartor up and running in your Kubernetes cluster.

## Prerequisites

Before installing Sartor, ensure you have:

- **Kubernetes Cluster**. The chart is tested with 1.29 and 1.37
- **Prometheus** with container metrics exposed
- **GitHub or GitLab repository** access (only needed for Git write-back)
- **kubectl** configured to access your cluster

## Installation

To see what Sartor would save before you install it, run the read-only [`sartor scan`](scan.md) with your kubeconfig.

### With a coding agent

The skill [`sartor-setup`](../skills/sartor-setup/SKILL.md) lets your coding agent install Sartor with you, and connect it to chat, alerts and Git. It looks at your cluster first, and asks before each step that changes something. Tokens never go through the chat: you store them yourself, with a script that asks for them in your terminal.

It has the open [format for agent skills](https://agentskills.io), which many agents read. Add it to yours with the [skills CLI](https://github.com/vercel-labs/skills), and then say "Set up Sartor" to your agent:

```bash
npx skills add sartorproj/sartor --skill sartor-setup -g
```

It needs Node.js 22.20 or later and Git, asks which agents you use if it can't tell, and installs the skill for all your projects. At the end it may offer a skill of its own, which Sartor doesn't need. It sends anonymous usage data, unless you set `DISABLE_TELEMETRY=1`. Without a terminal it can't ask, and stops without installing anything. An agent therefore adds its name and `-y`, such as `-a claude-code -y`. With `-y` alone it installs for every agent it knows.

**Without Node.js and Git,** this only needs `curl` and `tar`. It runs [a short script](../skills/install.sh), which you can read first:

```bash
curl -fsSL https://raw.githubusercontent.com/sartorproj/sartor/main/skills/install.sh | sh
```

Download it first if you want an error when the download fails, and to read it before it runs:

```bash
curl -fsSLo install.sh https://raw.githubusercontent.com/sartorproj/sartor/main/skills/install.sh && sh install.sh
```

It puts the skill into `~/.agents/skills`, which many agents read. Claude Code reads another directory. Add yours at the end:

```bash
curl -fsSL https://raw.githubusercontent.com/sartorproj/sartor/main/skills/install.sh | sh -s -- ~/.claude/skills
```

If your agent has no skills, ask it to read `SKILL.md` in the new directory `sartor-setup` and follow it.

**To update the skill,** use the way you installed it. Both replace the whole directory, so files that the new version doesn't have are gone. **The skills CLI also deletes your own changes and files in it,** without a backup, as soon as there is a new version. The script keeps a changed folder beside your skills directory and prints where:

| Installed with | Update |
|----------------|--------|
| The skills CLI | `npx skills update sartor-setup -g` |
| The script | Run the same command again |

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
    url: http://prometheus.monitoring.svc.cluster.local.:9090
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

A Tailoring names a [FitProfile](intent-profiles.md), which sets how much headroom the workload gets. Create one first:

```bash
kubectl apply -f https://raw.githubusercontent.com/sartorproj/sartor/main/config/samples/fitprofile-percentile-balanced.yaml
```

Then describe the workload in `tailoring.yaml`:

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
    namespace: default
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

Check that Sartor is working. The first analysis of a new Tailoring follows within 10 minutes:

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

- Choose how much headroom workloads get, with [intent profiles](intent-profiles.md)
- Choose the [write-back type](configuration.md#writebackconfig) for your files
- Let [Flux or Argo CD pick up merges at once](gitops-webhooks.md)
- Explore the [API](api-v2.md)

## Troubleshooting

The conditions in the status of the Atelier and of each Tailoring say what is wrong, such as metrics or a Git provider that can't be reached:

```bash
kubectl describe atelier default
kubectl describe tailoring my-app -n production
```

The [configuration reference](configuration.md#status-fields) explains them. If that doesn't help, open an [issue](https://github.com/sartorproj/sartor/issues).
