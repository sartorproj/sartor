# Developing integrations

Sartor works with other services through a few small interfaces. This page is for those who add a service in Go. None of the interfaces can change a workload, and none has a method that changes something in a service, besides posting a message.

| What | Interface | Set up in | Registered in |
|------|-----------|-----------|---------------|
| Messages | `integration.Messenger` | The environment of the server | `internal/integration/all` |
| Alerts and incidents | `integration.Receiver`, and `integration.Refresher` if the service can be asked | The environment of the server | `internal/integration/all` |
| Sending alerts on | `integration.Forwarder`, and `integration.StateReader` if the service can say whether an alert still fires | The environment of the server | `internal/integration/all` |
| Logs | `integration.LogReader` | The environment of the server | `internal/integration/all` |
| Metrics | `metrics.Source` | The Atelier | `internal/metrics/factory` |

## Messages, alerts and logs

A provider is a package below `internal/integration` with one exported variable. One provider can be for several of these.

```go
package example

var Provider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "example", Name: "Example",
		Kinds:   []integration.Kind{integration.Messaging},
		DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/example.md",
		Settings: []integration.Setting{
			{Variable: "SARTOR_EXAMPLE_TOKEN", Secret: true, Required: true, Help: "The token of the app"},
			{Variable: "SARTOR_EXAMPLE_CHANNEL", Required: true, Help: "The id of the channel for messages"},
		},
		Rights: []string{"messages:write"},
	},
	New: func(env integration.Env, deps integration.Deps) (integration.Instance, error) {
		return newClient(env, deps)
	},
}
```

1. **Register it** in a file of its own, `internal/integration/all/example.go`:

   ```go
   func init() { integration.Register(example.Provider) }
   ```

   The server then reads its settings, checks it once an hour, and shows it in `/api/v2/integrations`. It is off until all required settings are there.

2. **Send every request with `deps.HTTP`.** It refuses [networks that can't be reached](webhooks.md#where-webhooks-can-be-sent-to), doesn't follow redirects, and limits the size of an answer. Pass the answer through `integration.Answered`, so that errors mean the same everywhere.

3. **List what is going on** if the service can: implement `integration.Poller`, with a page for each call. Leave out what can't be read and count it in `Unreadable`, so that it doesn't stop what comes after it. `hosted.Pages` does that for what is too large. The server decides when to ask, remembers where to go on, and stores what comes like deliveries. Then a webhook isn't necessary: mark the settings of which one is enough with `Alternative`, and say in `Receives` whether deliveries are accepted.

4. **Keep nothing and repeat nothing.** Those who use a provider decide what to store, what to send and when to try again.

5. **Never quote** a credential, a setting or an answer in an error. People see errors in the API.

6. **Return `false` from `CanCheck`** if there is nothing to ask, for example when alerts are received without a token for the API of the service, or when a check could only post a message. The integration counts as connected once something arrives or is sent. Who stores a delivery calls `checks.Signal` or `checks.Delivered` in the same transaction.

### Tests

`integrationtest.Run` checks what every provider has to do right: settings, failures of the service, limits, signatures, escaping and more.

```go
func TestProvider(t *testing.T) {
	integrationtest.Run(t, integrationtest.Case{
		Provider: Provider,
		Settings: map[string]string{"SARTOR_EXAMPLE_TOKEN": "invented-token", "SARTOR_EXAMPLE_CHANNEL": "C1"},
		Service:  service(), // an http.Handler that answers like the real service
		Messaging: &integrationtest.Messaging{ /* … */ },
	})
}
```

`suite_test.go` in that package has a complete example with all kinds. Tests never reach the real service. Fixtures in `testdata` have to be invented, with hosts such as `example.com`: a test refuses tokens, addresses and hosts that look real.

## Metrics

A source of metrics is a package below `internal/metrics` that implements `metrics.Source`. What it can't provide returns `metrics.ErrNotSupported`, and is shown as unknown. An error must never look like an empty answer.

Add a `Backend` in a file of its own in `internal/metrics/factory`, add it to `backends`, and to `suites` in `suite_test.go`, which runs `metricstest.RunSource` for it. The type also has to be allowed in `spec.metricsSource.type` of the Atelier.
