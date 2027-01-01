<div align="center">

<img src="docs/images/logo.png" alt="Sartor logo" width="120">

# Sartor

**Right-size Kubernetes workloads from their real usage, with pull requests to Git**

[![CI](https://github.com/sartorproj/sartor/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/sartorproj/sartor/actions/workflows/ci.yml)
[![Security](https://github.com/sartorproj/sartor/actions/workflows/security.yml/badge.svg?branch=main)](https://github.com/sartorproj/sartor/actions/workflows/security.yml)
[![codecov](https://codecov.io/gh/sartorproj/sartor/branch/main/graph/badge.svg)](https://codecov.io/gh/sartorproj/sartor)
[![Release](https://img.shields.io/github/v/release/sartorproj/sartor)](https://github.com/sartorproj/sartor/releases)
[![Chart](https://img.shields.io/badge/dynamic/yaml?url=https%3A%2F%2Fraw.githubusercontent.com%2Fsartorproj%2Fsartorproj-helm%2Fmain%2FChart.yaml&query=%24.version&label=chart)](https://github.com/sartorproj/sartorproj-helm)
[![Go](https://img.shields.io/github/go-mod/go-version/sartorproj/sartor)](go.mod)
[![License](https://img.shields.io/github/license/sartorproj/sartor)](LICENSE)

[Quick Start](#quick-start) • [Features](#features) • [Documentation](#documentation) • [Helm chart](https://github.com/sartorproj/sartorproj-helm) • [Web UI](https://github.com/sartorproj/sartor-ui)

</div>

Sartor looks at how much CPU and memory your workloads really use, recommends requests and limits for them, and can write these to your Git repository as pull requests. It reads the metrics you already have in Prometheus, VictoriaMetrics, ClickHouse or Datadog. By default it only recommends: it changes nothing in Git or in a cluster until you turn that on.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/ui-workloads-dark.png">
  <img src="docs/images/ui-workloads-light.png" alt="The list of workloads in Sartor's web UI, with what right-sizing each of them would save">
</picture>

## Features

**Recommendations**

- **CPU and memory** for Deployments, StatefulSets, DaemonSets and the [resources of common operators](docs/target-kinds.md), such as Argo Rollouts, CloudNativePG and Strimzi. Choose a [strategy](docs/recommendation-strategies.md): percentile, or a forecast with DSP or ARIMA.
- **[Jobs](docs/target-kinds.md#jobs)**: CronJobs, Jobs and KEDA ScaledJobs are sized from the highest usage of their last runs.
- **[GPUs](docs/gpu.md)**: how NVIDIA GPUs are used, and which nodes could go or be smaller. Report only.
- **[Nodes that can't be removed](docs/consolidation.md)**: what keeps Karpenter or the Cluster Autoscaler from removing a node, and what the node costs. Report only.
- **Careful by design**: workloads with OOM kills or CPU throttling are never made smaller, each recommendation has a [confidence](docs/configuration.md#confidence), and values respect runtime heap limits, LimitRanges and your own [limits](docs/policies.md#guardrails).
- **[Forecast for KEDA](docs/configuration.md#forecasting-the-load)**: shows whether starting pods before a daily or weekly peak would help. If you want, a pull request adds a trigger, and KEDA [scales ahead](docs/configuration.md#scaling-on-the-forecast) of the CPU load. It can only add pods. The chart has no values for scaling ahead yet.

**Changes**

- **[Pull requests](docs/configuration.md#writebackconfig)** on GitHub and GitLab, for raw YAML, Helm values, Kustomize patches, and the HelmReleases and Kustomizations of Flux.
- **Autoscalers** stay consistent: Sartor knows [HPAs, VPAs and KEDA](docs/controller.md#autoscalers), and can [convert percentage targets](docs/configuration.md#converting-targets) so that scaling doesn't shift.
- **[Approvals](docs/policies.md#approvals)**: a person has to approve a change before it is written to Git.
- **[Changes without Git](docs/policies.md#changes-without-git)**, off by default: after an approval, the agent gives running pods the new values without a restart, one pod first. It needs Kubernetes 1.36 or newer and [sign-in](docs/sign-in.md). You can undo, pause and stop these changes. The chart has no values for this yet.
- **Verified savings**: after a merge, Sartor watches the workload for 72 hours, and only counts the saving if it runs well.

**One server for many clusters**

- **[Server and agents](docs/agent.md)**: an agent in each cluster connects to one server. The cluster needs no open port.
- **[Policies](docs/policies.md)** size many workloads at once, without a resource for each.
- **[Sign-in](docs/sign-in.md)** with OpenID Connect or SAML, people and groups over SCIM, and [roles](docs/database.md#access-rules) for clusters and namespaces.
- **[Audit events and webhooks](docs/webhooks.md)**: who changed what, kept in the database and sent to other systems.
- **[Alerts](docs/alerts.md)** from [Alertmanager](docs/alertmanager.md) and [incident.io](docs/incident-io.md): what changed before one, what probably caused it and, if you allow it, the pod logs. Routes send a message to [Slack or Microsoft Teams](docs/messages.md). Incidents come from incident.io and [PagerDuty](docs/pagerduty.md).
- **[Fixes for alerts](docs/alerts.md#fixes)** about memory and CPU: Sartor works out how much more a container needs, and opens a pull request when someone asks for it. This, and finding changes in the cluster, needs [recorded changes](docs/agent.md#recorded-changes). The chart has no values for these and for pod logs yet.
- **[MCP server](docs/mcp.md)** for AI agents, read-only by default.

### What is released

These features are on `main`. The last release, v0.3.0, only has part of them: the controller with the three strategies, pull requests on GitHub for raw YAML, Helm and Kustomize, higher limits after OOM kills, and a first version of the API server. For everything else, use images built from `main`, as the quick start does. Changes without Git, scaling ahead with KEDA, causes, messages and fixes for alerts, recorded changes, Kargo promotions and the start times of pods came after the images in the quick start. Chart 0.3.12 has no values for these, except for the [settings of integrations](https://github.com/sartorproj/sartorproj-helm/blob/main/docs/configuration.md#integrations) that receive alerts and send messages.

## Quick Start

You need a Kubernetes cluster, Helm 3.8 or later, and Prometheus or VictoriaMetrics with the container metrics of cAdvisor. kube-state-metrics is recommended.

This installs the server, a database, an agent for this cluster and the web UI, and shows what each workload could save. It only reads. Set `metrics.url` to the address of your Prometheus:

```bash
helm install sartor oci://ghcr.io/sartorproj/charts/sartor --version 0.3.12 \
  --namespace sartor-system --create-namespace --wait \
  --set mode=all-in-one \
  --set metrics.url=http://prometheus.monitoring.svc:9090 \
  --set server.autoDiscover.enabled=true \
  --set ui.enabled=true \
  --set-string server.image.tag=6d8e6e5 --set-string agent.image.tag=6d8e6e5 --set-string ui.image.tag=96e1dfd
```

The image tags are needed until there is a release with these modes. **This image of the UI is only for amd64 nodes**; the server and the agent also run on arm64. In a cluster without amd64 nodes, leave out the two values that start with `ui.` and use the [API](docs/api-v2.md).

Open <http://localhost:5173>. The first recommendations are there about a minute after the install:

```bash
kubectl port-forward -n sartor-system svc/sartor-ui 5173
```

Everyone who can open the UI can read what it shows, so don't expose it publicly without [sign-in](docs/sign-in.md).

**Next:** [pull requests](https://github.com/sartorproj/sartorproj-helm/blob/main/docs/server-and-agents.md#pull-requests), [more clusters](https://github.com/sartorproj/sartorproj-helm/blob/main/docs/server-and-agents.md#another-cluster), and [all other settings of the chart](https://github.com/sartorproj/sartorproj-helm#documentation).

### With a Coding Agent

Add the skill, and say "Set up Sartor" to your agent. It installs Sartor with you and asks before each change. You need no checkout, and there is [a way without Node.js](docs/getting-started.md#with-a-coding-agent):

```bash
npx skills add sartorproj/sartor --skill sartor-setup -g
```

Without a terminal, an agent adds its name and `-y`, such as `-a claude-code -y`.

### Without Installing Anything

[`sartor scan`](docs/scan.md) prints a savings report from your machine, with your kubeconfig. No release has it yet, so build it with `make build-cli`.

### Only the Controller

For one cluster, without a server and a database:

```bash
helm install sartor oci://ghcr.io/sartorproj/charts/sartor \
  --namespace sartor-system --create-namespace --wait
```

This installs the CRDs and the controller, which only recommends and changes nothing. The [chart's README](https://github.com/sartorproj/sartorproj-helm#readme) describes how to turn on pull requests, the API server and the UI, and how to upgrade. You can also [install from source](docs/getting-started.md#option-2-from-source).

### Basic Configuration

The controller needs two resources: an `Atelier` with the settings for the cluster, and a `Tailoring` for each workload.

```yaml
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Atelier
metadata:
  name: default
spec:
  prometheus:
    url: http://prometheus.monitoring.svc:9090
  gitProvider: # required, also without pull requests
    type: github
    secretRef:
      name: github-token
      namespace: sartor-system
---
apiVersion: autoscaling.sartorproj.io/v1alpha1
kind: Tailoring
metadata:
  name: payment-service
  namespace: production
spec:
  target:
    kind: Deployment
    name: payment-service
  writeBack:
    type: raw
    repository: org/manifests
    path: apps/payment-service/deployment.yaml
    branch: main
```

The recommendation is in the status of the Tailoring. For pull requests, set the chart value `controller.gitWriteback.enabled`. [Getting started](docs/getting-started.md) goes through all of it, and a [FitProfile](docs/intent-profiles.md) sets how much headroom a workload gets.

### Connecting an MCP client

With the server from the quick start, create a key and forward the port:

```bash
SARTOR_API_KEY=$(kubectl exec -n sartor-system deploy/sartor-server -- /server keys create --name mcp --role viewer)
kubectl port-forward -n sartor-system svc/sartor-server 8080 &
claude mcp add --transport http sartor http://localhost:8080/mcp --header "Authorization: Bearer $SARTOR_API_KEY"
```

[MCP server](docs/mcp.md) has all tools, and how to let clients open pull requests.

## How It Works

```mermaid
flowchart LR
    metrics[("Prometheus, VictoriaMetrics,<br/>ClickHouse or Datadog")]
    subgraph clusters["Each cluster"]
        agent["Agent"]
        workloads["Workloads"]
    end
    server["Server<br/>API, MCP, analysis"]
    db[("PostgreSQL")]
    git["GitHub or GitLab"]
    gitops["Flux or Argo CD"]
    clients["Web UI and<br/>AI agents"]

    clients --> server
    agent -->|"what runs there"| server
    metrics -->|usage| server
    server --- db
    server -->|pull request| git
    git -->|merge| gitops
    gitops -->|apply| workloads
```

1. An agent tells the server which workloads run in its cluster. The server reads their usage, itself or through the agent.
2. The server works out requests and limits, every 6 hours by default.
3. If you turned it on, it opens a pull request with the new values.
4. After the merge, Flux or Argo CD applies them, at once with a [webhook](docs/gitops-webhooks.md).

Without a server, the [controller](docs/controller.md) does the same for its own cluster, and keeps everything in the status of the Tailorings.

## Documentation

**Start**

- [Getting Started Guide](docs/getting-started.md)
- [Helm chart](https://github.com/sartorproj/sartorproj-helm#readme) - Install, upgrade and all values
- [With a Coding Agent](docs/getting-started.md#with-a-coding-agent) - The setup skill, and how to update it
- [Troubleshooting](docs/getting-started.md#troubleshooting)

**Use**

- [Scan a Cluster](docs/scan.md) - A read-only savings report, without installing anything
- [GPUs](docs/gpu.md) - How GPUs are used, and which nodes can go
- [Nodes That Can't Be Removed](docs/consolidation.md) - What keeps Karpenter or the Cluster Autoscaler from removing nodes, and what they cost
- [Configuration Reference](docs/configuration.md)
- [Alerts](docs/alerts.md) - What happened around an alert, and which chat hears of it
- [Messages](docs/messages.md) - Set up Slack and Microsoft Teams
- [Developing Integrations](docs/developing-integrations.md) - Add a service for messages, alerts, logs or metrics
- [Target Kinds](docs/target-kinds.md) - Resources of operators, and definitions for your own kinds
- [Recommendation Strategies](docs/recommendation-strategies.md) - Percentile, DSP and ARIMA strategies
- [Intent Profiles](docs/intent-profiles.md) - Eco, balanced and critical
- [How the Controller Works](docs/controller.md) - Its flags, write-back and autoscalers
- [Webhooks for Flux and Argo CD](docs/gitops-webhooks.md) - Apply merged changes at once

**Server**

- [Agents](docs/agent.md) - Connect more clusters to one server
- [Policies](docs/policies.md) - How to size many workloads, the limits to keep to, and approvals
- [Database](docs/database.md) - A longer history, API keys with roles, and access rules
- [Sign-in](docs/sign-in.md) - OpenID Connect, SAML and SCIM
- [Audit Events and Webhooks](docs/webhooks.md)
- [MCP Server](docs/mcp.md)
- [API v2](docs/api-v2.md) and [API v1](docs/api-reference.md)

**Connections**

- [Alertmanager](docs/alertmanager.md) - Receive the alerts of Prometheus
- [incident.io](docs/incident-io.md) - Receive alerts and incidents
- [PagerDuty](docs/pagerduty.md) - Receive incidents
- [Datadog](docs/datadog.md) - Read usage from Datadog. Not tested with a real account yet

## Contributing

Contributions are welcome. [CONTRIBUTING.md](CONTRIBUTING.md) describes how to set up, test and send a change, and [TESTING.md](TESTING.md) the tests. Report bugs and ask questions in the [issues](https://github.com/sartorproj/sartor/issues). Don't describe a vulnerability there: open an issue that only asks for a private contact.

## License

[Apache License 2.0](LICENSE)

Built with [Kubebuilder](https://kubebuilder.io/). Inspired by [VPA](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler), [Goldilocks](https://github.com/FairwindsOps/goldilocks) and [Crane](https://github.com/gocrane/crane).
