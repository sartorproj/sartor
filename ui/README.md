# Sartor UI

[![CI](https://github.com/sartorproj/sartor/actions/workflows/ui.yml/badge.svg?branch=main)](https://github.com/sartorproj/sartor/actions/workflows/ui.yml)
[![License](https://img.shields.io/github/license/sartorproj/sartor)](../LICENSE)

The web UI of [Sartor](https://github.com/sartorproj/sartor), which recommends CPU and memory for Kubernetes workloads from their real usage. The UI shows what each workload requests and needs, what right-sizing would save, and every pull request that Sartor opened. It reads everything from the API of the Sartor server, and can change something only if you allow it.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/workloads-dark.png">
  <img src="docs/images/workloads-light.png" alt="The list of workloads, with the requests they have, the requests they need, and what the difference costs a month">
</picture>

## What it shows

- **Home**: what needs a person, the serious things first, and after an install the steps that are left
- **Workloads**: requests, usage and recommendation of each, with OOM kills, CPU throttling, autoscalers and GPUs
- **Savings**: what was verified after the rollout, what is still possible, and the costs from OpenCost
- **Changes**: every pull request and what became of it, [approvals](docs/pages.md), and changes that agents made without Git
- **Alerts**: what fires, what changed before and what probably caused it, the messages that were sent, and the state of each **integration**
- **Nodes**: what keeps Karpenter or the Cluster Autoscaler from removing them
- **Clusters, policies and access**: several clusters, settings for many workloads, sign-in, access rules and the audit log

[Pages](docs/pages.md) describes each of them, and how to read the numbers. Pages that your server has no data for, or that your rights don't cover, are left out. Changes without Git, changes recorded in the cluster, the logs of an alert and scaling ahead with KEDA also need settings of the agent that chart 0.3.12 doesn't have yet.

## Install

The [Helm chart](https://github.com/sartorproj/sartorproj-helm#quick-start) installs the UI together with the server, and gives it a key that can only read. Images built from this repository run on amd64 and arm64; older ones with the tag `main` or a commit are only for amd64.

To run only the UI, for a server that you have already:

```bash
docker run --read-only --tmpfs /tmp -p 5173:5173 \
  -e SARTOR_API_URL=http://sartor-server.example.com:8080 \
  -e SARTOR_API_KEY=change-me \
  ghcr.io/sartorproj/sartor-ui:latest
```

Then open <http://localhost:5173>. `latest` is the newest release and `main` the newest commit that changed the UI. Both need a server with the API v2 that is as new.

**Everyone who can open the UI can use its key**, so never expose it publicly without sign-in.

## Configuration

| Variable | Description | Default |
|----------|-------------|---------|
| `SARTOR_API_URL` | Address of the server, as `scheme://host[:port]` | None |
| `SARTOR_API_KEY` | Key that the UI adds to each request | None |
| `SARTOR_MAX_ROLE` | The most that visitors may do with it: `viewer`, `operator` or `admin` | `viewer` |
| `SARTOR_SIGN_IN` | `true` when people sign in to the server. Then the key isn't used | `false` |

[Configuration](docs/configuration.md) has the details, and what each role allows.

## Development

With [Bun](https://bun.sh), this starts the UI with invented data at <http://localhost:3001>, without a server:

```bash
cd ui
bun install
bun run dev:mock
```

[Development](docs/development.md) describes the tests, how to add a page, and how to use a real server.

## License

[Apache License 2.0](../LICENSE)
