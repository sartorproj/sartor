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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/signin/signintest"
	"github.com/sartorproj/sartor/internal/webhook"
)

// unsteady is a server whose database can refuse a statement or go away.
type unsteady struct {
	*signedIn
	// steady is a server with the same database that nothing happens to.
	steady *guarded
	proxy  *databasetest.Proxy
}

func newUnsteady(t *testing.T) *unsteady {
	u := &unsteady{signedIn: &signedIn{main: signintest.NewProvider(t, "main")}}
	u.settings = signintest.NewSettings(t, u.main)
	address := databasetest.URL(t)
	u.proxy = databasetest.NewProxy(t, address)
	u.steady = newGuardedOn(t, databasetest.Connect(t, address), &u.settings, testKeys)
	u.guarded = newGuardedOn(t, databasetest.Connect(t, u.proxy.URL), &u.settings, testKeys)
	return u
}

// stored is all that a sign-in, a session or a token can change.
func (u *unsteady) stored() string {
	u.Helper()
	var all strings.Builder
	for _, table := range []string{"users", "sessions", "personal_tokens", "recovery_attempts", "access_rules", "audit_events"} {
		var text string
		require.NoError(u, u.steady.db.Query(u.Context(), scanInto(&text),
			"SELECT coalesce(string_agg((to_jsonb(r) - 'last_used_at')::text, E'\\n' ORDER BY r::text), '') FROM "+table+" r"))
		all.WriteString(table + "\n" + text + "\n")
	}
	return all.String()
}

func (u *unsteady) count(sql string) (n int) {
	u.Helper()
	require.NoError(u, u.steady.db.Query(u.Context(), scanInto(&n), sql))
	return n
}

// refuse lets the database refuse a statement such as "INSERT ON users" until the returned function is called.
func (u *unsteady) refuse(statement string) (allow func()) {
	u.Helper()
	exec := func(sql string) {
		_, err := u.steady.db.Exec(u.Context(), sql)
		require.NoError(u, err)
	}
	exec(`CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused'; END $$`)
	exec("CREATE TRIGGER refuse BEFORE " + statement + " FOR EACH STATEMENT EXECUTE FUNCTION refuse()")
	_, table, _ := strings.Cut(statement, " ON ")
	return func() { exec("DROP TRIGGER refuse ON " + table) }
}

// copyOf returns a browser of the server without problems that has the cookies b has now.
func (u *unsteady) copyOf(b *signintest.Browser) *signintest.Browser {
	c := signintest.NewBrowser(u.steady)
	for name, cookie := range b.Cookies {
		c.Cookies[name] = cookie
	}
	return c
}

// TestAttack_SignIn_HalfDone lets the database refuse each statement that changes something, and loses it at
// every message, also at those that only read. Then nobody gets in and nothing has changed: whoever had a
// session or a token still has it, and there is no event of what didn't happen. Afterwards the same works,
// with one event, and what was ended is no longer good for anything.
func TestAttack_SignIn_HalfDone(t *testing.T) {
	u := newUnsteady(t)
	key := signintest.RandomKey("recovery")
	u.settings.Write(t, "recovery-key", key)
	alice, bob := u.as(admins), u.as(map[string]any{"sub": "bob", "name": "Bob"})
	id := *u.session(bob).Caller.Subject.ID
	signIn := func(claims map[string]any) func(*signintest.Browser) *httptest.ResponseRecorder {
		return func(b *signintest.Browser) *httptest.ResponseRecorder {
			// Nobody can use a code twice, so each attempt begins again, with the server without problems.
			b.Handler = u.steady
			callback := u.main.SignIn(t, b.Start(t, u.main, "/"), claims)
			b.Handler = u
			return b.Send(http.MethodGet, strings.TrimPrefix(callback, signintest.PublicURL), "", "Sec-Fetch-Site", "cross-site")
		}
	}
	send := func(method, path, body string, headers ...string) func(*signintest.Browser) *httptest.ResponseRecorder {
		return func(b *signintest.Browser) *httptest.ResponseRecorder {
			return b.Send(method, "/api/v2"+path, body, headers...)
		}
	}
	works := func(headers ...string) func(*signintest.Browser) bool {
		return func(b *signintest.Browser) bool {
			rec := b.Send(http.MethodGet, "/api/v2/policies", "", headers...)
			require.Contains(t, []int{http.StatusOK, http.StatusForbidden, http.StatusUnauthorized}, rec.Code, rec.Body)
			return rec.Code != http.StatusUnauthorized
		}
	}
	session := works()
	alicesToken, bobsToken := u.token(alice, "read"), u.token(bob, "read")
	withToken := func(token string) func(*signintest.Browser) bool {
		return func(*signintest.Browser) bool {
			return works("Authorization", "Bearer "+token)(signintest.NewBrowser(u.steady))
		}
	}
	bobsSession := u.copyOf(bob)

	for _, step := range []struct {
		name    string
		browser *signintest.Browser
		send    func(*signintest.Browser) *httptest.ResponseRecorder
		// refused are all statements that change something.
		refused []string
		event   audit.Action
		// ends tell whether what the step ends can still be used, by whoever kept the cookies from before.
		ends []func(*signintest.Browser) bool
	}{
		{name: "sign in for the first time", browser: signintest.NewBrowser(u), send: signIn(map[string]any{"sub": "carol", "name": "Carol"}),
			refused: []string{"INSERT ON users", "INSERT ON sessions", "INSERT ON audit_events"}, event: audit.SessionCreate},
		{name: "sign in again", browser: alice, send: signIn(admins), event: audit.SessionCreate, ends: []func(*signintest.Browser) bool{session},
			refused: []string{"UPDATE ON users", "DELETE ON sessions", "INSERT ON sessions", "INSERT ON audit_events"}},
		{name: "read the session", browser: alice, send: send(http.MethodGet, "/auth/session", "")},
		{name: "list the tokens", browser: alice, send: send(http.MethodGet, "/auth/tokens", "")},
		{name: "list the people", browser: alice, send: send(http.MethodGet, "/users", "")},
		{name: "use a token", browser: signintest.NewBrowser(u),
			send: send(http.MethodGet, "/auth/session", "", "Authorization", "Bearer "+alicesToken.Token, "Sec-Fetch-Site", "")},
		{name: "create a token", browser: alice, send: send(http.MethodPost, "/auth/tokens", `{"name": "new"}`),
			refused: []string{"INSERT ON personal_tokens", "INSERT ON audit_events"}, event: audit.PersonalTokenCreate},
		{name: "revoke a token", browser: alice, send: send(http.MethodDelete, "/auth/tokens/"+alicesToken.PersonalToken.ID, ""),
			refused: []string{"DELETE ON personal_tokens", "INSERT ON audit_events"}, event: audit.PersonalTokenRevoke,
			ends: []func(*signintest.Browser) bool{withToken(alicesToken.Token)}},
		{name: "give a person rights", browser: alice, send: send(http.MethodPut, "/access-rules/bob",
			`{"subject": {"type": "person", "id": "`+id+`"}, "role": "viewer"}`),
			refused: []string{"INSERT ON access_rules", "INSERT ON audit_events"}, event: audit.AccessRuleCreate},
		{name: "end the sessions of a person", browser: alice, send: send(http.MethodDelete, "/users/"+id+"/sessions", ""),
			refused: []string{"DELETE ON sessions", "DELETE ON personal_tokens", "INSERT ON audit_events"}, event: audit.UserEndSessions,
			ends: []func(*signintest.Browser) bool{withToken(bobsToken.Token), func(*signintest.Browser) bool { return session(bobsSession) }}},
		{name: "recover", browser: alice, send: send(http.MethodPost, "/auth/recovery", `{"key": "`+key+`"}`), event: audit.SessionRecover,
			refused: []string{"DELETE ON sessions", "INSERT ON sessions", "INSERT ON audit_events"},
			ends:    []func(*signintest.Browser) bool{session}},
		{name: "read the recovered session", browser: alice, send: send(http.MethodGet, "/auth/session", "")},
		{name: "log out", browser: alice, send: send(http.MethodPost, "/auth/logout", ""), event: audit.SessionEnd,
			refused: []string{"DELETE ON sessions", "INSERT ON audit_events"}, ends: []func(*signintest.Browser) bool{session}},
	} {
		t.Run(step.name, func(t *testing.T) {
			before, kept := u.stored(), u.copyOf(step.browser)
			unchanged := func(rec *httptest.ResponseRecorder, code int, when string) {
				t.Helper()
				require.Equal(t, code, rec.Code, "%s: %s", when, rec.Body)
				require.Empty(t, rec.Result().Cookies(), when)
				require.Empty(t, rec.Header().Get("Location"), when)
				require.Equal(t, before, u.stored(), when)
				for _, usable := range step.ends {
					require.True(t, usable(kept), when)
				}
			}
			for _, statement := range step.refused {
				allow := u.refuse(statement)
				unchanged(step.send(step.browser), http.StatusInternalServerError, statement)
				allow()
			}

			var done *httptest.ResponseRecorder
			for n := 1; ; n++ {
				require.Less(t, n, 100)
				_, err := u.db.Exec(t.Context(), "SELECT 1") // so that there is a connection
				require.NoError(t, err)
				u.proxy.CutAt(n)
				done = step.send(step.browser)
				u.proxy.Restore()
				if done.Code < 400 {
					require.Greater(t, n, 1)
					break
				}
				unchanged(done, http.StatusServiceUnavailable, fmt.Sprint("message ", n))
				require.Equal(t, auth.CodeDatabaseUnavailable, codeOf(done))
			}
			for _, usable := range step.ends {
				assert.False(t, usable(kept))
			}
			if step.event == "" {
				assert.Equal(t, before, u.stored())
				return
			}
			assert.NotEqual(t, before, u.stored())
			events := u.steady.events(audit.Query{})
			assert.Equal(t, step.event, events[0].Action)
			assert.Equal(t, strings.Count(before, `"action": `)+1, strings.Count(u.stored(), `"action": `))
		})
	}
	assert.Zero(t, u.count("SELECT count(*) FROM sessions s WHERE recovery_key_hash IS NULL AND NOT EXISTS (SELECT FROM users WHERE id = s.user_id)"))
	assert.Zero(t, u.count("SELECT count(*) FROM audit_events WHERE action LIKE '%.refused'"), "the database was the reason, not the person")
}

// TestAttack_EndAll_HalfDone does the same with "server sessions end-all".
func TestAttack_EndAll_HalfDone(t *testing.T) {
	u := newUnsteady(t)
	alice := u.as(admins)
	token := u.token(alice, "write").Token
	before := u.stored()
	run := func() (int, string) {
		var said bytes.Buffer
		return runSessions(t.Context(), []string{"end-all"}, u.proxy.URL, &said), said.String()
	}
	for _, statement := range []string{"UPDATE ON sign_in", "DELETE ON sessions", "DELETE ON personal_tokens", "INSERT ON audit_events"} {
		allow := u.refuse(statement)
		code, said := run()
		assert.Equal(t, 1, code, statement)
		assert.NotContains(t, said, "Ended")
		assert.Equal(t, before, u.stored(), statement)
		allow()
	}
	by := actor.Actor{Kind: actor.System, Name: "test"}
	for n := 1; n <= 5; n++ {
		u.proxy.CutAt(n)
		_, _, err := signin.EndAll(t.Context(), u.db, by, false)
		u.proxy.Restore()
		require.ErrorIs(t, err, database.ErrUnavailable)
		require.Equal(t, before, u.stored(), n)
	}
	assert.NotNil(t, u.session(alice).Caller)

	code, said := run()
	assert.Zero(t, code, said)
	assert.Contains(t, said, "Ended 1 sessions and 1 personal tokens")
	assert.Nil(t, u.session(u.copyOf(alice)).Caller)
	assert.Equal(t, http.StatusUnauthorized, do(u, http.MethodGet, "/api/v2/policies", bearer(token), "").Code)
	events := u.events(audit.Query{Action: string(audit.SessionEndAll)})
	require.Len(t, events, 1)
	assert.Equal(t, actor.OriginCommand, events[0].Actor.Origin)
	assert.Equal(t, map[string]any{"sessions": 1.0, "personalTokens": 1.0}, events[0].Details)
}

// TestAttack_SignIn_ProviderFails has an identity provider that is away or answers nonsense, before and
// while somebody signs in. Nobody gets in, and the client secret goes nowhere else.
func TestAttack_SignIn_ProviderFails(t *testing.T) {
	var elsewhere []string
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		elsewhere = append(elsewhere, r.URL.Path)
	}))
	t.Cleanup(other.Close)
	says := func(name string, value any) func(*signintest.Provider) {
		return func(p *signintest.Provider) { p.Discovery = func(about map[string]any) { about[name] = value } }
	}
	answers := func(answer http.HandlerFunc) func(*signintest.Provider) {
		return func(p *signintest.Provider) { p.Token = answer }
	}
	for name, tt := range map[string]struct {
		before, during func(*signintest.Provider)
		// restarted has another server, which hasn't asked the provider yet, finish the sign-in.
		restarted bool
		code      string
	}{
		"away":                         {before: func(p *signintest.Provider) { p.Down = true }, code: "provider_unavailable"},
		"sends people away from HTTPS": {before: says("authorization_endpoint", "http://login.example.com/authorize"), code: "provider_unavailable"},
		"codes without HTTPS":          {before: says("token_endpoint", "http://login.example.com/token"), code: "provider_unavailable"},
		"keys without HTTPS":           {before: says("jwks_uri", "http://login.example.com/keys"), code: "provider_unavailable"},
		"says nonsense":                {before: says("end_session_endpoint", 7), code: "provider_unavailable"},
		"away after the start":         {during: func(p *signintest.Provider) { p.Down = true }, restarted: true, code: "provider_unavailable"},
		"refuses the code":             {during: func(p *signintest.Provider) { p.Down = true }, code: "failed"},
		"hangs up": {during: answers(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if assert.NoError(t, err) {
				_ = conn.Close()
			}
		}), code: "provider_unavailable"},
		"sends the server elsewhere": {during: answers(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/token", http.StatusTemporaryRedirect)
		}), code: "failed"},
		"no ID token": {during: answers(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"access_token": "a", "token_type": "Bearer"}`)
		}), code: "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			elsewhere = nil
			s := newSignedIn(t)
			b := signintest.NewBrowser(s)
			if tt.before != nil {
				s.main.Set(tt.before)
				assert.Equal(t, refusedWith(tt.code), b.Start(t, s.main, "/"))
				assert.Empty(t, b.Cookies)
				return
			}
			callback := s.main.SignIn(t, b.Start(t, s.main, "/"), admins)
			s.main.Set(tt.during)
			if tt.restarted {
				b.Handler = newGuardedOn(t, s.db, &s.settings, testKeys)
			}
			assert.Equal(t, refusedWith(tt.code), b.Finish(t, callback))
			assert.Empty(t, b.Cookies)
			assert.Empty(t, elsewhere)
			var n int
			require.NoError(t, s.db.Query(t.Context(), scanInto(&n), "SELECT (SELECT count(*) FROM users) + (SELECT count(*) FROM sessions)"))
			assert.Zero(t, n)
		})
	}
}

// TestSignIn_LogoutWithoutProvider ends the session here also when the provider can't end its own.
func TestSignIn_LogoutWithoutProvider(t *testing.T) {
	for name, change := range map[string]func(*signintest.Provider){
		"away": func(p *signintest.Provider) { p.Down = true },
		"address without HTTPS": func(p *signintest.Provider) {
			p.Discovery = func(about map[string]any) { about["end_session_endpoint"] = "http://login.example.com/logout" }
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSignedIn(t)
			alice := s.as(admins)
			kept := signintest.NewBrowser(s)
			kept.Cookies[sessionCookie] = alice.Cookies[sessionCookie]
			s.main.Set(change)
			alice.Handler = newGuardedOn(t, s.db, &s.settings, testKeys)
			rec := alice.Send(http.MethodPost, "/api/v2/auth/logout", "")
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body)
			assert.NotContains(t, rec.Body.String(), "redirectTo")
			assert.Empty(t, alice.Cookies)
			assert.Nil(t, s.session(kept).Caller)
		})
	}
}

func TestSignIn_UsersPages(t *testing.T) {
	s := newSignedIn(t)
	alice := s.as(admins)
	for _, name := range []string{"Bob", "Carol"} {
		s.as(map[string]any{"sub": name, "name": name})
	}
	var names []string
	for path := "/api/v2/users?pageSize=1"; path != ""; {
		rec := alice.Send(http.MethodGet, path, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body)
		var page struct {
			Items         []struct{ Name string }
			NextPageToken string
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &page))
		require.Len(t, page.Items, 1)
		names = append(names, page.Items[0].Name)
		if path = ""; page.NextPageToken != "" {
			path = "/api/v2/users?pageSize=1&pageToken=" + url.QueryEscape(page.NextPageToken)
		}
	}
	assert.Equal(t, []string{"Alice", "Bob", "Carol"}, names)
	for _, query := range []string{"pageSize=0", "pageToken=nonsense"} {
		assert.Equal(t, http.StatusBadRequest, alice.Send(http.MethodGet, "/api/v2/users?"+query, "").Code, query)
	}
}

// TestSignIn_NewSettings changes the settings of a server that runs. The change is in the audit log.
func TestSignIn_NewSettings(t *testing.T) {
	db := databasetest.New(t)
	settings := signintest.NewSettings(t, signintest.NewProvider(t, "main"))
	log := audit.NewLog(db, "home", logr.Discard())
	flags := signInFlags{config: settings.File, secrets: settings.Dir}
	people, err := flags.start(db, log, logr.Discard())
	require.NoError(t, err)
	options := func() map[string]any { return withSignIn(map[string]any{"addr": ":8080"}, people) }
	assert.Equal(t, map[string]any{"addr": ":8080"}, withSignIn(map[string]any{"addr": ":8080"}, nil))
	require.NoError(t, recordSettings(t.Context(), db, options()))

	content, err := os.ReadFile(settings.File)
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		go watchSignIn(ctx, people, db, options)
		time.Sleep(time.Minute)
		settings.WriteFile(t, strings.Replace(string(content), signintest.AdminGroup, "others", 1))
		time.Sleep(time.Minute)
		stop()
	})
	assert.Equal(t, "others", people.Settings()["signIn.adminGroup.id"])
	events, err := log.Events(t.Context(), audit.Query{Scope: access.Everything(), Limit: 10})
	require.NoError(t, err)
	require.NotEmpty(t, events)
	text, err := json.Marshal(events[0])
	require.NoError(t, err)
	assert.Contains(t, string(text), "others")
}

func TestSignInFlags_WrongSettings(t *testing.T) {
	settings := signintest.NewSettings(t, signintest.NewProvider(t, "main"))
	settings.Remove(t, "main-client-secret")
	flags := signInFlags{config: settings.File, secrets: settings.Dir}
	_, err := flags.start(databasetest.New(t), nil, logr.Discard())
	assert.ErrorContains(t, err, "main-client-secret")
}

func TestRunCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"--addr", ":8080"}, {"nonsense"}} {
		_, ok := runCommand(args)
		assert.False(t, ok, args)
	}
	for _, name := range []string{keysCommand, secretsCommand, clustersCommand, signInCommand, sessionsCommand, agentCACommand} {
		file, err := os.CreateTemp(t.TempDir(), "")
		require.NoError(t, err)
		before := os.Stderr
		os.Stderr = file
		code, ok := runCommand([]string{name, "nonsense"})
		os.Stderr = before
		require.NoError(t, file.Close())
		assert.True(t, ok, name)
		assert.Equal(t, 2, code, name)
		said, err := os.ReadFile(file.Name())
		require.NoError(t, err)
		assert.Contains(t, string(said), "server "+name+" ", name)
	}
}

// TestAttack_SignIn_NoKeys has no API keys at all. Without sign-in everybody could use the API then.
func TestAttack_SignIn_NoKeys(t *testing.T) {
	s := newSignedIn(t)
	flags := signInFlags{config: s.settings.File, secrets: s.settings.Dir}
	people, err := flags.start(s.db, s.log, logr.Discard())
	require.NoError(t, err)
	var log errorLog
	h := &swapHandler{}
	options := handlerOptions{enableMCP: true, clusterName: "home", signIn: people}
	options.useDatabase(s.db, s.log, webhook.NewStore(s.db, nil, webhook.Networks{}))
	h.use(api.NewHandler(fake.NewClientBuilder().WithScheme(scheme).Build()), options, nil, false, log.logger())
	assert.Contains(t, log.infos[0], "People can sign in")
	for _, path := range []string{"/api/v1/tailorings", "/api/v2/policies"} {
		assert.Equal(t, http.StatusUnauthorized, do(h, http.MethodGet, path, nil, "").Code, path)
	}
	assert.Equal(t, http.StatusUnauthorized, do(h, http.MethodPost, mcpPath, nil, initializeBody).Code)
}
