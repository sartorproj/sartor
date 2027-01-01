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
	"time"

	"github.com/go-logr/logr"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/signin"
)

// signInFlags say whether people can sign in.
type signInFlags struct{ config, secrets string }

func (f *signInFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.config, "sign-in-config", "",
		"Let people sign in with the identity providers in this YAML file, which docs/sign-in.md describes. "+
			"Every request needs a session, a personal token or an API key then. It needs a database. "+
			"The server uses changes of the file and of the secrets without a restart.")
	fs.StringVar(&f.secrets, "sign-in-secrets", "",
		"The directory with the secrets for --sign-in-config, each in a file: "+signin.CookieKeyFile+
			", the client secrets and, only when nobody can sign in as admin, "+signin.RecoveryKeyFile+".")
}

// start returns nil without --sign-in-config.
func (f *signInFlags) start(db *database.DB, log *audit.Log, logger logr.Logger) (*signin.Service, error) {
	switch {
	case f.config == "" && f.secrets == "":
		return nil, nil
	case f.config == "" || f.secrets == "":
		return nil, errors.New("--sign-in-config and --sign-in-secrets need each other")
	case db == nil:
		return nil, fmt.Errorf("--sign-in-config needs a database: set %s", database.URLVariable)
	}
	return signin.New(signin.Options{File: f.config, Dir: f.secrets, DB: db, Audit: log, Log: logger})
}

// watchSignIn uses new settings of the sign-in, and records them, until ctx is done. people can be nil.
func watchSignIn(ctx context.Context, people *signin.Service, db *database.DB, settings func() map[string]any) {
	if !people.Configured() {
		return
	}
	people.Run(ctx, func(ctx context.Context) {
		if err := recordSettings(ctx, db, settings()); err != nil {
			setupLog.Error(err, "Could not record the new settings of the sign-in")
		}
	})
}

const signInCommand = "sign-in"

const signInUsage = `Check the settings of the sign-in without starting a server.

  server sign-in check --sign-in-config FILE --sign-in-secrets DIR

"check" reads the same files as the server, and needs no database. It fails when the server
wouldn't start with them, or when an identity provider has another issuer than in the settings.
An identity provider that doesn't answer is only a warning. No secret is printed.
`

func runSignIn(ctx context.Context, args []string, errOut io.Writer) int {
	return exitCode(checkSignIn(ctx, args, errOut), errOut)
}

func checkSignIn(ctx context.Context, args []string, errOut io.Writer) error {
	fs := newCommand(signInCommand, signInUsage, errOut)
	var files signInFlags
	files.bind(fs)
	command, args := subcommand(args)
	if command != "check" {
		return noSuchCommand(fs, command)
	}
	if _, err := parseCommand(fs, args, 0); err != nil {
		return err
	}
	if files.config == "" || files.secrets == "" {
		return errors.New("--sign-in-config and --sign-in-secrets are needed")
	}
	warnings, err := signin.Check(ctx, files.config, files.secrets)
	if err != nil {
		return err
	}
	for _, w := range warnings {
		_, _ = fmt.Fprintln(errOut, "Warning:", w)
	}
	_, err = fmt.Fprintln(errOut, "The server can start with these settings")
	return err
}

const sessionsCommand = "sessions"

const sessionsUsage = `Manage the sessions of people in the database of ` + database.URLVariable + `.

  server sessions end-all [--restored [--force]]

"end-all" ends all sessions and personal tokens. Use it after the database was restored from
a backup, which can have some that were ended since. Approvals that weren't used yet don't
count any more. API keys stay valid.

Add --restored then. It also removes everybody from the groups that an identity provider sent over
SCIM, because the backup can have people who have left. Let the provider send everything again.
If the server has handled this restore already, the groups stay as they are, because the provider
can have sent them since. Add --force to remove everybody from them anyway.
`

func runSessions(ctx context.Context, args []string, url string, errOut io.Writer) int {
	return exitCode(sessions(ctx, args, url, errOut), errOut)
}

func sessions(ctx context.Context, args []string, url string, errOut io.Writer) error {
	fs := newCommand(sessionsCommand, sessionsUsage, errOut)
	restored := fs.Bool("restored", false, "The database was restored from a backup.")
	force := fs.Bool("force", false,
		"With --restored, remove everybody from the groups also if this restore was handled already.")
	command, args := subcommand(args)
	if command != "end-all" {
		return noSuchCommand(fs, command)
	}
	if _, err := parseCommand(fs, args, 0); err != nil {
		return err
	}
	if *force && !*restored {
		return errors.New("--force needs --restored")
	}
	return withDatabase(ctx, url, func(ctx context.Context, db *database.DB) (err error) {
		by := actor.Actor{Kind: actor.System, Name: "server sessions", Origin: actor.OriginCommand}
		var ended, tokens int64
		var handled *time.Time
		if *restored && !*force {
			ended, tokens, handled, err = signin.EndAllRestored(ctx, db, by)
		} else {
			ended, tokens, err = signin.EndAll(ctx, db, by, *restored)
		}
		if err != nil {
			return err
		}
		said := fmt.Sprintf("Ended %d sessions and %d personal tokens\n", ended, tokens)
		if handled != nil {
			said += fmt.Sprintf("The groups from SCIM stay as they are, because a restore was handled already at %s. "+
				"If the database was restored again after that, or to remove everybody from the groups anyway, "+
				"run it with --restored --force\n", handled.UTC().Format(time.RFC3339))
		}
		_, err = fmt.Fprint(errOut, said)
		return err
	})
}
