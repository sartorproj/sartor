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

package signin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/jobs"
)

func writeSignInFiles(t *testing.T, configYAML string) (file, dir string) {
	t.Helper()
	dir = t.TempDir()
	file = filepath.Join(t.TempDir(), "sign-in.yaml")
	require.NoError(t, os.WriteFile(file, []byte(configYAML), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, CookieKeyFile), []byte(strings.Repeat("k", 32)), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main-client-secret"), []byte("client-secret"), 0o600))
	return file, dir
}

func baseConfigYAML(overrides ...string) string {
	base := `publicURL: https://sartor.example.com
adminGroup: {provider: main, id: admins}
providers:
  - {id: main, name: Main, type: oidc, issuer: https://idp.example.com, clientID: sartor, clientSecretFile: main-client-secret}
`
	for i := 0; i+1 < len(overrides); i += 2 {
		base = strings.Replace(base, overrides[i], overrides[i+1], 1)
	}
	return base
}

func TestConfig_Validation(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		want string
	}{
		"invalid publicURL":           {baseConfigYAML("https://sartor.example.com", "://bad"), "publicURL:"},
		"publicURL without host":      {baseConfigYAML("https://sartor.example.com", "not-a-url"), "publicURL:"},
		"publicURL with user":         {baseConfigYAML("https://sartor.example.com", "https://user@sartor.example.com"), "user name"},
		"publicURL with http":         {baseConfigYAML("https://sartor.example.com", "http://sartor.example.com"), "https://"},
		"publicURL with path":         {baseConfigYAML("https://sartor.example.com", "https://sartor.example.com/app"), "can't have a path"},
		"no providers":                {baseConfigYAML("providers:\n  - {id: main, name: Main, type: oidc, issuer: https://idp.example.com, clientID: sartor, clientSecretFile: main-client-secret}", "providers: []"), "providers is empty"},
		"bad session maxAge format":   {baseConfigYAML("adminGroup:", "session: {maxAge: not-a-time}\nadminGroup:"), "a time must be a text"},
		"maxAge without a unit":       {baseConfigYAML("adminGroup:", "session: {maxAge: 8}\nadminGroup:"), "a time must be a text"},
		"session maxAge too short":    {baseConfigYAML("adminGroup:", "session: {maxAge: 1m}\nadminGroup:"), "session.maxAge must be from"},
		"session maxAge too long":     {baseConfigYAML("adminGroup:", "session: {maxAge: 48h}\nadminGroup:"), "session.maxAge must be from"},
		"personalTokens maxAbsence":   {baseConfigYAML("adminGroup:", "personalTokens: {maxAbsence: 100d}\nadminGroup:"), "personalTokens.maxAbsence must be from"},
		"bad provider id":             {baseConfigYAML("id: main", "id: Bad_ID"), "id has from 1 to 32"},
		"duplicate provider id":       {baseConfigYAML("clientSecretFile: main-client-secret}", "clientSecretFile: main-client-secret}\n  - {id: main, type: oidc, issuer: https://idp.example.com, clientID: sartor, clientSecretFile: main-client-secret}"), "two providers have the id"},
		"bad provider type":           {baseConfigYAML("type: oidc", "type: ldap"), "type must be oidc"},
		"issuer with query":           {baseConfigYAML("https://idp.example.com", "'https://idp.example.com?a=1'"), "query or a fragment"},
		"issuer without HTTPS":        {baseConfigYAML("https://idp.example.com", "http://idp.example.com"), "https://"},
		"empty clientID":              {baseConfigYAML("clientID: sartor", "clientID: ''"), "clientID is empty"},
		"bad clientSecretFile":        {baseConfigYAML("clientSecretFile: main-client-secret", "clientSecretFile: ../secret"), "clientSecretFile must be"},
		"clientSecretFile cookie-key": {baseConfigYAML("clientSecretFile: main-client-secret", "clientSecretFile: cookie-key"), "clientSecretFile can't be"},
		"scopes with space":           {baseConfigYAML("clientID: sartor", "clientID: sartor, scopes: ['bad scope']"), "scopes has one"},
		"unknown adminGroup provider": {baseConfigYAML("provider: main, id: admins", "provider: other, id: admins"), "there is no provider"},
		"empty adminGroup id":         {baseConfigYAML("id: admins", "id: ''"), "adminGroup.id is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			file, dir := writeSignInFiles(t, tc.yaml)
			_, err := load(file, dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	t.Run("defaults and duration JSON", func(t *testing.T) {
		file, dir := writeSignInFiles(t, baseConfigYAML("name: Main, ", "", "adminGroup:", "personalTokens: {maxAbsence: 14d}\nadminGroup:"))
		loaded, err := load(file, dir)
		require.NoError(t, err)
		assert.Equal(t, "main", loaded.Providers[0].Name)
		assert.Equal(t, 14*day, time.Duration(loaded.PersonalTokens.MaxAbsence))
		raw, err := json.Marshal(loaded.PersonalTokens.MaxAbsence)
		require.NoError(t, err)
		assert.Contains(t, string(raw), "336h")
	})
}

func TestService_ReloadAndSettings(t *testing.T) {
	db := databasetest.New(t)
	log := audit.NewLog(db, "home", logr.Discard())
	file, dir := writeSignInFiles(t, baseConfigYAML())

	svc, err := New(Options{File: file, Dir: dir, DB: db, Audit: log, Log: logr.Discard()})
	require.NoError(t, err)

	fields := svc.Settings()
	assert.Equal(t, "https://sartor.example.com", fields["signIn.publicURL"])

	changed := 0
	onChange := func(context.Context) { changed++ }

	// Unchanged settings do nothing.
	assert.Empty(t, svc.reload(t.Context(), "", onChange))
	assert.Zero(t, changed)

	// Invalid settings keep the previous ones and return the error message.
	require.NoError(t, os.WriteFile(file, []byte("publicURL: not-a-url\n"), 0o600))
	problem := svc.reload(t.Context(), "", onChange)
	assert.NotEmpty(t, problem)
	assert.Equal(t, problem, svc.reload(t.Context(), problem, onChange))
	assert.Zero(t, changed)
	assert.Equal(t, "https://sartor.example.com", svc.PublicURL())

	// Valid change updates settings and calls onChange.
	require.NoError(t, os.WriteFile(file, []byte(baseConfigYAML("name: Main", "name: Updated")), 0o600))
	assert.Empty(t, svc.reload(t.Context(), problem, onChange))
	assert.Equal(t, 1, changed)
	assert.Equal(t, "Updated", svc.Providers()[0].Name)

	// Run exits cleanly when the context is cancelled.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	svc.Run(ctx, onChange)
}

func TestStore_EndAllAndPrune(t *testing.T) {
	db := databasetest.New(t)
	log := audit.NewLog(db, "home", logr.Discard())
	file, dir := writeSignInFiles(t, baseConfigYAML())

	svc, err := New(Options{File: file, Dir: dir, DB: db, Audit: log, Log: logr.Discard()})
	require.NoError(t, err)

	c := svc.current.Load()
	p := c.providers["main"]
	secret, err := svc.begin(t.Context(), c.settings, p, profile{
		subject: "alice", name: "Alice", email: "alice@example.com", groups: []string{"admins"},
	}, "")
	require.NoError(t, err)
	id, err := svc.Session(t.Context(), secret)
	require.NoError(t, err)
	require.NotNil(t, id)

	_, _, err = svc.CreateToken(t.Context(), id.User.ID, "ci", "read", 7)
	require.NoError(t, err)

	// EndAll removes both the session and the personal token.
	ended, tokens, err := EndAll(t.Context(), db, actor.Actor{Kind: actor.System, Name: "test"}, false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), ended)
	assert.Equal(t, int64(1), tokens)

	// Second EndAll finds nothing to delete.
	ended, tokens, err = EndAll(t.Context(), db, actor.Actor{Kind: actor.System, Name: "test"}, false)
	require.NoError(t, err)
	assert.Zero(t, ended)
	assert.Zero(t, tokens)

	// EndRestored ends sessions once for a given issued time, and skips a duplicate for the same time.
	_, err = svc.begin(t.Context(), c.settings, p, profile{
		subject: "alice", name: "Alice", email: "alice@example.com", groups: []string{"admins"},
	}, "")
	require.NoError(t, err)
	issued := time.Now().UTC()
	var did bool
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error {
		did, err = EndRestored(t.Context(), tx, "prod", issued)
		return err
	}))
	assert.True(t, did)
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error {
		did, err = EndRestored(t.Context(), tx, "prod", issued)
		return err
	}))
	assert.False(t, did)

	// Prune removes expired sessions, expired personal tokens and old recovery attempts.
	_, err = svc.begin(t.Context(), c.settings, p, profile{
		subject: "alice", name: "Alice", email: "alice@example.com", groups: []string{"admins"},
	}, "")
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), "UPDATE sessions SET expires_at = now() - interval '1 minute'")
	require.NoError(t, err)
	_, err = db.Exec(t.Context(), "INSERT INTO recovery_attempts (at) VALUES (now() - interval '2 hours')")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	count := func(sql string) (n int) {
		require.NoError(t, db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&n) }, sql))
		return n
	}
	// When the last statement fails, the ones before it have no effect, and the job runs again.
	for _, sql := range []string{
		"CREATE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$",
		"CREATE TRIGGER refuse BEFORE DELETE ON recovery_attempts FOR EACH STATEMENT EXECUTE FUNCTION refuse()",
	} {
		_, err = db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	go jobs.NewRunner(db, logr.Discard()).Run(ctx, Prune())
	require.Eventually(t, func() bool { return count("SELECT count(*) FROM jobs WHERE failures > 0") == 1 }, 10*time.Second, 20*time.Millisecond)
	assert.Equal(t, 1, count("SELECT count(*) FROM sessions"))
	for _, sql := range []string{"DROP TRIGGER refuse ON recovery_attempts", "UPDATE jobs SET run_at = now()"} {
		_, err = db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}

	require.Eventually(t, func() bool {
		var remaining int
		if err := db.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&remaining) },
			"SELECT (SELECT count(*) FROM sessions) + (SELECT count(*) FROM recovery_attempts)"); err != nil {
			return false
		}
		return remaining == 0
	}, 30*time.Second, 20*time.Millisecond)
	cancel()
}

func TestService_ProviderAndDatabaseErrors(t *testing.T) {
	// A provider that returns 500 refuses sign-in with provider_unavailable, never lets it through.
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer down.Close()

	db := databasetest.New(t)
	log := audit.NewLog(db, "home", logr.Discard())
	file, dir := writeSignInFiles(t, baseConfigYAML("https://idp.example.com", down.URL))
	svc, err := New(Options{File: file, Dir: dir, DB: db, Audit: log, Log: logr.Discard()})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "https://sartor.example.com/api/v2/auth/login/main", nil)
	red, err := svc.Start(req, "main", "/")
	require.NoError(t, err)
	assert.Contains(t, red.Location, "error=provider_unavailable")
	assert.Empty(t, red.Cookies)

	// awayError preserves its wrapped error.
	inner := errors.New("connection refused")
	away := &awayError{err: inner}
	assert.Contains(t, away.Error(), "connection refused")
	assert.ErrorIs(t, away, inner)

	// Check reports an unreachable provider as a warning, not a fatal error.
	warnings, err := Check(t.Context(), file, dir)
	require.NoError(t, err)
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "can't be used at the moment")

	// When the database is closed, every store lookup and mutation fails and never authenticates.
	db.Close()
	id, err := svc.Session(t.Context(), "anything")
	assert.Error(t, err)
	assert.Nil(t, id)
	id, err = svc.PersonalToken(t.Context(), "anything")
	assert.Error(t, err)
	assert.Nil(t, id)
	_, err = svc.Users(t.Context(), access.Everything(), "", nil, 10)
	assert.Error(t, err)
	err = svc.EndUser(t.Context(), access.Everything(), "usr_1")
	assert.Error(t, err)
	_, _, err = EndAll(t.Context(), db, actor.Actor{Kind: actor.System}, false)
	assert.Error(t, err)
}

func TestProvider_Profile(t *testing.T) {
	p := newProvider(ProviderConfig{ID: "main", SubjectClaim: "sub", GroupsClaim: "groups"}, "", nil, time.Now)
	many := make([]any, maxGroups+1)
	for i := range many {
		many[i] = fmt.Sprint("group-", i)
	}
	for name, tt := range map[string]struct {
		claims  map[string]any
		groups  []string
		problem string
	}{
		"one group as a text":    {map[string]any{"groups": "shop"}, []string{"shop"}, ""},
		"twice":                  {map[string]any{"groups": []any{"shop", "bank", "shop"}}, []string{"bank", "shop"}, ""},
		"not only texts":         {map[string]any{"groups": []any{7, "shop", nil, "", "a\nb", strings.Repeat("g", maxGroup+1)}}, []string{"shop"}, ""},
		"none":                   {map[string]any{}, nil, NoGroups},
		"not a list":             {map[string]any{"groups": map[string]any{"shop": true}}, nil, NoGroups},
		"too many":               {map[string]any{"groups": many}, nil, TooManyGroups},
		"left out":               {map[string]any{"hasgroups": true}, nil, TooManyGroups},
		"somewhere else":         {map[string]any{"_claim_names": map[string]any{"groups": "src1"}}, nil, TooManyGroups},
		"other claims elsewhere": {map[string]any{"_claim_names": map[string]any{"roles": "src1"}}, nil, NoGroups},
	} {
		t.Run(name, func(t *testing.T) {
			tt.claims["sub"] = "anna"
			who := p.profileOf(tt.claims)
			assert.Equal(t, "anna", who.name)
			assert.ElementsMatch(t, tt.groups, who.groups)
			assert.Equal(t, tt.problem, who.groupsProblem)
		})
	}
	who := p.profileOf(map[string]any{"sub": "anna", "name": strings.Repeat("é", maxPersonName+1)})
	assert.Equal(t, strings.Repeat("é", maxPersonName), who.name)
}

// TestProvider_Discover has a provider that is away after it has answered once.
func TestProvider_Discover(t *testing.T) {
	var down atomic.Bool
	var asked atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/authorize",
			"token_endpoint": srv.URL + "/token", "jwks_uri": srv.URL + "/keys", "end_session_endpoint": srv.URL + "/logout"})
	}))
	defer srv.Close()
	now := time.Now()
	p := newProvider(ProviderConfig{ID: "main", Type: providerOIDC, Issuer: srv.URL, ClientID: "sartor"}, "https://sartor.example.com", newClient(), func() time.Time { return now })

	// A request that ends early says nothing about the provider.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := p.discover(canceled)
	require.ErrorIs(t, err, context.Canceled)
	first, err := p.discover(t.Context())
	require.NoError(t, err)

	down.Store(true)
	now = now.Add(discoverEvery)
	before := asked.Load()
	again, err := p.discover(t.Context())
	require.NoError(t, err)
	assert.Same(t, first, again)
	assert.Greater(t, asked.Load(), before)

	// The hint is left out when the address would get too long for a proxy.
	assert.Contains(t, p.logoutURL(t.Context(), p.callback, "token"), "id_token_hint=token")
	long := p.logoutURL(t.Context(), p.callback, strings.Repeat("t", maxLogoutURL))
	assert.Contains(t, long, srv.URL+"/logout?")
	assert.NotContains(t, long, "id_token_hint")
}

// TestProvider_Waits has a provider that doesn't answer while somebody else also needs it.
func TestProvider_Waits(t *testing.T) {
	asked, answer := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(asked)
		<-answer
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	p := newProvider(ProviderConfig{ID: "main", Type: providerOIDC, Issuer: srv.URL, ClientID: "sartor"}, "https://sartor.example.com", newClient(), time.Now)
	first := make(chan error)
	go func() {
		_, err := p.discover(t.Context())
		first <- err
	}()
	<-asked
	began := time.Now()
	assert.Empty(t, p.logoutURL(t.Context(), p.callback, ""))
	assert.Less(t, time.Since(began), logoutPeriod+2*time.Second)
	short, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	_, err := p.discover(short)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	close(answer)
	assert.Error(t, <-first)
}

// TestEndAllRestored_Server has a database user who may read which PostgreSQL server it is, and one who
// may not, as with some hosted ones. Both can handle a restore, and see that it was handled.
func TestEndAllRestored_Server(t *testing.T) {
	address := databasetest.URL(t)
	admin := databasetest.Connect(t, address)
	exec := func(sql string) {
		t.Helper()
		_, err := admin.Exec(context.WithoutCancel(t.Context()), sql)
		require.NoError(t, err)
	}
	role := "sartor_test_" + strings.ToLower(rand.Text())
	exec("CREATE ROLE " + role)
	t.Cleanup(func() { exec("DROP OWNED BY " + role); exec("DROP ROLE " + role) })
	exec("GRANT ALL ON ALL TABLES IN SCHEMA public TO " + role)
	exec("GRANT ALL ON ALL SEQUENCES IN SCHEMA public TO " + role)
	exec("REVOKE EXECUTE ON FUNCTION pg_catalog.pg_control_system() FROM PUBLIC")
	u, err := url.Parse(address)
	require.NoError(t, err)
	q := u.Query()
	q.Set("role", role)
	u.RawQuery = q.Encode()
	limited, err := database.Open(u.String())
	require.NoError(t, err)
	t.Cleanup(limited.Close)
	require.NoError(t, limited.PrepareOnce(t.Context(), logr.Discard()))

	by := actor.Actor{Kind: actor.System, Name: "test"}
	for _, tt := range []struct {
		name  string
		db    *database.DB
		parts int
	}{{"may read it", admin, 3}, {"may not", limited, 2}} {
		_, _, handled, err := EndAllRestored(t.Context(), tt.db, by)
		require.NoError(t, err, tt.name)
		assert.Nil(t, handled, tt.name)
		var in string
		require.NoError(t, admin.Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&in) }, "SELECT restored_in FROM sign_in"))
		assert.Len(t, strings.Split(in, "."), tt.parts, tt.name)
		_, _, handled, err = EndAllRestored(t.Context(), tt.db, by)
		require.NoError(t, err, tt.name)
		assert.NotNil(t, handled, tt.name)
		require.NoError(t, tt.db.InTx(t.Context(), func(tx pgx.Tx) error {
			ended, err := EndRestored(t.Context(), tx, "edge", time.Now().Add(time.Hour))
			assert.True(t, ended, tt.name)
			return err
		}), tt.name)
	}

	// The same table on another server.
	exec("UPDATE sign_in SET restored_at = clock_timestamp(), restored_in = '1' || restored_in")
	_, _, handled, err := EndAllRestored(t.Context(), admin, by)
	require.NoError(t, err)
	assert.Nil(t, handled)
}

func TestReadRecoveryKey(t *testing.T) {
	dir := t.TempDir()
	read := func(key string) ([]byte, error) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, RecoveryKeyFile), []byte(key+"\n"), 0o600))
		return readRecoveryKey(dir)
	}
	for _, key := range []string{
		strings.Repeat("a", 40), strings.Repeat("0123456789", 4), strings.Repeat("q7Xz9", 8), strings.Repeat("4f1c0b7a9e2d3685", 2),
		"abcdefghijklmnopqrstuvwxyz0123456789", "zyxwvutsrqponmlkjihgfedcba9876543210", "1212334421213344212133442121334421",
		"my-very-long-password-for-the-server", "ThisIsTheRecoveryKeyOfOurInstallation", "CHANGEME-CHANGEME-CHANGEME-CHANGE",
		"our-key-1234567890-for-the-server", "The-Key-Of-Us-abcdefgh-2027-Berlin",
		"our-key-123456-for-the-big-server", "The-Key-Of-Us-ABCDEF-2027-Berlin",
		"8f4c1a9e2b7d0356c4123456789a0f7b382d51c6e4a9b0f273851d6c9e4a2b70",
	} {
		got, err := read(key)
		assert.Nil(t, got, key)
		if assert.ErrorContains(t, err, "isn't random", key) {
			assert.NotContains(t, err.Error(), key)
		}
	}
	// Random hex keys can contain 123456 or abcdef by chance.
	for _, key := range []string{
		"8f4c1a9e2b7d0356c4123456e9a0f7b382d51c6e4a9b0f273851d6c9e4a2b701",
		"d3a791c50e84b62f19abcdef7048c2e5a169f3b8d042e7c5a913f6b804d2e7a1",
		"D3A791C50E84B62F19ABCDEF7048C2E5A169F3B8D042E7C5A913F6B804D2E7A1",
	} {
		got, err := read(key)
		require.NoError(t, err, key)
		require.Equal(t, key, string(got))
	}
	for range 1000 {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		for _, key := range []string{hex.EncodeToString(b), base64.StdEncoding.EncodeToString(b), hex.EncodeToString(b[:16])} {
			got, err := read(key)
			require.NoError(t, err, key)
			require.Equal(t, key, string(got))
		}
	}
	got, err := read("orbit velvet cactus mumble thirteen lagoon")
	assert.NoError(t, err)
	assert.NotEmpty(t, got)
}

// TestService_KeepsProviders changes only the group of the admins, so the provider isn't asked again.
func TestService_KeepsProviders(t *testing.T) {
	file, dir := writeSignInFiles(t, baseConfigYAML())
	s, err := New(Options{File: file, Dir: dir, Log: logr.Discard()})
	require.NoError(t, err)
	before := s.current.Load().providers["main"]
	require.NoError(t, os.WriteFile(file, []byte(baseConfigYAML("id: admins", "id: others")), 0o600))
	assert.Empty(t, s.reload(t.Context(), "", func(context.Context) {}))
	assert.Same(t, before, s.current.Load().providers["main"])

	require.NoError(t, os.WriteFile(filepath.Join(dir, "main-client-secret"), []byte("another"), 0o600))
	assert.Empty(t, s.reload(t.Context(), "", func(context.Context) {}))
	assert.NotSame(t, before, s.current.Load().providers["main"])
}
