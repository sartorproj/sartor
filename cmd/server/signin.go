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

const sessionsCommand = "sessions"

const sessionsUsage = `Manage the sessions of people in the database of ` + database.URLVariable + `.

  server sessions end-all

"end-all" ends all sessions and personal tokens. Use it after the database was restored from
a backup, which can have some that were ended since. API keys stay valid.
`

func runSessions(ctx context.Context, args []string, url string, errOut io.Writer) int {
	return exitCode(sessions(ctx, args, url, errOut), errOut)
}

func sessions(ctx context.Context, args []string, url string, errOut io.Writer) error {
	fs := newCommand(sessionsCommand, sessionsUsage, errOut)
	command, args := subcommand(args)
	if command != "end-all" {
		return noSuchCommand(fs, command)
	}
	if _, err := parseCommand(fs, args, 0); err != nil {
		return err
	}
	return withDatabase(ctx, url, func(ctx context.Context, db *database.DB) error {
		by := actor.Actor{Kind: actor.System, Name: "server sessions", Origin: actor.OriginCommand}
		ended, tokens, err := signin.EndAll(ctx, db, by)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(errOut, "Ended %d sessions and %d personal tokens\n", ended, tokens)
		return err
	})
}
