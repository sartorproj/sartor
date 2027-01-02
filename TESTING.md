# Testing Guide

This document describes the testing strategy and how to run tests for Sartor.

## Test Structure

```
sartor/
├── internal/
│   ├── recommender/
│   │   └── calculator_test.go      # Unit tests for recommender
│   ├── metrics/prometheus/
│   │   ├── client_test.go          # Unit tests for Prometheus client
│   │   └── golden_test.go          # Every query the client sends
│   ├── metrics/clickhouse/
│   │   ├── client_test.go          # Unit tests for the HTTP client and query templates
│   │   └── usage_test.go           # The SQL queries, on a real ClickHouse server
│   ├── gitops/
│   │   ├── writer/
│   │   │   ├── raw_test.go         # Raw YAML writer tests
│   │   │   ├── helm_test.go        # Helm writer tests
│   │   │   ├── kustomize_test.go   # Kustomize writer tests
│   │   │   ├── flux_test.go        # HelmRelease and values ConfigMap tests
│   │   │   └── fluxpatches_test.go # Flux Kustomization patches tests
│   │   └── argocd/
│   │       └── client_test.go      # ArgoCD client tests
│   ├── notification/
│   │   └── webhook_test.go         # Webhook notification tests
│   ├── oom/
│   │   └── interceptor_test.go     # OOM interceptor tests
│   ├── engine/
│   │   └── writeback_test.go       # Unit tests of the analysis and the write-back
│   ├── service/
│   │   └── savings_test.go         # Unit tests of what the REST API and MCP share
│   ├── server/api/
│   │   ├── handlers_test.go        # API handler tests
│   │   └── api_golden_test.go      # Every answer of the REST API and MCP
│   └── controller/
│       ├── suite_test.go           # Test suite setup
│       ├── atelier_controller_test.go
│       ├── tailoring_controller_test.go
│       └── writeback_golden_test.go # Complete analyses: status, events, Git requests
```

## Running Tests

### All Tests

```bash
make test
```

### Unit Tests Only

```bash
make test-unit
```

### Integration Tests (requires envtest)

```bash
make test-integration
```

### ClickHouse Queries

The tests in `internal/metrics/clickhouse` run the SQL on a real ClickHouse server, which they start themselves. Download the binary once (about 240 MB, to `bin/clickhouse`):

```bash
make clickhouse
go test ./internal/metrics/clickhouse/...
```

They use `SARTOR_CLICKHOUSE_BIN` (for example, to test another version), `bin/clickhouse` or `clickhouse` from `PATH`, in this order. Without a binary they are skipped; CI sets `SARTOR_REQUIRE_CLICKHOUSE=1` to fail instead. The table definitions in `testdata` are copies of those of the OpenTelemetry collector and ClickStack; those of SigNoz are written for the tests.

`TestFleetMatchesPromQL` also needs `promtool` in `PATH`: it evaluates the Prometheus client's queries on the same samples and compares the totals. So does `TestGPUSnapshots`, which reads GPU metrics from both. `TestSnapshotMatchesPromQL` in `internal/metrics/prometheus` needs it too. `make promtool` downloads it to `bin/promtool` (about 110 MB). `SARTOR_REQUIRE_PROMTOOL=1` makes them fail without it.

### Git Providers

`internal/gitops/provider/providertest` holds the tests every Git provider has to pass. They run against fake servers of GitHub and GitLab, without network access.

`TestLive` runs the same tests and some more against a project of a real GitLab. It is meant to be run by hand after a change to the GitLab provider, and CI doesn't run it. It needs both variables and is skipped without them:

| Variable | Value |
|----------|-------|
| `GITLAB_TEST_TOKEN` | A token with the scope `api` and at least the role Developer in the project |
| `GITLAB_TEST_PROJECT` | The path of a project without anything of value, such as `group/project` |
| `GITLAB_TEST_BASE_URL` | Optional: the address of a self-managed GitLab |

```bash
go test ./internal/gitops/provider/gitlab/ -count=1 -run TestLive -v
```

The tests only call paths under that project and never change its default branch: they create a branch to merge into. All their branches and labels have names of the run (`sartor-e2e/<id>/`) and are removed at the end. The merge requests stay, merged or closed, because only owners can delete them.

### Flux Patches

The tests of `flux-kustomization` write-back in `internal/gitops/writer` also build the changed patches with `kustomize`, to show that the workload gets the values. `make kustomize` downloads it to `bin/kustomize`; `kustomize` from `PATH` works too. Without it this part is skipped, and `SARTOR_REQUIRE_KUSTOMIZE=1` makes the tests fail instead.

### PostgreSQL

The tests of everything that uses the database need a PostgreSQL server, from version 15. Give them a user that can create databases; each test creates its own and drops it at the end:

```bash
docker run --rm -d -p 5432:5432 -e POSTGRES_HOST_AUTH_METHOD=trust postgres:18 -c max_connections=1000
SARTOR_TEST_DATABASE_URL='postgres://postgres@localhost:5432/postgres?sslmode=disable' go test ./...
```

Without `SARTOR_TEST_DATABASE_URL` they are skipped, and `SARTOR_REQUIRE_POSTGRES=1` makes them fail instead. CI runs them with version 15 and 18.

### Changes of Running Pods

Most tests in `internal/agent/apply` need envtest, which has no kubelet. `TestReal` and `TestReal_FullNode` use a real cluster with one node: they change running pods, let one run out of memory, and fill the node. What they expect depends on what the API of the cluster has: in Kubernetes 1.32, running pods can't be changed; from 1.33 on they can; and from 1.36 on, new pods get the values from an admission policy. CI uses the oldest and the newest of those that can for pull requests, and all of them on `main`. They delete the namespaces `shop` and `sartor-agent`, so only use a cluster that can be thrown away:

```bash
kind create cluster --kubeconfig /tmp/kubeconfig
SARTOR_TEST_KUBECONFIG=/tmp/kubeconfig go test -v -run TestReal ./internal/agent/apply
```

Without `SARTOR_TEST_KUBECONFIG` they are skipped. CI runs them with the oldest and the newest version that kind has.

### Emptying Nodes

The tests in `internal/consolidation`, `internal/agent/drain` and `cmd/server` cover each reason that keeps a node, and every step of a drain, with envtest. `TestReal_Drain` starts the real server and agent for a cluster with several nodes. It empties a node, kills the agent and the server on the way, adds pods, changes budgets, and runs a second server with its own agent. It removes node objects and deletes the namespaces `shop`, `sartor-agent` and `sartor-test-other`, so only use a cluster that can be thrown away. It also needs a database, as above:

```bash
kind create cluster --config test/drain/kind.yaml --kubeconfig /tmp/kubeconfig
SARTOR_TEST_KUBECONFIG=/tmp/kubeconfig go test -v -timeout 40m -run TestReal_Drain ./cmd/server
```

With `-short` it leaves out what takes several minutes. Pull requests run it that way, and `main` runs all of it. The autoscaler and the GPU are simulated: the test writes the status of the Cluster Autoscaler, deletes the node object when it is empty, and adds a GPU to the status of a node. So is Karpenter: the test makes a NodePool without a Karpenter.

### Target Kind Presets

The tests in `internal/targetkind` compare the presets with the operators' own CRDs. `make upstream-crds` downloads the releases pinned in `hack/crds/sources.json` to `bin/crds`; without them these tests are skipped, and `SARTOR_REQUIRE_UPSTREAM_CRDS=1` makes them fail instead. `TestCluster` also needs envtest: it creates the resources in `testdata/samples.yaml` on an API server with those CRDs.

A weekly workflow runs them with the newest releases. When it fails, an operator changed a field that a preset uses: run `make update-upstream-crds`, fix the preset, and commit both. See [hack/crds](hack/crds/README.md).

### Real Tools in a Test Cluster

`test/integration-env` tests with the real tools. `.github/workflows/integrations.yml` runs all parts for pull requests and on `main` when the code changed:

| Part | Tools | What it tests |
|------|-------|---------------|
| `metrics` | Prometheus, Alertmanager, ClickHouse, Loki, and Sartor's server and agent | Sartor's Prometheus and ClickHouse clients. Reading logs from Loki and ClickHouse, which get there in different ways: limits, long lines, secrets, missing labels and columns, other clusters, wrong logins and services that don't answer. A rollout with too little memory: the alerts arrive in Sartor with their workload, also one without a cluster label. Each leads to one message, which names the rollout as the likely cause, and the evidence shows what it changed. For an alert about a pod that the agent can't read, because it is deleted, logs are off, or the agent is away, the lines come from Loki or ClickHouse, without the password in them. An operator can read the log of the killed container, a viewer can't, and a password in it is removed. The alerts stay the same ones when Alertmanager repeats them and when Sartor is replaced, and are resolved although Sartor is away at that time, with one answer in the chat. The kill, memory and rollout time are in both backends |
| `messages` | Sartor's server and agent, with fakes of Slack and Microsoft Teams | What Sartor sends, answers and changes, what it does when a service refuses, limits or is away, that a replaced or killed server goes on, and that only an admin for all clusters sees the messages |
| `kargo` | Kargo, Argo CD, cert-manager, and Sartor's server and agent | The fields of Kargo that Sartor reads. Sartor shows a promotion through Git and a failed one, with their workloads. It warns when a stage replaces a file that Sartor changes, and doesn't when a stage only changes the image. A key for some namespaces shows a stage only if it also has the namespace of the Kargo project |

With Docker on Linux:

```bash
make integration-cluster
make integration-metrics integration-sartor test-integration-metrics
make integration-sartor test-integration-messages
make integration-kargo integration-sartor test-integration-kargo
make integration-cluster-down
```

The cluster has its own kubeconfig, `bin/integration.kubeconfig`. The tests use another cluster if you set `SARTOR_INTEGRATION_KUBECONFIG` and run `up.sh` and `go test` directly; without the variable they are skipped. Only use a cluster without anything of value. Its pods have to reach the ports 18080, 18443 and 18444 of the machine that runs the tests, and its nodes need the images `sartor-server:integration` and `sartor-agent:integration`.

`up.sh sartor` changes the DNS of the test cluster: `slack.com` leads to the fake there. Sartor only trusts the CA of the tests, so it can never reach the real Slack. The part `messages` puts its messages into the database as the server does it, to test what no alert leads to.

The part `metrics` keeps how its alerts went in `bin/integration-records`: every delivery of Alertmanager with its times, the samples of the rules and of the scrapes in Prometheus, and the alerts, signals and events in Sartor. When it fails in CI, they are the artifact `records-metrics` of the run. `TestAlertStory` needs a new installation: Sartor remembers the alerts and changes of a run just before, so the same alert would fire again instead of being new.

`test/integration-env/versions.env` pins all versions. Every Monday the workflow also runs with the newest releases. When only that run fails, a tool changed: update the version, fix what broke, and commit both.

On a local machine, containerd may not report `OOMKilled` while `fs.inotify.max_user_instances` is low, as it is by default (128), and the alert story then ends without an alert. Raise it, for example with `sudo sysctl -w fs.inotify.max_user_instances=1024`.

### Scaling on the Forecast with KEDA

`test/keda` runs the server, the agent and a real KEDA, and `.github/workflows/keda.yml` runs it when the forecast or its trigger changed: for pull requests with the newest KEDA, and on `main` and every week also with the oldest one that is supported. The outages also run with 2.17.0, the first version where Sartor adds a fallback:

| Test | What it tests |
|------|---------------|
| `TestBeforeTheLoad` | Pods start before a load that comes every day, and go away afterwards |
| `TestOutages` | The server, the agent, the metrics, the API server or KEDA is away, a forecast is too old, or a clock is wrong |
| `TestBlockedAndOff` | A NetworkPolicy keeps KEDA from the agent, and the forecast is turned off while the trigger is still there |
| `TestVersions` | An agent or a server from before the forecasts |
| `TestTwoClusters` | Two clusters with the same workloads don't get each other's forecasts |

A workload with the forecast never may have fewer pods than the same workload without it. The past load in Prometheus is made up, and `TestOutages` writes its forecasts to the database, because a real one doesn't change when a test needs it. No Git provider takes part: the test applies the ScaledObject that Sartor would write to Git.

```bash
make keda-clusters KEDA_VERSION=2.21.2
SARTOR_TEST_DATABASE_URL=postgres://postgres@localhost:5432/postgres?sslmode=disable make test-keda KEDA_TEST=TestOutages
make keda-clusters-down
```

The tests use the same ports and namespaces, so run one at a time. `pods.csv` in `bin/keda-artifacts` has the pods of all workloads over time. `TestBlockedAndOff` needs a kernel with `nfnetlink_queue`, with which kind enforces a NetworkPolicy.

### Live Tests

`test/live` is for tests against real accounts. `.github/workflows/live.yml` runs it every night, only on `main`. A failure doesn't block pull requests. **Before a release, start it by hand:** Actions, "Live tests", "Run workflow". The page of the run says for each provider whether it passed, failed or wasn't tested.

Sartor has no provider that needs an account yet, so today only the comparison with the published specifications of incident.io and PagerDuty tests something. They name no licence: never copy anything of them into this repository.

The secrets are in the GitHub environment `live-tests`. Until it exists, the accounts are skipped. The workflow refuses an environment that anything but `main` may use. To create it, in the settings of the repository:

1. Under "Environments", create `live-tests`.
2. Under "Deployment branches and tags", choose "Selected branches and tags", and add one rule: the branch `main`.
3. Leave "Required reviewers" and "Wait timer" off, or the nightly run waits for you.
4. Add the secrets below as environment secrets, not as repository secrets, which every branch can read.

| Account | Secrets |
|---------|---------|
| Slack | `SLACK_BOT_TOKEN`, `SLACK_CHANNEL` |
| Microsoft Teams | `TEAMS_WORKFLOW_URL` |
| Datadog | `DATADOG_SITE`, `DATADOG_API_KEY`, `DATADOG_APP_KEY` |
| incident.io | `INCIDENT_IO_API_KEY` |
| PagerDuty | `PAGERDUTY_API_KEY`, `PAGERDUTY_INTEGRATION_KEY` |

An account without any of its secrets is skipped. One with only some of them fails. Use accounts that are separate from anything in use.

To compare the specifications yourself:

```bash
SARTOR_LIVE_SPECIFICATIONS=1 go test ./test/live/ -run Specifications -count=1 -v
```

### Specific Package

```bash
go test ./internal/recommender/...
go test -v ./internal/metrics/prometheus/...
```

### Generated Queries

`internal/metrics/prometheus/testdata/queries.golden` holds every request the
Prometheus client sends. After an intended query change, regenerate it and
review the diff:

```bash
go test ./internal/metrics/prometheus -run TestClient_GoldenQueries -update
```

Tests that need a metrics backend but not its queries can use the fake source
in `internal/metrics/metricstest`.

### Recorded Results

`internal/controller/testdata` and `internal/server/api/testdata` hold the
results of complete analyses (status, events, metric queries, Git requests) and
the answers of the REST API and MCP. A restructuring must leave them as they
are. After an intended change, regenerate them and review the diff:

```bash
go test ./internal/controller -run Golden -update
go test ./internal/server/api -run Golden -update
```

### With Coverage

```bash
make test-coverage
# Opens coverage.html in browser
```

### Watch Mode (for development)

```bash
# Install ginkgo watch
go install github.com/onsi/ginkgo/v2/ginkgo@latest

# Watch and run tests
ginkgo watch ./internal/recommender/...
```

## Test Types

### Unit Tests

- Test individual functions and methods
- Mock external dependencies
- Fast execution
- No Kubernetes cluster required

Example:

```go
func TestCalculateRecommendation(t *testing.T) {
    calc := NewCalculator()
    result := calc.Calculate(usage, intent)
    assert.Equal(t, expected, result)
}
```

### Integration Tests

- Test controller reconciliation
- Use `envtest` for Kubernetes API
- Test CRD interactions
- Require envtest setup

Example:

```go
var _ = Describe("Tailoring Controller", func() {
    It("Should create Cut on reconciliation", func() {
        tailoring := &Tailoring{...}
        Expect(k8sClient.Create(ctx, tailoring)).Should(Succeed())
        // Verify Cut was created
    })
})
```

## Test Coverage

Current coverage targets:

- **Overall**: >80%
- **Core packages**: >90%
- **Controllers**: >70%

View coverage:

```bash
make test-coverage
```

## Writing Tests

### Best Practices

1. **Use table-driven tests** for multiple scenarios:

```go
tests := []struct {
    name     string
    input    string
    expected string
}{
    {"case1", "input1", "output1"},
    {"case2", "input2", "output2"},
}
for _, tt := range tests {
    t.Run(tt.name, func(t *testing.T) {
        result := Function(tt.input)
        assert.Equal(t, tt.expected, result)
    })
}
```

2. **Test edge cases**:
   - Empty inputs
   - Nil values
   - Boundary conditions
   - Error cases

3. **Use descriptive test names**:
   - `TestFunction_WithValidInput_ReturnsSuccess`
   - `TestFunction_WithNilInput_ReturnsError`

4. **Mock external dependencies**:
   - Use interfaces for testability
   - Create mock implementations
   - Use testify/mock for complex mocks

### Test Utilities

- **testify/assert**: Assertions
- **testify/require**: Assertions that stop test on failure
- **httptest**: HTTP server mocking
- **envtest**: Kubernetes API testing

## Continuous Integration

`.github/workflows/ci.yml` checks every pull request and `main`. Its job "Changes" decides with [`.github/scripts/changes.sh`](.github/scripts/changes.sh) what a change needs, and "CI result" always reports, also when everything else is skipped:

| Change | What runs |
|--------|-----------|
| Only documentation or the skill | The tests that read them |
| Only `ui/` | Lint, types, unit and browser tests, and the image of the UI |
| Only Go tests | Generated files, lint, unit tests and builds |
| Code, or a file that no rule knows | Also the images, the real tools and the security scans, the real cluster if `internal/agent/apply` uses the code, and a cluster with several nodes if it is about emptying nodes |
| `ci.yml`, and the scripts and actions that several workflows share | Everything |

On `main`, CI compares with the last commit that passed. When several commits wait, only the newest is checked, together with the changes of the others. `test/workflows` tests these rules. To see what your branch runs:

```bash
git diff --name-only origin/main... | .github/scripts/changes.sh
```

`images.yml` and `ui.yml` publish the images. Every commit on `main` gets the images of the controller, the server and the agent, and a commit that changes `ui/` that of the UI. Nothing cancels them, and a late run of an older commit doesn't take the tag `main` back.

`security.yml`, `keda.yml` and the other workflows say at their top when they run. The Docker layers, the Git mirror and the compiled Go packages are cached; only runs on `main` may write what `main` reads.

## Debugging Tests

### Verbose Output

```bash
go test -v ./...
```

### Run Specific Test

```bash
go test -v -run TestSpecificFunction ./...
```

### Debug with Delve

```bash
dlv test ./internal/recommender/
(dlv) break TestFunction
(dlv) continue
```

## Performance Tests

For performance-critical code:

```go
func BenchmarkCalculate(b *testing.B) {
    for i := 0; i < b.N; i++ {
        Calculate(input)
    }
}
```

Run benchmarks:

```bash
go test -bench=. -benchmem ./...
```

## Test Data

- Use fixtures in `testdata/` directory
- Keep test data minimal and focused
- Use YAML files for complex test cases
- Invent names, addresses and tokens. `test/fixtures` refuses what looks real: use `example.com`, names such as `Example User`, and tokens that say that they are examples

## Troubleshooting

### Tests Fail Locally But Pass in CI

- Check Go version matches CI
- Ensure all dependencies are installed
- Run `go mod tidy`

### envtest Issues

```bash
# Reinstall envtest
make setup-envtest

# Check Kubernetes version
echo $ENVTEST_K8S_VERSION
```

### Flaky Tests

- Add retries for network-dependent tests
- Use deterministic test data
- Avoid time-dependent logic without mocking

## Resources

- [Go Testing Package](https://pkg.go.dev/testing)
- [testify Documentation](https://github.com/stretchr/testify)
- [Ginkgo Documentation](https://onsi.github.io/ginkgo/)
- [envtest Guide](https://book.kubebuilder.io/reference/envtest.html)
