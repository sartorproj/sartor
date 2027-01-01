# Logs in ClickHouse

Sartor can read the last lines of a container's logs from a table in ClickHouse, such as `otel_logs`, which the OpenTelemetry collector makes. It only reads. For usage metrics in ClickHouse, see [Configuration](configuration.md#clickhouse). The two are set up separately.

[Alerts](agent.md#logs-from-other-services) read them when the agent of a cluster can't read a pod's logs itself: there is no agent, its access to logs is off, or the pod is gone. **The server then stores the lines for 7 days,** encrypted, if it has an encryption key.

The tests run with ClickHouse 26.8 and version 0.167 of the collector, and were also done once with ClickHouse 24.3.

## Connect

These are environment variables of the server. With the chart, they are keys of the Secret in `integrations.existingSecret`:

| Variable | Default | Description |
|----------|---------|-------------|
| `SARTOR_CLICKHOUSE_URL` | Required | The address of the HTTP interface, such as `https://clickhouse.example.com:8443` |
| `SARTOR_CLICKHOUSE_USERNAME`, `SARTOR_CLICKHOUSE_PASSWORD` | | The login, as basic authentication |
| `SARTOR_CLICKHOUSE_DATABASE` | `default` | The database |
| `SARTOR_CLICKHOUSE_TABLE` | `otel_logs` | The table or view |
| `SARTOR_CLICKHOUSE_TIME_COLUMN` | `Timestamp` | The time, as `DateTime64` or `DateTime` |
| `SARTOR_CLICKHOUSE_SECONDS_COLUMN` | | A second column with the time in whole seconds, if the table is partitioned or sorted by it. See [below](#columns) |
| `SARTOR_CLICKHOUSE_BODY_COLUMN` | `Body` | The line |
| `SARTOR_CLICKHOUSE_NAMESPACE_COLUMN` | `ResourceAttributes['k8s.namespace.name']` | The namespace |
| `SARTOR_CLICKHOUSE_POD_COLUMN` | `ResourceAttributes['k8s.pod.name']` | The name of the pod |
| `SARTOR_CLICKHOUSE_CONTAINER_COLUMN` | `ResourceAttributes['k8s.container.name']` | The name of the container |
| `SARTOR_CLICKHOUSE_CLUSTER_COLUMN` | `ResourceAttributes['k8s.cluster.name']` | The name of the cluster |
| `SARTOR_CLICKHOUSE_CLUSTER` | | The cluster of all logs that have nothing in that column |

The password can also be in a file, whose path is in `SARTOR_CLICKHOUSE_PASSWORD_FILE`.

Create a user that can only read this table:

```sql
CREATE USER sartor IDENTIFIED BY '…'
  SETTINGS readonly = 1, max_execution_time = 8, cancel_http_readonly_queries_on_client_close = 1;
GRANT SELECT ON default.otel_logs TO sartor;
```

With `readonly = 1`, Sartor can't set a limit for its queries. Without the two other settings, a slow one goes on in ClickHouse after Sartor has stopped waiting.

```bash
kubectl create secret generic sartor-integrations --namespace sartor-system \
  --from-literal=SARTOR_CLICKHOUSE_URL=https://clickhouse.example.com:8443 \
  --from-literal=SARTOR_CLICKHOUSE_USERNAME=sartor --from-literal=SARTOR_CLICKHOUSE_PASSWORD="$PASSWORD"
```

Then open **Integrations, Connections, ClickHouse** in the UI and choose **Test the connection**. The server also checks it once an hour. The test runs the query for logs, and fails if there are logs of the last 10 minutes and a column has nothing in any of them. If the metrics come from ClickHouse too, both are one entry there, with the worse state of the two.

### Columns

The columns for Kubernetes are either the name of a column, such as `pod`, or a key of a column with the type `Map`, such as `ResourceAttributes['k8s.pod.name']`. Nothing else is accepted, such as a function or a column with the type `JSON`. For those, create a view, and set the variables to its name and its columns:

```sql
CREATE VIEW sartor_logs AS SELECT Timestamp, Body, ResourceAttributes.k8s.namespace.name::String AS namespace,
  ResourceAttributes.k8s.pod.name::String AS pod, ResourceAttributes.k8s.container.name::String AS container,
  ResourceAttributes.k8s.cluster.name::String AS cluster FROM otel_logs;
```

**Look at `SHOW CREATE TABLE`.** If the table is partitioned or sorted by another column than `Timestamp`, such as `TimestampTime` in tables from older collectors and in ClickStack, set `SARTOR_CLICKHOUSE_SECONDS_COLUMN` to it. Without it, ClickHouse reads the whole table for each query. The column has to be the same time in whole seconds.

**The cluster** has to be the name that Sartor has for it. Pods can have the same name in different clusters, so Sartor reads nothing if it doesn't know from which cluster the logs are. The collector adds `k8s.cluster.name` only if you set it, for example with its `resource` processor. If all logs in the table are from one cluster, set `SARTOR_CLICKHOUSE_CLUSTER`.

The collector adds the namespace, pod and container when it reads the files of containers with the operator `container` of its `filelog` receiver.

## What it reads

Logs are only read for a pod whose cluster is known: up to 3 pods that an alert is about, up to 30 minutes, and up to 200 lines or 64 KiB. A line is cut after 2 KiB, and left out if it is longer than 32 KiB.

- Before anything leaves the reader, passwords, tokens, cookies, keys, email addresses, card numbers and IBANs are replaced with `REDACTED`, in the same way as in the logs that the agent reads. That includes a private key over several lines, and a password on the line after its name. This finds what looks like a secret. It can't find everything, so keep secrets out of logs.
- To find a secret that begins earlier, up to 20 lines before the first one that is shown are read too. A longer one that ends after them may not be recognised.
- If lines of one container have the same time and a part of a secret is in one of them, all of them are left out, because their order isn't certain.
- Lines with the same time can be in any order, because the table doesn't have another one. With a column of whole seconds, that is every line of a second.
- The table doesn't tell which lines are from before a restart, so they are not marked as such, and the lines of the container before and after a restart are mixed by their time.

Each query can take 8 seconds, unless the user has `readonly = 1` and [no limit of its own](#connect). It runs with `readonly`, so it can't change anything whatever the user may do. Names are sent as parameters and are never a part of the query.

## Network

By default, Sartor refuses addresses in private networks and `http://`. **ClickHouse in the same cluster or network needs an exception:** `--webhook-allowed-networks`, or `server.webhooks.allowedNetworks` in the chart, with the IP address that the name leads to. For a Service, that is its cluster IP:

```bash
kubectl get service clickhouse --namespace clickhouse -o jsonpath='{.spec.clusterIP}'
```

```yaml
server:
  webhooks:
    allowedNetworks: [10.96.12.34/32]
```

With `http://`, the password and the logs aren't encrypted on their way. Only use it in a network that you trust.

The exception is also valid for [webhooks](webhooks.md). A proxy isn't used, redirects aren't followed, and the certificate has to be one that the image of the server trusts. Each request can take 10 seconds.

If the chart restricts where the server may connect to with a NetworkPolicy, allow this address there as well.

## Problems

| Message | What to do |
|---------|------------|
| `the credential was refused` | The login is wrong, or the user lacks `SELECT` on the table |
| `there is no such table`, `no such database` | Compare the variables with `SHOW TABLES`. A user without rights may not see a table |
| `the table has no column of that name`, `a column has another type than is needed` | See [Columns](#columns) |
| `no log in the table has anything in …` | The column is there, but empty. Change the variable, or let the collector add the attribute |
| `it isn't known from which cluster they are` | Set `SARTOR_CLICKHOUSE_CLUSTER`, or add the cluster to the logs |
| `the query took too long` | See [Columns](#columns) about `SARTOR_CLICKHOUSE_SECONDS_COLUMN` |
| `the user may not change the settings of a query` | Allow `max_execution_time`, or use a user with `readonly = 1` |
| `The address isn't allowed` | See [Network](#network) |
