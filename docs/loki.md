# Loki

Sartor can read the last lines of a container's logs from Grafana Loki. It only reads.

[Alerts](agent.md#logs-from-other-services) read them when the agent of a cluster can't read a pod's logs itself: there is no agent, its access to logs is off, or the pod is gone. **The server then stores the lines for 7 days,** encrypted, if it has an encryption key.

It works with Loki 2.9 and later. The tests run with Loki 3.7, and were also done once with 2.9 and 3.0.

## Connect

These are environment variables of the server. With the chart, they are keys of the Secret in `integrations.existingSecret`:

| Variable | Required | Description |
|----------|----------|-------------|
| `SARTOR_LOKI_URL` | Yes | The address without `/loki/api`, such as `https://loki.example.com`. It can have a path |
| `SARTOR_LOKI_USERNAME`, `SARTOR_LOKI_PASSWORD` | No | For basic authentication |
| `SARTOR_LOKI_TOKEN` | No | A bearer token, instead of a username and password |
| `SARTOR_LOKI_TENANT` | If Loki has tenants | The tenant, which is sent as `X-Scope-OrgID` |
| `SARTOR_LOKI_NAMESPACE_LABEL` | No | The label with the namespace, `namespace` by default |
| `SARTOR_LOKI_POD_LABEL` | No | The label with the name of the pod, `pod` by default |
| `SARTOR_LOKI_CONTAINER_LABEL` | No | The label with the name of the container, `container` by default |
| `SARTOR_LOKI_CLUSTER_LABEL` | No | The label with the name of the cluster, `cluster` by default |
| `SARTOR_LOKI_CLUSTER` | If logs have no label with the cluster | The cluster of all logs without that label |

A password or token can also be in a file, whose path is in the variable with `_FILE` added.

```bash
kubectl create secret generic sartor-integrations --namespace sartor-system \
  --from-literal=SARTOR_LOKI_URL=https://loki.example.com --from-literal=SARTOR_LOKI_TENANT=example \
  --from-literal=SARTOR_LOKI_CLUSTER=example-cluster
```

Then open **Integrations, Connections, Loki** in the UI and choose **Test the connection**. The server also checks it once an hour. The test reads the labels of the last hour and runs a query. It fails if there are logs and none has the label for the namespace.

Use a login that can only read. If Loki is behind a gateway, allow `POST` to `/loki/api/v1/query_range` and `/loki/api/v1/labels`.

### Labels

The namespace has to be a label of the streams. The others can also be [structured metadata](https://grafana.com/docs/loki/latest/get-started/labels/structured-metadata/), but Loki then reads all logs of the namespace in that time for each query. Use the same way for all logs: if some of a pod have labels and others only structured metadata, as while you change from one to the other, only those with labels are found.

| How the logs get to Loki | Variables |
|---|---|
| Promtail, or Alloy with its usual rules for Kubernetes | None, but see below for the cluster |
| The OpenTelemetry collector, with the OTLP endpoint of Loki | `SARTOR_LOKI_NAMESPACE_LABEL=k8s_namespace_name`, `SARTOR_LOKI_POD_LABEL=k8s_pod_name`, `SARTOR_LOKI_CONTAINER_LABEL=k8s_container_name`, `SARTOR_LOKI_CLUSTER_LABEL=k8s_cluster_name` |

**The cluster** has to be the name that Sartor has for it. Pods can have the same name in different clusters, so Sartor reads nothing if it doesn't know from which cluster the logs are. If all logs in this Loki are from one cluster, set `SARTOR_LOKI_CLUSTER`. Otherwise add a label, for example with `external_labels`.

## What it reads

Logs are only read for a pod whose cluster is known: up to 3 pods that an alert is about, up to 30 minutes, and up to 200 lines or 64 KiB. A line is cut after 2 KiB, and left out if it is longer than 32 KiB.

- Before anything leaves the reader, passwords, tokens, cookies, keys, email addresses, card numbers and IBANs are replaced with `REDACTED`, in the same way as in the logs that the agent reads. That includes a private key over several lines, and a password on the line after its name. This finds what looks like a secret. It can't find everything, so keep secrets out of logs.
- To find a secret that begins earlier, up to 20 lines before the first one that is shown are read too. A longer one that ends after them may not be recognised.
- If lines of one container have the same time and a part of a secret is in one of them, all of them are left out, because their order isn't certain.
- Loki doesn't tell which lines are from before a restart, so they are not marked as such, and the lines of the container before and after a restart are mixed by their time.
- If Loki says that it only had a part of the logs, the result is marked as incomplete. If it found nothing in that part, that is an error, and not "no logs".

## Network

By default, Sartor refuses addresses in private networks and `http://`. **Loki in the same cluster or network needs an exception:** `--webhook-allowed-networks`, or `server.webhooks.allowedNetworks` in the chart, with the IP address that the name leads to. For a Service, that is its cluster IP:

```bash
kubectl get service loki --namespace monitoring -o jsonpath='{.spec.clusterIP}'
```

```yaml
server:
  webhooks:
    allowedNetworks: [10.96.12.34/32]
```

With `http://`, the login and the logs aren't encrypted on their way. Only use it in a network that you trust.

The exception is also valid for [webhooks](webhooks.md). A proxy isn't used, redirects aren't followed, and the certificate has to be one that the image of the server trusts. Each request can take 10 seconds.

If the chart restricts where the server may connect to with a NetworkPolicy, allow this address there as well.

## Problems

| Message | What to do |
|---------|------------|
| `the credential was refused` | The login is wrong, or Loki has tenants and `SARTOR_LOKI_TENANT` is missing |
| `no log in Loki has the label …` | Set `SARTOR_LOKI_NAMESPACE_LABEL` to the label of your streams |
| `it isn't known from which cluster they are` | See [Labels](#labels) |
| `its answer can't be read, so it may not be Loki` | The address leads to something else, such as Grafana or a login page |
| `the service refused the request` | Loki is older than 2.9, or a gateway doesn't allow the request |
| `The address isn't allowed` | See [Network](#network) |
