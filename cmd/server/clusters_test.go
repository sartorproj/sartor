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
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/pki"
)

func noKube() (client.Client, error) { return nil, errors.New("there is no cluster") }

func command(run func(out, errOut io.Writer) int) (code int, out, errOut string) {
	var stdout, stderr bytes.Buffer
	code = run(&stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestClusters(t *testing.T) {
	url := databasetest.URL(t)
	do := func(args ...string) (code int, out, errOut string) {
		return command(func(out, errOut io.Writer) int { return runClusters(t.Context(), args, url, noKube, out, errOut) })
	}
	code, out, errOut := do("create", "shop")
	require.Zero(t, code, errOut)
	assert.Empty(t, out)
	assert.Contains(t, errOut, "Created the cluster shop")
	code, _, errOut = do("create", "shop")
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "already there")

	code, out, errOut = do("token", "shop", "--expires-in", "2d", "--replace")
	require.Zero(t, code, errOut)
	token := strings.TrimSpace(out)
	assert.True(t, strings.HasPrefix(token, "sbt_"), "only the token is written to stdout")
	assert.NotContains(t, errOut, token)
	assert.Contains(t, errOut, time.Now().Add(48*time.Hour).UTC().Format(time.DateOnly))
	code, _, errOut = do("token", "--expires-in=8d", "shop")
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "7 days")

	code, out, _ = do("list")
	require.Zero(t, code)
	assert.NotContains(t, out, token)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.Len(t, lines, 2)
	assert.Regexp(t, `^shop +waiting +- +- +0`, lines[1])

	db := databasetest.Connect(t, url)
	_, err := db.Exec(t.Context(), `INSERT INTO agent_problems (cluster_id, code, message)
		SELECT id, 'tokenReused', 'look at this' FROM clusters`)
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), "UPDATE agents SET last_seen_at = '2026-01-02T03:04:05Z'")
	require.NoError(t, err)
	_, out, _ = do("list")
	assert.Contains(t, out, "look at this")
	assert.Contains(t, out, "2026-01-02T03:04:05Z")

	metrics := func(want clusters.Metrics, args ...string) {
		code, _, errOut := do(append([]string{"metrics", "shop"}, args...)...)
		require.Zero(t, code, errOut)
		list, err := clusters.NewStore(db).List(t.Context(), access.Everything())
		require.NoError(t, err)
		assert.Equal(t, want, list[0].Metrics)
	}
	metrics(clusters.Metrics{Source: clusters.MetricsCentral, Label: "prod"}, "--source", "central", "--label", "prod")
	metrics(clusters.Metrics{Source: clusters.MetricsAgent, Label: "prod"}, "--source", "agent")
	metrics(clusters.Metrics{Source: clusters.MetricsAgent}, "--label", "")
	var id int64
	require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&id) },
		"SELECT id FROM clusters"))
	require.NoError(t, clusters.NewStore(db).SetMetricsCheck(t.Context(), id, "it is away"))
	_, out, _ = do("list")
	assert.Contains(t, out, "agent (failing)")
	assert.Contains(t, out, "it is away (and 1 more)")

	for _, args := range [][]string{{"revoke", "shop"}, {"remove", "shop"}} {
		code, _, errOut = do(args...)
		assert.Zero(t, code, errOut)
	}
	list, err := clusters.NewStore(db).List(t.Context(), access.Everything())
	require.NoError(t, err)
	assert.Empty(t, list)
	code, _, errOut = do("token", "shop")
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "no such cluster")
}

func TestClusters_Mistakes(t *testing.T) {
	const url = "postgres://user:hunter2@127.0.0.1:1/none"
	for name, test := range map[string]struct {
		args []string
		code int
		want string
	}{
		"nothing":      {nil, 2, "server clusters create"},
		"help":         {[]string{"--help"}, 0, "server clusters create"},
		"token help":   {[]string{"token", "-h"}, 0, "server clusters create"},
		"unknown":      {[]string{"delete", "x"}, 2, "server clusters create"},
		"no name":      {[]string{"create"}, 2, "server clusters create"},
		"two names":    {[]string{"revoke", "a", "b"}, 2, "server clusters create"},
		"list a name":  {[]string{"list", "a"}, 2, "server clusters create"},
		"other source": {[]string{"metrics", "a", "--source", "x"}, 2, "must be auto, agent or central"},
		"foreign flag": {[]string{"create", "a", "--replace"}, 2, "not defined"},
		"away":         {[]string{"list"}, 1, "connect"},
	} {
		code, out, errOut := command(func(out, errOut io.Writer) int {
			return runClusters(t.Context(), test.args, url, noKube, out, errOut)
		})
		assert.Equal(t, test.code, code, name)
		assert.Empty(t, out, name)
		assert.Contains(t, errOut, test.want, name)
		assert.NotContains(t, errOut, "hunter2", name)
	}
}

func TestAgentCA(t *testing.T) {
	dir := t.TempDir()
	do := func(args ...string) (code int, out, errOut string) {
		return command(func(out, errOut io.Writer) int { return runAgentCA(t.Context(), args, noKube, out, errOut) })
	}
	code, created, errOut := do("create", "--dir", dir)
	require.Zero(t, code, errOut)
	pin, err := pki.ParsePin(strings.TrimSpace(created))
	require.NoError(t, err)
	a, err := pki.LoadAuthority(dir)
	require.NoError(t, err)
	assert.Equal(t, a.Pin(), pin)
	code, out, _ := do("hash", "--dir", dir)
	assert.Zero(t, code)
	assert.Equal(t, created, out)

	key, err := os.ReadFile(filepath.Join(dir, pki.KeyFile))
	require.NoError(t, err)
	code, out, _ = do("create", "--dir", dir)
	assert.Equal(t, 1, code, "it must not replace an authority")
	assert.Empty(t, out)
	after, err := os.ReadFile(filepath.Join(dir, pki.KeyFile))
	require.NoError(t, err)
	assert.Equal(t, key, after)

	for want, args := range map[string][]string{
		"server agent-ca create": {},
		"either --dir or":        {"hash"},
		"or --secret is needed":  {"create", "--dir", dir, "--secret", "a/b"},
		"NAMESPACE/NAME":         {"create", "--secret", "b"},
		"no such file":           {"hash", "--dir", filepath.Join(dir, "none")},
	} {
		code, out, errOut := do(args...)
		assert.NotZero(t, code)
		assert.Empty(t, out)
		assert.Contains(t, errOut, want)
	}
}
