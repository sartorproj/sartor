/*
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
*/

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/pki"
)

const (
	clustersCommand = "clusters"
	agentCACommand  = "agent-ca"
)

// Commands below these and keysCommand.
const (
	commandCreate  = "create"
	commandMetrics = "metrics"
	commandRevoke  = "revoke"
	commandSetup   = "setup"
)

const clustersUsage = `Manage the clusters with an agent in the database of ` + database.URLVariable + `.

  server clusters create NAME
  server clusters token NAME [--expires-in 1h] [--replace]
  server clusters setup NAME --ca-dir DIR --token-secret NAMESPACE/NAME [--expires-in 24h] [--timeout 5m]
  server clusters metrics NAME [--source auto|agent|central] [--label VALUE]
  server clusters list
  server clusters revoke NAME
  server clusters remove NAME

"token" prints a bootstrap token, with which an agent registers the cluster once.
With --replace it may be another cluster than the one that has the name now.
"setup" does the same for an agent that is installed together with the server. It
waits for the database, creates the cluster if it is missing, and writes a token
and the hash of the certificate authority to a Secret, as "token" and "ca-hash".
It can be repeated: it changes nothing if the cluster is registered, if its
certificate or tokens were revoked, or if the Secret has a token that can be used.
"metrics" sets where the usage of the workloads is read from: from a metrics
backend that the agent reaches, or from the central one of the Atelier. "auto" is
the agent if it has a backend, and else the central one. --label is the value of
the cluster label in the central metrics, if it isn't the name of the cluster.
"revoke" makes the certificate and the tokens of the agent useless.
"remove" also forgets what the agent sent. The history of the cluster stays.
`

func runClusters(ctx context.Context, args []string, url string, kube kubeClient, out, errOut io.Writer) int {
	return exitCode(manageClusters(ctx, args, url, kube, out, errOut), errOut)
}

func manageClusters(ctx context.Context, args []string, url string, kube kubeClient, out, errOut io.Writer) error {
	fs := newCommand(clustersCommand, clustersUsage, errOut)
	command, args := subcommand(args)
	lifetime, replaces, named := time.Hour, false, 1
	expiresIn := func(value string) (err error) {
		lifetime, err = parseLifetime(value)
		return err
	}
	var setup setupFlags
	var source *clusters.MetricsSource
	var label *string
	switch command {
	case commandMetrics:
		fs.Func("source", "", func(value string) error {
			source = new(clusters.MetricsSource(value))
			if !source.Valid() {
				return errors.New("must be auto, agent or central")
			}
			return nil
		})
		fs.Func("label", "", func(value string) error { label = &value; return nil })
	case commandSetup:
		lifetime = 24 * time.Hour // The agent may start much later.
		fs.Func("expires-in", "", expiresIn)
		setup.bind(fs)
	case "token":
		fs.BoolVar(&replaces, "replace", false, "")
		fs.Func("expires-in", "", expiresIn)
	case commandCreate, commandRevoke, "remove":
	case "list":
		named = 0
	default:
		return noSuchCommand(fs, command)
	}
	name, err := parseCommand(fs, args, named)
	if err != nil {
		return err
	}
	// The command can't tell who runs it.
	by := actor.Actor{Kind: actor.System, Name: "server clusters", Origin: actor.OriginCommand}
	if command == commandSetup {
		return setup.run(ctx, url, name, by, lifetime, kube, errOut)
	}
	return withDatabase(ctx, url, func(ctx context.Context, db *database.DB) error {
		store := clusters.NewStore(db)
		done := ""
		switch command {
		case commandCreate:
			done, err = "Created the cluster "+name, store.Create(ctx, name, by)
		case "token":
			return createToken(ctx, store, name, by, replaces, lifetime, out, errOut)
		case commandMetrics:
			if source == nil && label == nil {
				return errors.New("set --source, --label or both")
			}
			done, err = "Changed the metrics source of the cluster "+name, store.SetMetrics(ctx, name, source, label, by)
		case commandRevoke:
			done, err = "Revoked the certificate and the tokens of the cluster "+name, store.Revoke(ctx, name, by)
		case "remove":
			done, err = "Removed the cluster "+name, store.Remove(ctx, name, by)
		default:
			return listClusters(ctx, store, out)
		}
		if err == nil {
			_, err = fmt.Fprintln(errOut, done)
		}
		return err
	})
}

func createToken(
	ctx context.Context, store *clusters.Store, name string, by actor.Actor, replaces bool,
	lifetime time.Duration, out, errOut io.Writer,
) error {
	token, expires, err := store.CreateToken(ctx, name, by, replaces, lifetime)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, token); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(errOut,
		"Created a bootstrap token for the cluster %s. It can be used once, until %s, and is shown only now.\n",
		name, expires.UTC().Format(time.RFC3339))
	return nil
}

func listClusters(ctx context.Context, store *clusters.Store, out io.Writer) error {
	list, err := store.List(ctx, access.Everything())
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "NAME\tSTATE\tVERSION\tLAST SEEN\tCERTIFICATE EXPIRES\tOBJECTS\tMETRICS\tPROBLEM")
	for _, c := range list {
		problem := ""
		if len(c.Problems) > 0 {
			problem = c.Problems[0].Message
			if more := len(c.Problems) - 1; more > 0 {
				problem += fmt.Sprintf(" (and %d more)", more)
			}
		}
		source := string(clusters.MetricsOf(c.Metrics.Source, c.Capabilities))
		if c.Metrics.Error != "" {
			source += " (failing)"
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
			c.Name, c.State(time.Now()), c.Version, timeOrNone(c.LastSeenAt), timeOrNone(c.CertificateExpiresAt),
			c.Objects, source, problem)
	}
	return w.Flush()
}

func timeOrNone(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

const agentCAUsage = `Manage the certificate authority for the connections of the agents.

  server agent-ca create --dir DIR | --secret NAMESPACE/NAME
  server agent-ca hash --dir DIR | --secret NAMESPACE/NAME

"create" writes a new one to an existing directory or to a Secret,
as ` + pki.CertificateFile + ` and ` + pki.KeyFile + `. It never replaces one. With --secret it can be repeated.
Both print the hash that agents need for --server-ca-hash.
`

func runAgentCA(ctx context.Context, args []string, kube kubeClient, out, errOut io.Writer) int {
	return exitCode(manageAgentCA(ctx, args, kube, out, errOut), errOut)
}

func manageAgentCA(ctx context.Context, args []string, kube kubeClient, out, errOut io.Writer) error {
	fs := newCommand(agentCACommand, agentCAUsage, errOut)
	dir := fs.String("dir", "", "")
	var secret secretName
	fs.Var(&secret, "secret", "")
	command, args := subcommand(args)
	open := pki.LoadAuthority
	switch command {
	case commandCreate:
		open = pki.CreateAuthority
	case "hash":
	default:
		return noSuchCommand(fs, command)
	}
	if _, err := parseCommand(fs, args, 0); err != nil {
		return err
	}
	var (
		authority *pki.Authority
		err       error
	)
	switch {
	case (*dir == "") == (secret.Name == ""):
		return errors.New("either --dir or --secret is needed")
	case *dir != "":
		authority, err = open(*dir)
	default:
		authority, err = authorityInSecret(ctx, kube, secret, command == commandCreate)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, authority.Pin())
	return err
}

func newCommand(name, usage string, errOut io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() { _, _ = fmt.Fprint(errOut, usage) }
	return fs
}

func subcommand(args []string) (name string, rest []string) {
	if len(args) == 0 {
		return "", nil
	}
	return args[0], args[1:]
}

func noSuchCommand(fs *flag.FlagSet, command string) error {
	fs.Usage()
	switch command {
	case "help", "-h", "-help", "--help":
		return flag.ErrHelp
	}
	return errUsage
}

// parseCommand reads the flags, which can also be behind the name.
func parseCommand(fs *flag.FlagSet, args []string, names int) (name string, err error) {
	var found []string
	for {
		if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
			return "", err
		} else if err != nil {
			return "", errUsage
		}
		if fs.NArg() == 0 {
			break
		}
		found, args = append(found, fs.Arg(0)), fs.Args()[1:]
	}
	if len(found) != names {
		fs.Usage()
		return "", errUsage
	}
	if names == 0 {
		return "", nil
	}
	return found[0], nil
}
