# Agents for more clusters

An agent connects a cluster to a Sartor server in another one. It sends the server what is in the cluster, and runs queries for metrics when the server can't reach them itself. The agent opens the connection, so the cluster needs no open port.

The server shows connected clusters in the [API v2](api-v2.md), with their state and problems, and [recommends](#recommendations) requests and limits for their workloads. It doesn't open pull requests for them yet. Without an agent nothing changes: clusters whose metrics are in a central Prometheus work as described under [`target.cluster`](configuration.md#prometheusconfig).

## What the agent can do

| | |
|---|---|
| **Reads** | Workloads, the resources of [supported operators](target-kinds.md), HorizontalPodAutoscalers, VerticalPodAutoscalers, KEDA's ScaledObjects, quotas, LimitRanges, Tailorings and FitProfiles. With [`--collect-nodes`](#nodes-and-pods) also nodes and pods |
| **Never sends** | Environment variables, commands, arguments, Secrets and ConfigMaps. From variables and arguments it only sends the memory limit of a runtime, such as `-Xmx`. It can't read Secrets, except the one with its own certificate |
| **Writes** | The status of Tailorings. The server can't make it change a workload |

With `--enable-oom-patching`, the agent also raises memory limits after OOM kills, as the controller does with the same flag. It decides that itself, and needs `config/agent/oom_role.yaml` for it.

### Nodes and pods

With `--collect-nodes`, the agent also sends what decides whether a node can be emptied. It is off by default, needs a server that knows it, and nothing shows the result yet. The agent reads these every 10 minutes and sends them as one snapshot, of which the server keeps the last one:

| Kind | What is sent |
|------|--------------|
| Pods that haven't finished | Name, owner, node, requests, priority, times, and what decides where they can run: node selectors, affinity, tolerations, spread constraints, host ports and the kinds of their volumes |
| Nodes | Name, allocatable resources, taints, state, and the labels that name the zone, the machine type and the node group, or that a pod selects by |
| PodDisruptionBudgets | Name, and how many pods they need and have |
| PersistentVolumeClaims, PersistentVolumes, CSINodes | Which volumes pods use, where those can be attached, and how many a node can have. Not where they are stored |
| Cluster Autoscaler | Its version, the flags that decide which nodes it removes, and the sizes of its node groups |
| Karpenter | Its version, and the disruption settings of its NodePools |

Environment variables, commands, arguments, images and the names of the Secrets and ConfigMaps that pods use are never sent. Of the annotations, only those are sent that tell Karpenter or the Cluster Autoscaler whether they may remove a pod or node. Labels of pods stay in the cluster too: the agent only sends which pods a rule applies to.

To turn it on, apply its permissions, and then add `--collect-nodes` to the arguments of the agent:

```bash
kubectl apply -f config/agent/nodes_role.yaml
```

Apply this file by itself: it has a Role in `kube-system`, which the kustomization would move. If the agent runs in another namespace than `sartor-agent`, change it in the file.

**Without some of the permissions,** the agent sends the rest, and the server lists the missing ones in `missingCollectors` of the cluster in the [API v2](api-v2.md). It can't send anything without `pods` and `nodes`. It looks for new permissions every 5 to 10 minutes, without a restart. If the Cluster Autoscaler has another namespace or `--status-config-map-name`, the Role must name that ConfigMap instead.

When it is turned off, the server deletes the snapshot. A cluster with 10,000 pods and 500 nodes needs about 160 KiB in the database, and one with 150,000 pods and 5,000 nodes about 2.3 MiB.

## Prepare the server

The server needs a [database](database.md) and a certificate authority, which signs its own certificate and those of the agents.

```bash
mkdir agent-ca
server agent-ca create --dir agent-ca
kubectl create secret tls sartor-agent-ca -n sartor-system \
  --cert=agent-ca/tls.crt --key=agent-ca/tls.key
```

`create` prints the hash of the authority, which agents need to register. `server agent-ca hash --dir DIR` prints it again. Keep a copy of the files in a safe place: without them, every agent needs a new token. In a cluster, `server agent-ca create --secret NAMESPACE/NAME` writes them directly to a Secret. It can be repeated and never replaces an authority.

Mount the Secret, and start the server with:

| Flag | Default | Description |
|------|---------|-------------|
| `--agent-ca-dir` | | The directory with `tls.crt` and `tls.key`. Without it, no agent can connect |
| `--agent-addr` | `:8443` | The address for direct connections, or empty for none |

**From then on, every request to the API needs an [API key](database.md#api-keys),** also when there were none before. Give the UI one first.

Agents can reach the server in two ways. An agent tries the addresses in `--server` in their order:

| Address | For |
|---------|-----|
| `grpcs://sartor.example.com:8443` | A direct connection to `--agent-addr`, for example through a load balancer for TCP. A proxy must pass TLS through |
| `wss://sartor.example.com` | WebSocket to the port of the API, for an Ingress or proxy that ends TLS. The agent and the server have another TLS connection inside, so the proxy sees neither tokens nor data |

A proxy for `wss` must allow WebSocket on `/agent/connect` and must not cut connections that are quiet for less than a minute. If its certificate isn't from a public authority, give the agent `--server-ca-file`.

## Connect a cluster

1. Create the cluster and a token. Run this where the database can be reached, for example in the pod of the server:

```bash
kubectl exec -n sartor-system deploy/sartor-server -- /server clusters create shop
kubectl exec -n sartor-system deploy/sartor-server -- /server clusters token shop
```

   When your metrics have a [cluster label](configuration.md#prometheusconfig), use its value as the name.

2. In the other cluster, store the token and the hash for the agent:

```bash
kubectl create namespace sartor-agent
kubectl create secret generic sartor-agent-token -n sartor-agent \
  --from-literal=token="$TOKEN" --from-literal=ca-hash="$CA_HASH"
```

3. Set `--server` in `config/agent/agent.yaml` and install the agent:

```bash
kubectl apply --server-side -k config/agent
```

The server lists the cluster as `connected` after a few seconds:

```bash
kubectl exec -n sartor-system deploy/sartor-server -- /server clusters list
```

**The token** works once, for one cluster, and for an hour. `--expires-in` allows up to 7 days (`168h`), for example when Argo CD installs the agent later. The agent exchanges it for a certificate, which it keeps in the Secret `sartor-agent-identity`. After that the token is worthless and can be deleted.

**The certificate** is valid for 90 days. The agent renews it after 30, so it can be away for about 60 days before it needs a new token.

### All in one step

`server clusters setup` creates a cluster and writes the token and the hash directly to a Secret. It is for an agent in the cluster of the server, and for scripts:

```bash
server clusters setup local --ca-dir /etc/sartor/agent-ca --token-secret sartor-agent/sartor-agent-token
```

It waits for the database, and can be repeated: it changes nothing if the cluster is registered or was revoked, or if the Secret has a token that can still be used. It needs the permissions `get` and `create` for Secrets, or `get` and `update` if the Secret exists. `--ca-dir` only needs `tls.crt`.

## Recommendations

With `--enable-analysis`, the server analyzes the Tailorings of all clusters with an agent, as the controller does in its own cluster. It also needs an [Atelier](configuration.md) in the cluster the server runs in, which is where the settings for all clusters are.

| Flag | Default | Description |
|------|---------|-------------|
| `--enable-analysis` | `false` | Analyze the clusters with an agent. Needs `--agent-ca-dir` |
| `--analysis-interval` | `6h` | The least time between two analyses of a Tailoring, which also pick up its changes. New ones are analyzed within 10 minutes |
| `--auto-discover` | `false` | Also scan these clusters for workloads without a Tailoring, and `--auto-discover-interval` says how often. The results are in the API v2 under `/discovery` |

Results are kept in the database. The agent writes the recommended values to `status.summary` of the Tailoring. **The server only recommends:** it never writes to Git, and `applicable` of their recommendations is `false` with the reason `recommendOnly`.

**Metrics** come from the backend of the agent if it has `--prometheus-url`, or else from the central one in the Atelier, which must have a [cluster label](configuration.md#prometheusconfig). To choose one, or if the label has another value than the name of the cluster:

```bash
server clusters metrics shop --source central --label shop-production
```

The agent can only query a Prometheus-compatible API. For ClickHouse, the server must reach it itself.

**The cluster of the server** can have an agent too. It is then analyzed like the others, and the API v1 and MCP show the results from the database. That starts once no controller runs there any more.

An analysis needs a connected agent and all of its objects. While the agent is away, the last recommendation stays, and the analysis follows when it is back.

## Flags of the agent

| Flag | Default | Description |
|------|---------|-------------|
| `--server` | | The addresses of the server, separated by commas. Required |
| `--server-ca-hash`, `--server-ca-hash-file` | `/var/run/secrets/sartor-agent/ca-hash` (file) | The hash of the server's authority. Only used to register |
| `--token-file` | `/var/run/secrets/sartor-agent/token` | The token. It can appear later: the agent looks every 5 seconds |
| `--server-ca-file` | those of the system | Authorities for the certificate of a `wss://` address |
| `--identity-secret` | `sartor-agent-identity` | Where the agent keeps its certificate and key |
| `--prometheus-url` | | A Prometheus-compatible API that the server queries through the agent |
| `--prometheus-credentials-dir` | | A directory with `username` and `password`, or `token`. They never leave the cluster |
| `--prometheus-insecure-skip-verify` | `false` | Don't verify the certificate of `--prometheus-url` |
| `--target-kinds-config` | | [Your own target kinds](target-kinds.md). Add them to the permissions of the agent too |
| `--enable-oom-patching` | `false` | See [above](#what-the-agent-can-do) |
| `--collect-nodes` | `false` | Send [nodes and pods](#nodes-and-pods). Needs `config/agent/nodes_role.yaml` |
| `--metrics-bind-address` | `0` (off) | The address for the agent's own metrics |

With `--prometheus-url`, the server can read everything that this address and its credentials allow, but it can't choose another address. An answer can have 16 MiB and take 60 seconds, and at most 4 queries run at once.

## Operation

| State | Meaning |
|-------|---------|
| `waiting` | No agent has registered yet |
| `connected` | |
| `disconnected` | No connection for up to 15 minutes. The agent connects again by itself |
| `unreachable` | No connection for longer. The Tailorings in the cluster say so too |
| `tooOld` | The agent has to be updated |
| `certificateRevoked`, `certificateExpired` | The agent needs a new token |

**Updates.** Update the server first. Agents can be up to two minor versions older; the server refuses older ones, and says which version it needs. A newer agent works too.

**A new token** for a cluster that was registered before: `server clusters token shop`, then replace the token in the Secret. If the cluster was built again, or the agent runs in another cluster now, add `--replace`. That revokes the certificate of the old one.

**Revoke or remove.** `server clusters revoke shop` ends the connection and makes the certificate and all tokens useless. Connections to other replicas of the server end within seconds. `server clusters remove shop` also deletes what the agent sent, but keeps the history. To keep a cluster out, revoke it: after `remove`, `setup` creates it again.

**Several replicas** of the server work without further settings, and share the analyses. Each agent is connected to one of them. If the metrics of a cluster come from its agent, usage charts and forecasts work only on that replica; the others answer `503` with `agent_unavailable`.

**A controller in the same cluster.** The controller and the server would analyze the same Tailorings. So the agent looks for the controller's Lease in all namespaces, and while there is one, the server doesn't analyze the cluster and shows the problem `controllerRunning`. The analysis starts within about 3 minutes after the controller is gone. The agent can't see a controller that runs without `--leader-elect`: stop it yourself. If the agent may not read the Lease, the problem is `controllerUnknown`, and the server does analyze the cluster.

**The database is away.** Connections stay open, and agents send again what wasn't stored. Agents that aren't connected have to wait.

### Replace the certificate authority

An authority is valid for 10 years, and the server warns in its log half a year before the end. Agents that are connected learn of a new one by themselves:

1. Create the new authority. Add its certificate to the Secret of the old one as `ca.crt`, and restart the server. The agents now trust both.
2. Wait until every agent has stored the new one. Its log says `The server uses other certificate authorities`. Then swap them: the new `tls.crt` and `tls.key`, and the old certificate as `ca.crt`. Restart the server. The agents get new certificates.
3. Wait until every agent has a new certificate. Its log says `Got a new certificate`, and `server clusters list` shows a later end for it. Then delete `ca.crt` and restart the server.

If the key was stolen, skip to a new authority without `ca.crt`. Every agent then needs a new token and the new hash.

## When the agent does not connect

The log of the agent says why (`kubectl logs -n sartor-agent deploy/sartor-agent`). If the server refused it, `server clusters list` and the API v2 say the same. The [audit events](webhooks.md#audit-events) have who created, revoked or removed a cluster, and which registrations were refused.

| The log says | What to do |
|---|---|
| `there is no new bootstrap token` | Create a token and put it in the Secret. Kubernetes needs up to a minute to pass on a changed Secret |
| `the hash of the server's certificate authority is needed` | Add `ca-hash` to the Secret with the token |
| `the bootstrap token has expired`, `was revoked` or `is not valid` | Create a new one |
| `the bootstrap token was already used` | Create a new one. If you haven't used it, somebody else may have: revoke the cluster first |
| `this cluster is already registered under another name` | Two names for one cluster. Remove the old one |
| `the bootstrap token is for a cluster that is already registered` | The name belongs to another cluster. Choose another one, or create the token with `--replace` |
| `the agent's certificate was revoked`, `the server doesn't know the agent's certificate` | Create a new token. The second also happens after the database was restored from a backup |
| `the agent's certificate is that of another cluster` | The Secret `sartor-agent-identity` was copied. Delete it and create a new token |
| `the agent has version … and the server needs …` | Update the agent |
| `another agent of this cluster has connected` | Two agents run in this cluster. Remove one |
| `failed to verify certificate` | The server has another authority than the agent knows. Check `ca-hash`. If the authority was replaced without a transition, the agent needs a new token too |
| `connection refused`, `timeout`, `no such host` | Check the address, NetworkPolicies and firewalls. If only HTTPS is allowed, use a `wss://` address |

## Metrics

| Metric of the agent | Description |
|---|---|
| `sartor_agent_connected` | 1 while the agent is connected |
| `sartor_agent_last_acknowledged_timestamp_seconds` | When the server last confirmed data |
| `sartor_agent_objects` | The objects that the server has from this agent |
| `sartor_agent_sent_bytes_total` | Their size, before compression |
| `sartor_agent_snapshots_total` | How often all objects were sent |
| `sartor_agent_refusals_total` | Refusals by the server, by `reason` |
| `sartor_agent_queries_total` | Queries from the server, by `result` |
| `sartor_agent_node_collections_total` | How often nodes and pods were read, by `result`: `complete`, `partial`, `forbidden` or `failed` |
| `sartor_agent_node_snapshot_bytes` | The size of the last snapshot of them, compressed |
| `sartor_agent_node_collection_duration_seconds` | How long it took |
| `sartor_agent_certificate_expiry_timestamp_seconds` | When the certificate expires |
