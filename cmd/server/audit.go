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
	"maps"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/signin"
)

// minAuditRetention keeps a mistake in the unit from deleting nearly everything.
const minAuditRetention = 24 * time.Hour

// auditFlags say what is kept about who did what.
type auditFlags struct {
	keep           lifetime
	stdout         bool
	trustedProxies int
}

func (f *auditFlags) bind(fs *flag.FlagSet) {
	f.keep = lifetime(400 * 24 * time.Hour)
	fs.Var(&f.keep, "audit-retention",
		"How long events are kept in the audit log, in days such as 400d or hours such as 9600h, at least 1d. "+
			"0 keeps them forever.")
	fs.BoolVar(&f.stdout, "audit-log-stdout", false,
		"Also print each event of the audit log to the standard output, as one line of JSON. "+
			"The servers that share a database should all have the same value.")
	fs.IntVar(&f.trustedProxies, "trusted-proxies", 0,
		"How many proxies in front of the server add to the header X-Forwarded-For. The audit log takes the address "+
			"of a request from there. With 0, it has the address that connected to the server.")
}

func (f *auditFlags) check() error {
	switch keep := time.Duration(f.keep); {
	case f.trustedProxies < 0:
		return errors.New("--trusted-proxies must not be negative")
	case keep != 0 && keep < minAuditRetention:
		return errors.New("--audit-retention must be at least 1d, or 0 to keep everything")
	}
	return nil
}

func (f *auditFlags) jobs(stdout io.Writer) []jobs.Kind {
	// The job also runs without --audit-log-stdout, for the events of another server.
	kinds := []jobs.Kind{audit.Output(stdout)}
	if f.keep != 0 {
		kinds = append(kinds, audit.Prune(time.Duration(f.keep)))
	}
	return kinds
}

// start saves what the servers share, and records when options are others than before.
func (f *auditFlags) start(ctx context.Context, db *database.DB, log *audit.Log, options map[string]any) error {
	if err := log.SetOutput(ctx, f.stdout); err != nil {
		return err
	}
	return recordSettings(ctx, db, options)
}

func recordSettings(ctx context.Context, db *database.DB, options map[string]any) error {
	return db.InTx(ctx, func(tx pgx.Tx) error { return audit.RecordSettings(ctx, tx, options) })
}

// withSignIn adds what the file of --sign-in-config says to options. people can be nil.
func withSignIn(options map[string]any, people *signin.Service) map[string]any {
	if people != nil {
		maps.Copy(options, people.Settings())
	}
	return options
}

// setOptions returns the options that were given, which are those that somebody decided.
func setOptions(fs *flag.FlagSet) map[string]any {
	options := map[string]any{}
	fs.Visit(func(f *flag.Flag) {
		if !strings.HasPrefix(f.Name, "zap-") {
			options["--"+f.Name] = f.Value.String()
		}
	})
	return options
}

// lifetime is a flag that can be in days.
type lifetime time.Duration

func (l *lifetime) String() string {
	d := time.Duration(*l)
	if d%(24*time.Hour) == 0 && d != 0 {
		return fmt.Sprintf("%dd", d/(24*time.Hour))
	}
	return d.String()
}

func (l *lifetime) Set(value string) error {
	d, err := parseLifetime(value)
	if err != nil {
		return err
	}
	if d < 0 {
		return errors.New("it must not be negative")
	}
	*l = lifetime(d)
	return nil
}
