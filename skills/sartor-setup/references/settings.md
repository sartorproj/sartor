# Settings

This is the only place in this skill with names of chart values and flags. They can be newer than the version that the user has. **Check each one before you use it:**

```bash
helm show chart CHART                          # the newest version
helm show values CHART --version VERSION       # its values
```

`CHART` is the published chart, `oci://ghcr.io/sartorproj/charts/sartor`, or a mirror of it if the user has one. Take the newest version, and use the same one for all commands until the user wants an update.

If a value isn't there, this version can't do it. Say so and offer an update. Don't look for another way: the chart refuses values that it doesn't know.

## Smallest installation

```yaml
mode: all-in-one
cluster:
  name: local            # The name of this cluster in Sartor. Can't be changed later
metrics:
  url: http://prometheus.monitoring.svc:9090
server:
  autoDiscover:
    enabled: true        # Shows what all workloads could save
  image: {tag: "6d8e6e5"}   # Only for chart 0.3.12, see below
agent:
  image: {tag: "6d8e6e5"}
ui:
  enabled: true
  image: {tag: "1fcffcf"}
```

It only reads. Quote every image tag: a tag of only digits, or like `12e4567`, becomes a number in YAML without quotes.

**The three image tags are only for chart 0.3.12,** whose own images are too old for these modes. For every other version, use what the chart names. The install command in its README has a version and the tags for it:

```bash
curl -fsSL https://raw.githubusercontent.com/sartorproj/sartorproj-helm/main/README.md | grep -A 8 '^helm install sartor'
```

- **It names the version that you install:** take its tags. If it has none, leave them out.
- **It names another version,** for example one that isn't published yet: leave the tags out and do the dry run. The chart refuses images that are too old. If it does, install 0.3.12 with the tags above.

Propose the tags, and don't ask the user for a build.

**With chart 0.3.12, some features need a newer build than `6d8e6e5`,** for the server and the agent. That server accepts the token for Slack or the URL for Teams, but sends nothing. It is simplest to upgrade to a newer chart, if there is one. Otherwise, the build needs at least this commit:

| Feature | From commit |
|---------|-------------|
| Messages about alerts in Slack and Teams, and routes | `c7cbfe1` |
| Logs of pods for alerts | `0df3c52` |
| Promotions of Kargo | `647912d` |
| Recorded changes | `388d1e4` |

Not every commit has images. Take one of [main](https://github.com/sartorproj/sartor/commits/main) at or after these, and check with `docker manifest inspect ghcr.io/sartorproj/sartor-server:COMMIT`, and the same for `sartor-agent`, that both exist. COMMIT has 7 characters. If there is none yet, tell the user that the feature has to wait.

## Chart values

| Value | For | Default |
|-------|-----|---------|
| `mode` | `all-in-one` for the first cluster, `agent` for more of them | `controller` |
| `cluster.name` | The name of this cluster | `local` |
| `metrics.url` | Prometheus, VictoriaMetrics or ClickHouse | |
| `metrics.type` | `prometheus` or `clickhouse` | `prometheus` |
| `metrics.credentialsSecret` | A Secret with the keys `username` and `password`, or `token` | |
| `atelier.create` | Creates the settings for metrics and Git without `metrics.url`, for example for Datadog | off |
| `atelier.spec.metricsSource` | Datadog. [Fields](https://github.com/sartorproj/sartor/blob/main/docs/datadog.md#metrics). Not together with `metrics.url` or `server.autoDiscover.enabled` | |
| `atelier.spec.gitProvider.type` | `github` or `gitlab` | `github` |
| `server.autoDiscover.enabled` | Shows what all workloads could save | off |
| `server.image.tag` | The build of the server | the release |
| `server.publicUrl` | The address of the UI, for links in messages | |
| `server.gitWriteback.enabled` | **Opens pull requests** for all clusters with an agent | off |
| `agent.image.tag` | The build of the agent. The same as for the server | the release |
| `agent.server.addresses` | Where the agent finds the server. Only with the mode `agent` | |
| `agent.record.changes` | Records what changes in the cluster | off |
| `agent.record.config` | Also which keys of ConfigMaps changed (needs `agent.record.changes`). **The agent can then read all of them** | off |
| `agent.logs.enabled` | **Logs of pods** for alerts | off |
| `agent.logs.namespaces` | A list of the namespaces for `agent.logs.enabled`, which needs it. `["*"]` is **every namespace**, with a ClusterRole for the logs of all pods. Recommend names, and ask separately before you use `["*"]` | none |
| `agent.collectKargo.enabled` | Promotions of Kargo | off |
| `agent.collectNodes.enabled` | What keeps nodes running, and which pods a workload has. The agent can then list pods, nodes and volumes in the whole cluster | off |
| `agent.oomPatching.enabled` | **Raises the memory of workloads** that ran out of it. The agent can then change all of them | off |
| `ui.enabled` | The UI | off |
| `ui.image.tag` | The build of the UI | the release |
| `integrations.existingSecret` | The Secret with the variables below | |

## Flags

What the chart values set. Only needed to find something in a log, or for an installation without the chart:

| Flag | Of | Value |
|------|----|-------|
| `--public-url` | server | `server.publicUrl` |
| `--record-changes` | agent | `agent.record.changes` |
| `--record-config` | agent | `agent.record.config` |
| `--allow-pod-logs` | agent | `agent.logs.enabled` |
| `--pod-log-namespaces` | agent | `agent.logs.namespaces` |
| `--collect-kargo` | agent | `agent.collectKargo.enabled` |
| `--collect-nodes` | agent | `agent.collectNodes.enabled` |

## NetworkPolicy

The chart has a NetworkPolicy only for its database. If the cluster restricts traffic, follow [what the chart README says to allow](https://github.com/sartorproj/sartorproj-helm). Don't ask for a policy to be loosened without showing the change.

## Secrets and their keys

All are in the namespace `sartor-system`. The user [stores them](../SKILL.md#secrets).

| Secret | Keys |
|--------|------|
| `sartor-integrations` | The variables below |
| `sartor-git` | `token`, for pull requests |
| `sartor-metrics` | `username` and `password`, or `token`, for metrics with a login |
| `datadog` | `api-key` and `app-key`, for metrics of Datadog |
| `sartor-agent-token` | `token` and `ca-hash`, for the mode `agent` |

Keys of `sartor-integrations`. Only those marked with * are secret. The others are there too because the chart reads all of them from one Secret:

| Integration | Keys |
|-------------|------|
| `slack` | `SARTOR_SLACK_BOT_TOKEN`*, `SARTOR_SLACK_CHANNEL` |
| `teams` | `SARTOR_TEAMS_WEBHOOK_URL`* |
| `alertmanager` | `SARTOR_ALERTMANAGER_TOKEN`*, `SARTOR_ALERTMANAGER_CLUSTER` |
| `datadog`, for logs | `SARTOR_DATADOG_SITE`, `SARTOR_DATADOG_API_KEY`*, `SARTOR_DATADOG_APP_KEY`*, `SARTOR_DATADOG_CLUSTER_TAG` |
| `incidentio` | `SARTOR_INCIDENTIO_SIGNING_SECRET`*, `SARTOR_INCIDENTIO_API_KEY`*, `SARTOR_INCIDENTIO_CLUSTER` |
| `pagerduty` | `SARTOR_PAGERDUTY_SIGNING_SECRET`*, `SARTOR_PAGERDUTY_API_KEY`*, `SARTOR_PAGERDUTY_REGION` |

Never add other keys that begin with `SARTOR_`: the chart sets those of the database and of the encryption itself, and refuses them here.

## Apply a change

**A value changed.** Show the difference in the file and note the revision first, for the way back:

```bash
helm --kube-context CONTEXT history sartor -n sartor-system --max 3
helm --kube-context CONTEXT upgrade sartor CHART --version VERSION -n sartor-system -f sartor-values.yaml --dry-run=server --hide-secret > /dev/null && echo ok
helm --kube-context CONTEXT upgrade sartor CHART --version VERSION -n sartor-system -f sartor-values.yaml --wait --timeout 10m
```

**There is no values file,** because somebody installed with `--set`. Note the revision, try it first, and keep what is set:

```bash
helm --kube-context CONTEXT history sartor -n sartor-system --max 3
helm --kube-context CONTEXT upgrade sartor CHART --version VERSION -n sartor-system --reset-then-reuse-values --set NAME=VALUE --dry-run=server --hide-secret > /dev/null && echo ok
helm --kube-context CONTEXT upgrade sartor CHART --version VERSION -n sartor-system --reset-then-reuse-values --set NAME=VALUE --wait --timeout 10m
```

Never upgrade with a values file that lacks something from the list of `scripts/look.sh`: it would be reset.

**Only a key of `sartor-integrations` changed.** The server reads it when it starts:

```bash
kubectl --context CONTEXT rollout restart -n sartor-system deploy/sartor-server
kubectl --context CONTEXT rollout status -n sartor-system deploy/sartor-server --timeout 3m
```
