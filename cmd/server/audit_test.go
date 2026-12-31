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
	"flag"
	"io"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

func auditFlagsOf(args ...string) (*auditFlags, *flag.FlagSet, error) {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.String("zap-log-level", "", "")
	f := &auditFlags{}
	f.bind(fs)
	if err := fs.Parse(args); err != nil {
		return nil, nil, err
	}
	return f, fs, f.check()
}

func TestAuditFlags(t *testing.T) {
	for value, want := range map[string]time.Duration{"400d": 9600 * time.Hour, "1d": 24 * time.Hour,
		"36h": 36 * time.Hour, "0": 0, "0d": 0} {
		f, _, err := auditFlagsOf("--audit-retention", value)
		require.NoError(t, err, value)
		assert.Equal(t, want, time.Duration(f.keep), value)
		again := lifetime(0)
		require.NoError(t, again.Set(f.keep.String()))
		assert.Equal(t, f.keep, again, "what is shown can be used")
	}
	for _, args := range [][]string{
		{"--audit-retention=1h"}, {"--audit-retention=-1d"}, {"--audit-retention=-5h"}, {"--audit-retention=400"},
		{"--audit-retention=soon"}, {"--audit-retention="},
		{"--audit-retention=99999999999d"}, {"--trusted-proxies=-1"}, {"--audit-log-stdout=maybe"},
	} {
		_, _, err := auditFlagsOf(args...)
		require.Error(t, err, args)
	}
	f, _, err := auditFlagsOf()
	require.NoError(t, err)
	assert.Equal(t, auditFlags{keep: lifetime(400 * 24 * time.Hour)}, *f)
	assert.Len(t, f.jobs(io.Discard), 2)
	f.keep = 0
	assert.Len(t, f.jobs(io.Discard), 1, "nothing is deleted")
}

func TestAuditFlags_Start(t *testing.T) {
	db := databasetest.New(t)
	log := audit.NewLog(db, "home", logr.Discard())
	start := func(args ...string) []audit.Event {
		t.Helper()
		f, fs, err := auditFlagsOf(args...)
		require.NoError(t, err)
		require.NoError(t, f.start(t.Context(), db, log, setOptions(fs)))
		events, err := log.Events(t.Context(), audit.Query{Scope: access.Everything(), Action: string(audit.SettingsUpdate),
			Limit: 10})
		require.NoError(t, err)
		return events
	}
	assert.Empty(t, start("--trusted-proxies=1"), "nobody knows what it was before")
	assert.Empty(t, start("--trusted-proxies=1", "--zap-log-level=debug"))
	events := start("--audit-retention=30d", "--audit-log-stdout")
	require.Len(t, events, 1)
	assert.ElementsMatch(t, []audit.Change{
		{Field: "--audit-log-stdout", To: "true"}, {Field: "--audit-retention", To: "30d"},
		{Field: "--trusted-proxies", From: "1"},
	}, events[0].Changes)
	assert.Equal(t, actor.System, events[0].Actor.Kind)

	closed, err := database.Open(databasetest.URL(t))
	require.NoError(t, err)
	closed.Close()
	f, fs, err := auditFlagsOf()
	require.NoError(t, err)
	require.Error(t, f.start(t.Context(), closed, audit.NewLog(closed, "home", logr.Discard()), setOptions(fs)))
}
