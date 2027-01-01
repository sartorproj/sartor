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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/signin/signintest"
)

// slowly sends a request whose body only ends after between.
func slowly(h http.Handler, method, path, body string, headers map[string]string, between func()) *httptest.ResponseRecorder {
	in, out := io.Pipe()
	r := httptest.NewRequest(method, path, in)
	for name, value := range headers {
		r.Header.Set(name, value)
	}
	r.Header.Set("Content-Type", "application/json")
	rec, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, r)
		_ = in.Close()
	}()
	// This returns when the handler reads the body, so it has let the caller in.
	_, _ = io.WriteString(out, body[:1])
	between()
	_, _ = io.WriteString(out, body[1:])
	_ = out.Close()
	<-done
	return rec
}

func cookiesOf(b *signintest.Browser) map[string]string {
	return map[string]string{"Cookie": sessionCookie + "=" + b.Cookies[sessionCookie].Value, "Sec-Fetch-Site": "same-origin"}
}

// TestAttack_EndedMeanwhile begins a request, ends the session or token that it has, and then sends the
// rest. Nothing is created or changed.
func TestAttack_EndedMeanwhile(t *testing.T) {
	s := newSignedIn(t)
	s.settings.Write(t, "recovery-key", signintest.RandomKey("recovery"))
	admin := s.as(admins)
	mallory := map[string]any{"sub": "mallory", "groups": []string{signintest.AdminGroup}}
	id := *s.session(s.as(mallory)).Caller.Subject.ID
	change := func(sql string) {
		t.Helper()
		_, err := s.db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	endPerson := func(*signintest.Browser) {
		require.Equal(t, http.StatusNoContent, admin.Send(http.MethodDelete, "/api/v2/users/"+id+"/sessions", "").Code)
	}
	endAll := func(*signintest.Browser) {
		_, _, err := signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System}, false)
		require.NoError(t, err)
		admin = s.as(admins)
	}
	logOut := func(b *signintest.Browser) {
		require.Equal(t, http.StatusOK, b.Send(http.MethodPost, "/api/v2/auth/logout", "").Code)
	}
	expire := func(*signintest.Browser) {
		change("UPDATE sessions SET expires_at = now() WHERE user_id = '" + id + "' OR user_id IS NULL")
		change("UPDATE personal_tokens SET expires_at = now() WHERE user_id = '" + id + "'")
	}
	revoke := func(*signintest.Browser) { change("DELETE FROM personal_tokens WHERE user_id = '" + id + "'") }
	newKey := func(*signintest.Browser) {
		s.settings.Write(t, "recovery-key", signintest.RandomKey("another"))
	}
	noKey := func(*signintest.Browser) { s.settings.Remove(t, "recovery-key") }

	type ends map[string]func(*signintest.Browser)
	session := ends{"end the person": endPerson, "end all": endAll, "log out": logOut, "expire": expire}
	token := ends{"end the person": endPerson, "end all": endAll, "expire": expire, "revoke": revoke}
	recovered := ends{"end all": endAll, "log out": logOut, "expire": expire, "another key": newKey, "no key": noKey}
	rule := func(name string) string {
		return `{"role": "admin", "subject": {"type": "person", "id": "` + id + `"}, "description": "` + name + `"}`
	}
	writes := []struct{ name, method, path, body string }{
		{"rule", http.MethodPut, "/access-rules/late", rule("late")},
		{"change a rule", http.MethodPut, "/access-rules/there", rule("changed")},
		{"policy", http.MethodPut, "/policies/late", `{"priority": 7}`},
	}
	s.rule(admin, "there", rule("before"))
	stored := func() (text string) {
		require.NoError(t, s.db.Query(t.Context(), scanInto(&text), `SELECT concat(
			(SELECT jsonb_agg(to_jsonb(r) ORDER BY name) FROM access_rules r), (SELECT count(*) FROM policies), (SELECT count(*) FROM personal_tokens WHERE name = 'late'))`))
		return text
	}
	before := stored()
	try := func(how string, end func(*signintest.Browser), recovery bool, code string) {
		for _, w := range writes {
			t.Run(fmt.Sprint(code, " ", how, " ", w.name), func(t *testing.T) {
				b := signintest.NewBrowser(s)
				if recovery {
					s.settings.Write(t, "recovery-key", signintest.RandomKey("recovery"))
					require.Equal(t, http.StatusNoContent, b.Send(http.MethodPost, "/api/v2/auth/recovery",
						`{"key": "`+signintest.RandomKey("recovery")+`"}`).Code)
				} else {
					b = s.as(mallory)
				}
				headers := cookiesOf(b)
				if code == auth.CodeTokenInvalid {
					headers = bearer(s.token(b, "write").Token)
				}
				if w.name == "change a rule" {
					headers["If-Match"] = `"1"`
				}
				rec := slowly(s, w.method, "/api/v2"+w.path, w.body, headers, func() { end(b) })
				assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body)
				assert.Equal(t, code, codeOf(rec))
				assert.Equal(t, before, stored())
			})
		}
	}
	for how, end := range session {
		try(how, end, false, auth.CodeSignInRequired)
		t.Run("personal token "+how, func(t *testing.T) {
			b := s.as(mallory)
			rec := slowly(s, http.MethodPost, "/api/v2/auth/tokens", `{"name": "late", "access": "write"}`, cookiesOf(b), func() { end(b) })
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body)
			assert.Equal(t, before, stored())
		})
	}
	for how, end := range token {
		try(how, end, false, auth.CodeTokenInvalid)
	}
	for how, end := range recovered {
		try("recovery "+how, end, true, auth.CodeSignInRequired)
	}
	for _, e := range s.events(audit.Query{}) {
		assert.NotEqual(t, "late", e.Object.Name)
	}
}

// TestAttack_EndEachOther has two admins who end the sessions of each other at once. The first one wins.
func TestAttack_EndEachOther(t *testing.T) {
	s := newSignedIn(t)
	for range 10 {
		browsers := []*signintest.Browser{s.as(admins), s.as(map[string]any{"sub": "bob", "groups": []string{signintest.AdminGroup}})}
		ids := []string{*s.session(browsers[0]).Caller.Subject.ID, *s.session(browsers[1]).Caller.Subject.ID}
		codes := make([]int, 2)
		var wg sync.WaitGroup
		for i, b := range browsers {
			wg.Go(func() { codes[i] = b.Send(http.MethodDelete, "/api/v2/users/"+ids[1-i]+"/sessions", "").Code })
		}
		wg.Wait()
		assert.ElementsMatch(t, []int{http.StatusNoContent, http.StatusUnauthorized}, codes)
	}
	alice := s.as(admins)
	id := *s.session(alice).Caller.Subject.ID
	assert.Equal(t, http.StatusNoContent, alice.Send(http.MethodDelete, "/api/v2/users/"+id+"/sessions", "").Code, "one's own")
	assert.Nil(t, s.session(alice).Caller)
}

// slowDeletes gives others time while the sessions are being deleted.
func (s *signedIn) slowDeletes() {
	s.Helper()
	for _, sql := range []string{
		"CREATE FUNCTION slow() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(0.5); RETURN NULL; END $$",
		"CREATE TRIGGER slow AFTER DELETE ON sessions FOR EACH ROW EXECUTE FUNCTION slow()",
	} {
		_, err := s.db.Exec(s.Context(), sql)
		require.NoError(s, err)
	}
}

func TestSignIn_WhileSessionsEnd(t *testing.T) {
	s := newSignedIn(t)
	admin, bob := s.as(admins), s.as(map[string]any{"sub": "bob"})
	id := *s.session(bob).Caller.Subject.ID
	s.slowDeletes()
	back := s.main.SignIn(t, bob.Start(t, s.main, "/"), map[string]any{"sub": "bob"})
	signedIn := make(chan int)
	go func() {
		signedIn <- bob.Send(http.MethodGet, strings.TrimPrefix(back, signintest.PublicURL), "", "Sec-Fetch-Site", "cross-site").Code
	}()
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, http.StatusNoContent, admin.Send(http.MethodDelete, "/api/v2/users/"+id+"/sessions", "").Code)
	assert.Equal(t, http.StatusFound, <-signedIn)
}

// TestEndAll_WhileOneEnds ends the sessions of everybody while an admin ends those of one person.
func TestEndAll_WhileOneEnds(t *testing.T) {
	s := newSignedIn(t)
	admin, bob := s.as(admins), s.as(map[string]any{"sub": "bob"})
	id := *s.session(bob).Caller.Subject.ID
	s.slowDeletes()
	code := make(chan int)
	go func() { code <- admin.Send(http.MethodDelete, "/api/v2/users/"+id+"/sessions", "").Code }()
	time.Sleep(200 * time.Millisecond)
	sessions, _, err := signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System}, false)
	assert.NoError(t, err)
	assert.EqualValues(t, 1, sessions)
	assert.Equal(t, http.StatusNoContent, <-code)
}

// TestSignIn_WebhooksWhileSessionsEnd deletes webhooks that get every event while the sessions of the caller end.
func TestSignIn_WebhooksWhileSessionsEnd(t *testing.T) {
	s := newSignedIn(t)
	servers := []http.Handler{s, newGuardedOn(t, s.db, &s.settings, testKeys)}
	for round := range 40 {
		for i := range 8 {
			_, err := s.db.Exec(t.Context(), `INSERT INTO webhooks (name, endpoint, encrypted_url, encrypted_secret, enabled, created_by)
				VALUES ($1, 'https://hooks.example.com', '', '', true, '{}') ON CONFLICT DO NOTHING`, fmt.Sprint("hook-", i))
			require.NoError(t, err)
		}
		admin, bob := s.as(admins), s.as(map[string]any{"sub": "bob", "groups": []string{signintest.AdminGroup}})
		id := *s.session(bob).Caller.Subject.ID
		var wg sync.WaitGroup
		for i := range 8 {
			b := signintest.NewBrowser(servers[i%2])
			b.Cookies[sessionCookie] = bob.Cookies[sessionCookie]
			wg.Go(func() {
				code := b.Send(http.MethodDelete, fmt.Sprint("/api/v2/webhooks/hook-", i), "").Code
				assert.Contains(t, []int{http.StatusNoContent, http.StatusUnauthorized}, code)
			})
		}
		if round%2 == 0 {
			rec := admin.Send(http.MethodDelete, "/api/v2/users/"+id+"/sessions", "")
			assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body)
		} else {
			_, _, err := signin.EndAll(t.Context(), s.db, actor.Actor{Kind: actor.System}, false)
			assert.NoError(t, err)
		}
		wg.Wait()
		assert.Nil(t, s.session(bob).Caller)
	}
}

// TestEndAll_Once ends all sessions twice at the same time, and once more when an agent notices the restore later.
func TestEndAll_Once(t *testing.T) {
	s := newSignedIn(t)
	restored := func(issued time.Time) (ended bool) {
		require.NoError(t, s.db.InTx(t.Context(), func(tx pgx.Tx) (err error) {
			ended, err = signin.EndRestored(t.Context(), tx, "edge", issued)
			return err
		}))
		return ended
	}
	by := actor.Actor{Kind: actor.System}
	issued := time.Now().Add(-time.Hour)
	s.as(admins)
	s.as(map[string]any{"sub": "bob"})
	s.slowDeletes()
	counts, again := make([]int64, 2), false
	var wg sync.WaitGroup
	for i := range counts {
		wg.Go(func() {
			var err error
			counts[i], _, err = signin.EndAll(t.Context(), s.db, by, false)
			assert.NoError(t, err)
		})
	}
	time.Sleep(200 * time.Millisecond)
	wg.Go(func() { again = restored(issued) })
	wg.Wait()
	assert.ElementsMatch(t, []int64{2, 0}, counts)
	assert.False(t, again)
	assert.Len(t, s.events(audit.Query{Action: string(audit.SessionEndAll)}), 1)

	alice := s.as(admins)
	token := s.token(alice, "read").Token
	assert.False(t, restored(issued))
	assert.NotNil(t, s.session(alice).Caller)
	assert.Equal(t, http.StatusOK, do(s, http.MethodGet, "/api/v2/clusters", bearer(token), "").Code)
	assert.True(t, restored(time.Now().Add(time.Hour)), "a restore after that")
	assert.Nil(t, s.session(alice).Caller)
}

// TestRecovery_Events has wrong recovery keys between other sign-ins that fail, from one address.
func TestRecovery_Events(t *testing.T) {
	s := newSignedIn(t)
	s.settings.Write(t, "recovery-key", signintest.RandomKey("recovery"))
	b := signintest.NewBrowser(s)
	b.Send(http.MethodGet, "/api/v2/auth/callback/main?state=x", "")
	for range 5 {
		b.Send(http.MethodPost, "/api/v2/auth/recovery", `{"key": "guess"}`)
	}
	b.Send(http.MethodGet, "/api/v2/auth/callback/main?state=x", "")
	ended, end := context.WithCancel(t.Context())
	end()
	s.log.Run(ended)
	attempts := map[bool]float64{}
	for _, e := range s.events(audit.Query{Action: string(audit.SessionRefused)}) {
		before, _ := e.Details["attempts"].(float64)
		attempts[e.Details["recovery"] == true] += before + 1
	}
	assert.Equal(t, map[bool]float64{true: 5, false: 2}, attempts)
}

// TestAttack_ProxyKey sends an API key with all that browsers say about where a request comes from.
func TestAttack_ProxyKey(t *testing.T) {
	s := newSignedIn(t)
	key := s.key(apikey.Key{Role: access.Admin})
	for _, header := range []map[string]string{{"X-API-Key": key}, bearer(key), {"X-API-Key": testAPIKey}} {
		for _, site := range []string{"same-origin", "same-site", "cross-site", "none", "nonsense", ""} {
			for _, origin := range []string{"", "https://evil.example.com", signintest.PublicURL, otherPage} {
				header["Sec-Fetch-Site"], header["Origin"] = site, origin
				want := http.StatusForbidden
				if origin == otherPage && site != "same-origin" {
					want = http.StatusOK
				}
				assert.Equal(t, want, do(s, http.MethodGet, "/api/v2/users", header, "").Code, "%s %s", site, origin)
			}
		}
		delete(header, "Sec-Fetch-Site")
		delete(header, "Origin")
		assert.Equal(t, http.StatusOK, do(s, http.MethodGet, "/api/v2/users", header, "").Code, "no browser")
	}
}

// TestRecovery_Docs runs the commands of docs/sign-in.md as they are there.
func TestRecovery_Docs(t *testing.T) {
	for _, program := range []string{"bash", "curl", "openssl"} {
		if _, err := exec.LookPath(program); err != nil {
			t.Skip(err)
		}
	}
	content, err := os.ReadFile("../../docs/sign-in.md")
	require.NoError(t, err)
	_, section, found := strings.Cut(string(content), "## When nobody can sign in as admin")
	require.True(t, found)
	section, _, _ = strings.Cut(section, "\n## ")
	commands := regexp.MustCompile("(?s)```bash\n(.*?)```").FindAllStringSubmatch(section, -1)
	require.Len(t, commands, 3)

	s := newSignedIn(t)
	srv := httptest.NewTLSServer(s)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	// The certificate and the address are those of the test, and all else is as in the docs.
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".curlrc"),
		[]byte("insecure\nsilent\nconnect-to = \"sartor.example.com:443:"+srv.Listener.Addr().String()+"\"\n"), 0o600))
	run := func(command string) {
		t.Helper()
		c := exec.CommandContext(t.Context(), "bash", "-euc", command)
		c.Dir, c.Env = dir, append(os.Environ(), "CURL_HOME="+dir, "HOME="+dir, "NO_PROXY=*")
		out, err := c.CombinedOutput()
		require.NoError(t, err, "%s\n%s", command, out)
	}
	run(commands[0][1])
	key, err := os.ReadFile(filepath.Join(dir, "recovery-key"))
	require.NoError(t, err)
	s.settings.Write(t, "recovery-key", string(key))
	run(commands[1][1])
	run(commands[2][1])
	var rule apiv2.AccessRule
	rec := do(s, http.MethodGet, "/api/v2/access-rules/admins", map[string]string{"X-API-Key": testAPIKey}, "")
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rule))
	assert.EqualValues(t, "admin", rule.Role)
	assert.Equal(t, http.StatusOK, s.as(map[string]any{"sub": "carol", "groups": []string{"platform-team"}}).Send(http.MethodGet, "/api/v2/users", "").Code)
}
