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

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/database"
)

// keysCommand manages the API keys in the database. It is a command and not part
// of the API, so that the first key can be made without having one.
const keysCommand = "keys"

const keysUsage = `Manage the API keys in the database of ` + database.URLVariable + `.

  server keys create --name NAME [--role viewer|operator|admin] [--expires-in 90d] [--cluster NAME]...
  server keys list
  server keys revoke ID
`

const keysTimeout = 30 * time.Second

// errKeysUsage means that the command line was wrong and that this was said already.
var errKeysUsage = errors.New("usage")

// runKeys runs the command and returns the exit code of the process. The key
// that was created is the only thing it writes to out besides the list.
func runKeys(ctx context.Context, args []string, url string, out, errOut io.Writer) int {
	err := keys(ctx, args, url, out, errOut)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errKeysUsage):
		return 2
	case err != nil:
		_, _ = fmt.Fprintln(errOut, "Error:", err)
		return 1
	}
	return 0
}

func keys(ctx context.Context, args []string, url string, out, errOut io.Writer) error {
	fs := flag.NewFlagSet(keysCommand, flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() {
		_, _ = fmt.Fprint(errOut, keysUsage)
	}
	command := ""
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}
	key := apikey.Key{
		Role: apikey.Viewer,
		// The command can't tell who runs it.
		CreatedBy: actor.Actor{Kind: actor.System, Name: "server keys", Origin: "command"},
	}
	lifetime := 90 * 24 * time.Hour
	positional := 0
	switch command {
	case "create":
		fs.StringVar(&key.Name, "name", "", "")
		fs.Func("role", "", func(value string) (err error) {
			key.Role, err = apikey.ParseRole(value)
			return err
		})
		fs.Func("cluster", "", func(value string) error {
			key.Clusters = append(key.Clusters, value)
			return nil
		})
		fs.Func("expires-in", "", func(value string) (err error) {
			lifetime, err = parseLifetime(value)
			return err
		})
	case "revoke":
		positional = 1
	case "list":
	case "help", "-h", "-help", "--help":
		fs.Usage()
		return flag.ErrHelp
	default:
		fs.Usage()
		return errKeysUsage
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errKeysUsage
	}
	if fs.NArg() != positional {
		fs.Usage()
		return errKeysUsage
	}

	if url == "" {
		return errors.New(database.URLVariable + " is not set")
	}
	db, err := database.Open(url)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, keysTimeout)
	defer cancel()
	if err := db.PrepareOnce(ctx, logr.Discard()); err != nil {
		return err
	}
	store := apikey.NewStore(db)
	switch command {
	case "create":
		return createKey(ctx, store, key, lifetime, out, errOut)
	case "revoke":
		if err := store.Revoke(ctx, fs.Arg(0)); err != nil {
			return err
		}
		_, err := fmt.Fprintln(errOut, "Revoked", fs.Arg(0))
		return err
	default:
		return listKeys(ctx, store, out)
	}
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
		return errors.Join(err, store.Revoke(ctx, created.ID))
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
	_, _ = fmt.Fprintln(w, "ID\tNAME\tROLE\tCLUSTERS\tSTATE\tEXPIRES\tLAST USED")
	for _, k := range list {
		clusters, state, used := "all", "active", "never"
		if k.Clusters != nil {
			clusters = strings.Join(k.Clusters, ",")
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
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			k.ID, k.Name, k.Role, clusters, state, k.ExpiresAt.UTC().Format(time.RFC3339), used)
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
