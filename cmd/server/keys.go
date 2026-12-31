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
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/go-logr/logr"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
)

// keysCommand manages the API keys in the database. It is a command and not part
// of the API, so that the first key can be made without having one.
const keysCommand = "keys"

const keysUsage = `Manage the API keys in the database of ` + database.URLVariable + `.

  server keys create --name NAME [--role viewer|operator|admin] [--expires-in 90d]
                     [--cluster NAME]... [--namespace NAME]...
  server keys list
  server keys revoke ID [--allow-no-admin]
  server keys setup --secret NAMESPACE/NAME [--name ui] [--expires-in 90d] [--renew-before 30d] [--timeout 5m]
  server keys setup --revoke [--name ui] [--timeout 5m]

In the names of clusters and namespaces, * stands for any characters. A key is for the given
namespaces in each of the given clusters.

"setup" is for the UI. It waits for the database and writes a key with the role viewer to a
Secret, as "` + uiKeyField + `". Repeat it regularly: it replaces the key when it expires within
--renew-before, and revokes the one before when the new one is used and the old one no longer is.
The UI has to read the Secret again for that. The key is never printed. When the UI needs no key
any more, stop repeating it, and --revoke revokes all keys that it made.
`

// keysActor is who uses the command, which can't tell who runs it.
var keysActor = actor.Actor{Kind: actor.System, Name: "server keys", Origin: actor.OriginCommand}

// commandTimeout is for the commands that use the database.
const commandTimeout = 30 * time.Second

// errUsage means that the command line was wrong and that this was said already.
var errUsage = errors.New("usage")

// runKeys runs the command and returns the exit code of the process. The key
// that was created is the only thing it writes to out besides the list.
func runKeys(ctx context.Context, args []string, url string, kube kubeClient, out, errOut io.Writer) int {
	return exitCode(keys(ctx, args, url, kube, out, errOut), errOut)
}

func exitCode(err error, errOut io.Writer) int {
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		return 2
	case err != nil:
		_, _ = fmt.Fprintln(errOut, "Error:", err)
		return 1
	}
	return 0
}

func keys(ctx context.Context, args []string, url string, kube kubeClient, out, errOut io.Writer) error {
	fs := newCommand(keysCommand, keysUsage, errOut)
	command, args := subcommand(args)
	var ui uiKeyFlags
	key := apikey.Key{Role: access.Viewer, CreatedBy: keysActor}
	lifetime := 90 * 24 * time.Hour
	positional, anyway := 0, false
	switch command {
	case commandCreate:
		fs.StringVar(&key.Name, "name", "", "")
		fs.Func("role", "", func(value string) (err error) {
			key.Role, err = apikey.ParseRole(value)
			return err
		})
		fs.Func("cluster", "", func(value string) error {
			key.Clusters = append(key.Clusters, value)
			return nil
		})
		fs.Func("namespace", "", func(value string) error {
			key.Namespaces = append(key.Namespaces, value)
			return nil
		})
		fs.Func("expires-in", "", func(value string) (err error) {
			lifetime, err = parseLifetime(value)
			return err
		})
	case commandSetup:
		key.CreatedBy = uiKeyActor
		fs.StringVar(&key.Name, "name", "ui", "")
		fs.Func("expires-in", "", func(value string) (err error) {
			lifetime, err = parseLifetime(value)
			return err
		})
		ui.bind(fs)
	case commandRevoke:
		positional = 1
		fs.BoolVar(&anyway, "allow-no-admin", false, "")
	case "list":
	default:
		return noSuchCommand(fs, command)
	}
	id, err := parseCommand(fs, args, positional)
	if err != nil {
		return err
	}

	if command == commandSetup {
		return ui.run(ctx, url, key, lifetime, kube, errOut)
	}
	return withDatabase(ctx, url, func(ctx context.Context, db *database.DB) error {
		store := apikey.NewStore(db)
		switch command {
		case commandCreate:
			return createKey(ctx, store, key, lifetime, out, errOut)
		case commandRevoke:
			revoke := store.Revoke
			if anyway {
				revoke = store.RevokeAnyway
			}
			err := revoke(ctx, id, keysActor)
			if errors.Is(err, apikey.ErrLastAdmin) {
				return fmt.Errorf("%s is the last key in the database with the role admin for all clusters, "+
					"so nothing was revoked. Create another one first with: server keys create --name NAME --role admin. "+
					"Or revoke it anyway with: server keys revoke %s --allow-no-admin", id, id)
			}
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(errOut, "Revoked", id)
			return err
		default:
			return listKeys(ctx, store, out)
		}
	})
}

// withDatabase runs a command that needs the database.
func withDatabase(ctx context.Context, url string, fn func(context.Context, *database.DB) error) error {
	if url == "" {
		return errors.New(database.URLVariable + " is not set")
	}
	db, err := database.Open(url)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	if err := db.PrepareOnce(ctx, logr.Discard()); err != nil {
		return err
	}
	return fn(ctx, db)
}

func createKey(
	ctx context.Context, store *apikey.Store, key apikey.Key, lifetime time.Duration, out, errOut io.Writer,
) error {
	first, err := store.Any(ctx)
	if err != nil {
		return err
	}
	first = !first
	token, created, err := store.Create(ctx, key, lifetime)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, token); err != nil {
		// Nobody has seen the key, so nobody would revoke it.
		return errors.Join(err, store.RevokeAnyway(ctx, created.ID, keysActor))
	}
	_, _ = fmt.Fprintf(errOut, "Created key %s with the role %s, valid until %s. It is shown only this once.\n",
		created.ID, created.Role, created.ExpiresAt.UTC().Format(time.RFC3339))
	if first {
		_, _ = fmt.Fprintln(errOut, "It is the first key in the database: from now on every request needs an API key.")
	}
	return nil
}

func listKeys(ctx context.Context, store *apikey.Store, out io.Writer) error {
	list, err := store.List(ctx)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tNAME\tROLE\tCLUSTERS\tNAMESPACES\tSTATE\tEXPIRES\tLAST USED")
	for _, k := range list {
		clusters, namespaces, state, used := "all", "all", "active", "never"
		if k.Clusters != nil {
			clusters = strings.Join(k.Clusters, ",")
		}
		if k.Namespaces != nil {
			namespaces = strings.Join(k.Namespaces, ",")
		}
		switch {
		case k.RevokedAt != nil:
			state = "revoked"
		case !k.ExpiresAt.After(time.Now()):
			state = "expired"
		}
		if k.LastUsedAt != nil {
			used = k.LastUsedAt.UTC().Format(time.RFC3339)
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			k.ID, k.Name, k.Role, clusters, namespaces, state, k.ExpiresAt.UTC().Format(time.RFC3339), used)
	}
	return w.Flush()
}

// parseLifetime reads a duration that can also be in days, such as 90d.
func parseLifetime(value string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(value, "d"); ok {
		n, err := strconv.ParseUint(days, 10, 16)
		if err != nil {
			return 0, errors.New("use a number of days such as 90d, or hours such as 12h")
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	return time.ParseDuration(value)
}
