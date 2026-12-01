# Sartor

<div align="center">

[![CI](https://github.com/sartorproj/sartor/workflows/CI/badge.svg)](https://github.com/sartorproj/sartor/actions/workflows/ci.yml)
[![Release](https://github.com/sartorproj/sartor/workflows/Release/badge.svg)](https://github.com/sartorproj/sartor/actions/workflows/release.yml)
[![Security](https://github.com/sartorproj/sartor/workflows/Security/badge.svg)](https://github.com/sartorproj/sartor/actions/workflows/security.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/sartorproj/sartor)](https://goreportcard.com/report/github.com/sartorproj/sartor)
[![codecov](https://codecov.io/gh/sartorproj/sartor/branch/main/graph/badge.svg)](https://codecov.io/gh/sartorproj/sartor)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](https://opensource.org/licenses/Apache-2.0)
[![Go Version](https://img.shields.io/badge/Go-%3E%3D1.24-blue)](https://golang.org/)
[![Kubernetes](https://img.shields.io/badge/Kubernetes-%3E%3D1.11-blue)](https://kubernetes.io/)

![Sartor Logo](docs/images/logo.png)

**Intelligent Kubernetes Resource Optimization with GitOps**

</div>

## Overview

**Sartor** is a Kubernetes controller that automatically optimizes resource requests and limits for your workloads. It observes real usage patterns, calculates intelligent recommendations, and creates GitOps pull requests to apply changes safely.

### Key Features

- 🎯 **Intent-Based Optimization**: Choose from Eco, Balanced, or Critical profiles
- 📊 **Flexible Recommendation Strategies**: Plugin-based system supporting percentile, DSP-based and ARIMA-based prediction
- 🔬 **DSP-Based Prediction**: Advanced time series forecasting using FFT and autocorrelation (inspired by [Crane](https://gocrane.io))
- 📉 **ARIMA Forecasting**: Seasonal ARIMA models size workloads for the upper prediction bound of their usage forecast
- 📈 **Peak Detection**: Advanced algorithms for detecting anomalous peaks in resource usage
- 🧹 **Data Preprocessing**: Automatic imputation, outlier removal, and normalization
- 🔄 **GitOps Integration**: Creates PRs for raw YAML, Helm, and Kustomize
- 🚨 **OOM Protection** (opt-in): Raises memory limits after OOMKilled events for workloads with an active Tailoring
- 🛡️ **Safety Rails**: Configurable min/max limits to prevent over-optimization
- ⏸️ **Dry-Run Mode**: Preview recommendations without creating PRs
- 📈 **Cost-Aware**: OpenCost integration for cost-based prioritization (coming soon)

## Quick Start

### Prerequisites

- Kubernetes cluster (v1.11.3+)
- Prometheus or VictoriaMetrics with cAdvisor container metrics (kube-state-metrics recommended)
- GitHub repository access (only needed for Git write-back)
- kubectl configured to access your cluster

### Installation

#### Using Helm (Recommended)

```bash
helm repo add sartor https://sartorproj.github.io/sartor
helm install sartor sartor/sartor --namespace sartor-system --create-namespace
```

#### Using kubectl

```bash
kubectl apply -f https://github.com/sartorproj/sartor/releases/latest/download/install.yaml
```

### Basic Configuration

1. **Create an Atelier (global configuration):**

```yaml
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Atelier
metadata:
  name: default
spec:
  prometheus:
    url: http://prometheus:9090
  gitProvider:
    type: github
    secretRef:
      name: github-token
      namespace: sartor-system
  prSettings:
    cooldownPeriod: 168h  # 7 days
    minChangePercent: 20
```

2. **Create a Tailoring (per-workload configuration):**

```yaml
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Tailoring
metadata:
  name: payment-service
  namespace: production
spec:
  target:
    kind: Deployment
    name: payment-service
  fitProfileRef:
    name: percentile-balanced
    namespace: default  # config/samples/fitprofile-percentile-balanced.yaml
  writeBack:
    type: raw
    repository: "org/manifests"
    path: "apps/payment-service/deployment.yaml"
    branch: "main"
```

3. **Start the controller with `--enable-git-writeback` and watch Sartor create optimization PRs.**

## Documentation

- [Getting Started Guide](docs/getting-started.md)
- [Configuration Reference](docs/configuration.md)
- [Recommendation Strategies](docs/recommendation-strategies.md) - Percentile, DSP and ARIMA strategies
- [Intent Profiles Explained](docs/intent-profiles.md)
- [GitOps Integration](docs/gitops-integration.md)
- [ArgoCD Setup](docs/argocd-setup.md)
- [Troubleshooting](docs/troubleshooting.md)
- [API Reference](docs/api-reference.md)

## Architecture

Sartor consists of two main components:

1. **Controller**: Kubernetes controller that reconciles `Atelier`, `Tailoring`, and `FitProfile` resources
2. **Server**: REST API and MCP server for UI and AI agent integration

```mermaid
flowchart TB
    subgraph Kubernetes["☸️ Kubernetes Cluster"]
        subgraph CRDs["Custom Resources"]
            Atelier["🎨 Atelier<br/><i>Global Config</i>"]
            FitProfile["📐 FitProfile<br/><i>Strategy Config</i>"]
            Tailoring["✂️ Tailoring<br/><i>Workload Config</i>"]
        end

        subgraph Workloads["Target Workloads"]
            Deploy["Deployment"]
            STS["StatefulSet"]
            DS["DaemonSet"]
        end

        subgraph Sartor["Sartor Components"]
            Controller["🎛️ Controller<br/><i>Reconciliation Loop</i>"]
            Server["🖥️ Server<br/><i>REST API + MCP</i>"]
        end
    end

    subgraph External["External Services"]
        Prometheus["📊 Prometheus<br/><i>Metrics</i>"]
        OpenCost["💰 OpenCost<br/><i>Cost Data</i>"]

        subgraph Git["Git Providers"]
            GitHub["GitHub"]
            GitLab["GitLab"]
            Bitbucket["Bitbucket"]
        end

        ArgoCD["🔄 ArgoCD<br/><i>GitOps Sync</i>"]
    end

    subgraph Clients["Clients"]
        UI["🌐 Web UI"]
        AI["🤖 AI Agents<br/><i>MCP Protocol</i>"]
    end

    %% Data Flow
    Prometheus -->|"CPU/Memory<br/>Metrics"| Controller
    OpenCost -->|"Cost<br/>Analytics"| Controller
    Controller -->|"Watch"| Workloads
    Controller -->|"Reconcile"| CRDs

    %% GitOps Flow
    Controller -->|"Create PR"| Git
    Git -->|"Merge"| ArgoCD
    ArgoCD -->|"Sync"| Workloads

    %% API Flow
    Server -->|"Query"| Controller
    UI --> Server
    AI --> Server

    %% Styling
    style Sartor fill:#e1f5fe
    style CRDs fill:#fff3e0
    style Git fill:#f3e5f5
```

### Data Flow

1. **Metrics Collection**: Controller queries Prometheus for CPU/memory usage patterns
2. **Analysis**: Recommendation engine calculates optimal resources using configured strategy
3. **PR Creation**: Changes are proposed via Git pull requests (Raw YAML, Helm, or Kustomize)
4. **GitOps Sync**: After PR merge, ArgoCD automatically syncs changes to the cluster
5. **OOM Protection** (opt-in, `--enable-oom-patching`): Controller watches for OOMKilled pods and raises the memory limit of workloads that have a non-paused Tailoring

### Controller Behaviour

| Flag | Default | Description |
|------|---------|-------------|
| `--analysis-interval` | `6h` | How often each Tailoring is re-analyzed. Neither status nor spec updates trigger an analysis; spec changes are picked up by the next scheduled one. Analyses are spread: first analyses (new Tailorings, or overdue ones after a controller start) over up to 10 minutes, later ones by up to a tenth of the interval. Failed analyses are retried after 5m, doubling up to the interval. |
| `--enable-git-writeback` | `false` | Opens and updates GitHub pull requests with recommendations. When off, Sartor never reads Git credentials or calls GitHub and only writes recommendations to Tailoring status. Paused Tailorings never touch Git. |
| `--workload-source` | `kubernetes` | Where workload requests/limits, ResourceQuotas and autoscalers are read from: `kubernetes` (the API of the cluster the controller runs in) or `metrics` (kube-state-metrics series in the metrics backend). See *Metrics-only mode* below. |
| `--enable-oom-patching` | `false` | Registers the OOM controller. When off, Sartor does not watch Pods and never patches workloads. When on, it patches only workloads targeted by a non-paused Tailoring, skips excluded containers, and handles each OOM once per cooldown. |

**Metrics-only mode** (`--workload-source=metrics`): the controller never reads workloads from the Kubernetes API, so one controller can serve workloads in clusters it has no API access to. Current requests and limits come from the workload's Pending and Running pods (`kube_pod_container_resource_requests`/`_limits`), so they include admission-time changes such as injected sidecars; containers that are not in the Git file are skipped, and Helm write-back needs a single container (exclude the others with `spec.excludeContainers`). When pods disagree (for example during a rollout), nothing is written until the next analysis. OOM kills (`kube_pod_container_status_last_terminated_reason`) are shown in status and keep memory from being lowered. HPAs are detected from `kube_horizontalpodautoscaler_*`, KEDA ownership from the `scaledobject.keda.sh/name` HPA label (needs `--metric-labels-allowlist=horizontalpodautoscalers=[scaledobject.keda.sh/name]` on kube-state-metrics) and VPAs from `kube_verticalpodautoscaler_*` (not exported by kube-state-metrics v2.9+ without custom-resource-state configuration). `--enable-oom-patching` cannot be used in this mode. Set `spec.prometheus.clusterLabel` on the Atelier and `spec.target.cluster` on each Tailoring when the backend holds several clusters.

**Autoscalers**: with raw write-back, a VerticalPodAutoscaler or KEDA ScaledObject for the workload in the same file is kept consistent: VPA `minAllowed`/`maxAllowed` are widened to contain the new requests (not for `updateMode: Off`), and cpu/memory `Utilization` triggers are rescaled so the workload scales at the same absolute usage (`AverageValue` and other trigger types are left unchanged). An HPA with a cpu/memory `Utilization` target is not edited; the `ScalingPointShifted` condition and the PR description flag that its scaling point moves.

Recommendations take the autoscalers into account (`status.scaling`, see the [API reference](docs/api-reference.md#scaling-summary)): with an HPA or ScaledObject `Utilization` target, requests are sized so the target matches the typical per-pod usage at the typical replica count from the replica history, and the expected replica range is recorded; such triggers are then left unchanged. With a VPA, spiky usage (P99 at least twice the median) gets a baseline request plus recommended VPA `minAllowed`/`maxAllowed` covering the peaks, honouring `updateMode` (`Off` only recommends) and written by raw write-back; steady usage keeps the per-pod recommendation. A VPA and an HPA acting on the same resource are flagged with the `AutoscalerConflict` condition and left as they are.

**Pod matching**: Metrics are matched to a workload's pods with kind-specific, anchored pod name patterns (for example `<name>-<hash>-<suffix>` for Deployments and `<name>-<ordinal>` for StatefulSets), so `api` never picks up pods of `api-worker`. When kube-state-metrics is present (`kube_pod_owner`, `kube_replicaset_owner`), pods are matched by their owner instead. Usage is aggregated with `max` across all pods of the workload.

**Prometheus / VictoriaMetrics**: `spec.prometheus.url` may include a path prefix and query parameters, which are kept on every request. For example, `http://vmselect.example.svc:8481/select/0/prometheus` targets a VictoriaMetrics cluster tenant, and `http://victoria-metrics.example.svc:8428?extra_label=cluster=example-cluster` adds a label filter. The connectivity check runs the instant query `vector(1)`, which works on Prometheus, VictoriaMetrics single-node and vmselect.

**Credentials**: Secrets referenced by an Atelier (`secretRef`) must live in the controller's namespace (`POD_NAMESPACE`, falling back to the service account namespace). References to other namespaces are rejected without reading the Secret and reported in the `SecretRefsValid` condition. Secrets are read directly from the API server, so the controller only needs `get` on Secrets in its own namespace.

**Server CORS**: The API server sends no CORS headers by default. The UI calls the API same-origin through its proxy. Use `--cors-allowed-origins=https://ui.example.com` (comma-separated, `*` only if set explicitly) to allow cross-origin browsers. Preflight requests are answered before authentication.

### Connecting an MCP client

The server serves an [MCP](https://modelcontextprotocol.io) server at `/mcp` (Streamable HTTP, stateless, so any replica can answer any request). It is read-only unless `--mcp-allow-writes` is set. These tools never change anything:

- `list_tailorings`: Tailorings with their target workload and state, and the current vs. recommended requests and limits of each container.
- `get_tailoring`: the full status of one Tailoring, the explanation of its last analysis and the autoscaler advice (`autoscalingFit`).
- `get_workload_metrics`: a container's CPU or memory usage from Prometheus, aggregated across the pods of its workload.
- `get_savings_summary`: the savings of `GET /api/v1/analytics/savings`.
- `list_recommendations`: the recommendations of the Tailorings matching the filters below, with the current vs. recommended values per container, the estimated saving (request change x replicas), a short reason from `status.lastAnalysis.explanation`, and whether the recommendation can be applied (and why not).

With `--mcp-allow-writes`, one more tool writes to Git:

- `apply_recommendations`: writes the recommendations of the matching Tailorings to Git, one pull request per Tailoring (see [Applying recommendations](#applying-recommendations-from-an-agent)).

| Flag | Default | Description |
|------|---------|-------------|
| `--enable-mcp` | `true` | Serve the MCP server on `/mcp`. |
| `--mcp-auth` | `false` | Require the REST API's API keys on `/mcp` (`Authorization: Bearer <key>` or `X-API-Key`). When `false`, `/mcp` is served without API-key checks even if API keys are loaded, and a warning is logged at startup. The REST API keeps its authentication either way, and so does every other path, including `/mcp/...`. |
| `--mcp-allow-writes` | `false` | Register `apply_recommendations`. When `false`, the tool is not registered and does not appear in `tools/list`. It is only registered together with `--mcp-auth=true` and at least one loaded API key: otherwise `/mcp` accepts every request, so the server logs an error, does not register the tool and keeps serving the read-only tools. |

Without `--mcp-auth` (the default), limit who can reach the server, for example with a NetworkPolicy, and connect with:

```bash
claude mcp add --transport http sartor http://sartor.example.com:8080/mcp
```

With `--mcp-auth=true`, pass one of the API keys:

```bash
claude mcp add --transport http sartor http://sartor.example.com:8080/mcp --header "Authorization: Bearer $SARTOR_API_KEY"
```

Requests that reach the server on a loopback address must use a loopback `Host` (DNS-rebinding protection), so a proxy in front of the server should connect to the pod IP rather than `127.0.0.1`. `kubectl port-forward` to `http://localhost:8080/mcp` works.

#### Applying recommendations from an agent

`list_recommendations` and `apply_recommendations` take the same filters, all matched in the server:

| Filter | Matches |
|--------|---------|
| `namespace` | The target workload's namespace (`spec.target.namespace`, which defaults to the Tailoring's namespace): a name, a glob (`*` any characters, `?` one character, e.g. `example-*`), or `*` for every namespace. |
| `workload` | The target workload's name, or a glob. |
| `labelSelector` | A Kubernetes label selector (`team=example`, `tier in (web,api),!canary`) matched against the labels of the **Tailoring**, not of the workload: in metrics-only mode the server has no access to the workload's cluster. An invalid selector is an error. |
| `cluster` | `spec.target.cluster` (set when the Atelier sets `prometheus.clusterLabel`), or a glob. |

Values are validated before anything is listed: names must be valid Kubernetes names, globs may only add `*` and `?`, and nothing else (brackets, quotes, regular expressions) is accepted. Results are sorted by Tailoring namespace and name and paginated: `list_recommendations` returns at most 200 entries per call (default 50), `apply_recommendations` handles at most 20 Tailorings per call (default 20); pass `nextOffset` as `offset` for the next page.

`apply_recommendations` requires `namespace`, so that "everything" is always explicit: `namespace: "*"` applies in every namespace, and a call without `namespace` is refused, whatever the other filters. It runs in two steps:

1. With `dryRun` omitted or `true`, or without `confirm: true`, it changes nothing (no Kubernetes write, no Secret read, no Git call) and returns the plan: per Tailoring, the exact values that would be written (`from` -> `to`, after the safety rails and the FitProfile's `maxChangePercent`), the repository, file and branch, or why it is skipped.
2. With `dryRun: false` and `confirm: true`, it writes the planned Tailorings and returns per Tailoring `applied` (outcome `created`, `updated` or `unchanged`, pull request number and URL, commit SHA), `skipped` with the reason, or `failed` with the error. One failure does not stop the others.

It uses the controller's write-back (`GitWriteBack`, the same code that runs after each analysis): the Sartor branch `<branchPrefix><namespace>/<name>` of the Tailoring, one commit, one pull request, and the pull request recorded in the Tailoring status. Re-applying is safe: an open pull request on that branch is reused, and values already in Git are not committed again. The values come from the last analysis (`status.lastAnalysis`), not from a new one. Tailorings are skipped when they are `paused` (paused Tailorings never write to Git), `ignored` (a Sartor pull request was closed with the `sartor-ignore` label), have `noRecommendation` yet, their target was not found (`targetNotFound`), their pods disagreed at the last analysis (`podsDisagree`), their `spec.writeBack` is invalid (`invalidWriteBack`), or nothing would change (`noChange`). An explicit apply does not wait for `prSettings.cooldownPeriod` or `prSettings.minChangePercent`, which only pace the controller's automatic pull requests.

The server then needs what the controller's write-back needs: `get` on the Atelier's Git credentials Secret in its own namespace (`POD_NAMESPACE`, so run it in the controller's namespace), `get` on FitProfiles, and `update` on `tailorings/status`. Every write is logged by the server.

Example calls an agent makes for "apply all recommendations for team=example in example-namespace":

```json
{"name": "list_recommendations", "arguments": {"namespace": "example-namespace", "labelSelector": "team=example"}}
{"name": "apply_recommendations", "arguments": {"namespace": "example-namespace", "labelSelector": "team=example"}}
{"name": "apply_recommendations", "arguments": {"namespace": "example-namespace", "labelSelector": "team=example", "dryRun": false, "confirm": true}}
```

**Several clusters**: one server reads the Tailorings of the cluster it runs in. When those Tailorings target workloads in several clusters (metrics-only mode with `spec.target.cluster`), the `cluster` filter selects them, and omitting it covers all of them, e.g. `{"namespace": "*", "workload": "api"}` for workload `api` in every cluster. When every cluster runs its own Sartor, add one MCP server per cluster to the agent.

### Not yet supported

These fields exist in the API but are not implemented yet:

- **GitLab and Bitbucket**: only `gitProvider.type: github` can write back.
- **ArgoCD**: Sartor checks connectivity (`status.argoCDConnected`), but `syncOnMerge`, `refreshOnPRCreate` and `hardRefresh` do nothing yet.
- **OpenCost**: `spec.opencost` is not used by the controller.

## Concepts

### Atelier
Cluster-scoped global configuration defining Prometheus connection, Git provider, and safety rails.

### Tailoring
Namespace-scoped configuration for a specific workload, defining optimization intent and write-back strategy.

### Cut
Represents a Git pull request created by Sartor, tracking PR status and changes.

## Intent Profiles

| Profile | Description | Buffer | Use Case |
|---------|-------------|--------|----------|
| **Eco** | Maximum cost savings | 10-15% | Non-critical workloads |
| **Balanced** | Balanced optimization | 20-25% | Most production workloads |
| **Critical** | Maximum reliability | 30-50% | Critical production services |

## Contributing

We welcome contributions! Please see our [Contributing Guide](CONTRIBUTING.md) for details.

1. Fork the repository
2. Create your feature branch (`git checkout -b feature/amazing-feature`)
3. Commit your changes (`git commit -m 'Add some amazing feature'`)
4. Push to the branch (`git push origin feature/amazing-feature`)
5. Open a Pull Request

### Development Setup

```bash
# Clone the repository
git clone https://github.com/sartorproj/sartor.git
cd sartor

# Install dependencies
go mod download

# Run tests
make test

# Run linter
make lint

# Build binaries
make build
```

## Roadmap

- [x] Phase 1: Foundation (MVP)
- [x] Phase 2: Integrations (Helm, Kustomize, ArgoCD, OOM)
- [ ] Phase 3: Intelligence (OpenCost, priority queue, anomaly detection)
- [ ] Phase 4: Interface & GreenOps (MCP server with opt-in apply done; UI dashboard, CO2 calculations)

See [VISION.md](VISION.md) for detailed roadmap.

## Security

Sartor follows security best practices:

- Regular security scans with Snyk and Trivy
- CodeQL analysis for vulnerability detection
- Go vulnerability checks with `govulncheck`
- Dependency review on all PRs

Report security issues to: security@sartorproj.io

## License

Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

## Community

- 📖 [Documentation](https://sartorproj.github.io/sartor)
- 💬 [Discussions](https://github.com/sartorproj/sartor/discussions)
- 🐛 [Issue Tracker](https://github.com/sartorproj/sartor/issues)
- 📧 [Email](mailto:info@sartorproj.io)

## Acknowledgments

- Built with [Kubebuilder](https://kubebuilder.io/)
- Inspired by [VPA](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler) and [Goldilocks](https://github.com/FairwindsOps/goldilocks)

---

<div align="center">

[Website](https://sartorproj.io) • [Documentation](https://sartorproj.github.io/sartor) • [Blog](https://sartorproj.io/blog)

</div>
