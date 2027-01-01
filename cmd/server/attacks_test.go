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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/sartorproj/sartor/api/openapi"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/server/apiv2"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/signin"
	"github.com/sartorproj/sartor/internal/signin/signintest"
	"github.com/sartorproj/sartor/internal/webhook"
)

// guarded is a whole server with keys in the database and in the Secret.
type guarded struct {
	*testing.T
	http.Handler
	db   *database.DB
	keys *apikey.Store
	log  *audit.Log
	// logs is what the sign-in has written to the log.
	logs *logs
	// signIn is nil when people can't sign in.
	signIn *signin.Service
}

// logs collects lines.
type logs struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func (l *logs) logger() logr.Logger {
	return funcr.New(func(_, args string) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.text.WriteString(args + "\n")
	}, funcr.Options{Verbosity: 1})
}

func newGuarded(t *testing.T) *guarded { return newGuardedWith(t, nil) }

// newGuardedWith also lets people sign in, if there are settings for that.
func newGuardedWith(t *testing.T, settings *signintest.Settings) *guarded {
	return newGuardedOn(t, databasetest.New(t), settings, testKeys)
}

// otherPage may use the API with an API key of its own.
const otherPage = "https://dashboard.example.com"

// newGuardedOn returns one more server with the same database, and with these keys in its Secret.
func newGuardedOn(
	t *testing.T, db *database.DB, settings *signintest.Settings, keys map[string]bool, more ...func(*handlerOptions),
) *guarded {
	log, lines := audit.NewLog(db, "home", logr.Discard()), &logs{}
	options := handlerOptions{apiKeys: keys, clusterName: "home", enableMCP: true,
		mcpWrites: &service.ApplyOptions{Audit: log}, trustedProxies: 1, corsOrigins: []string{otherPage}}
	options.useDatabase(db, log, webhook.NewStore(db, nil, webhook.Networks{}))
	if settings != nil {
		var err error
		flags := signInFlags{config: settings.File, secrets: settings.Dir}
		options.signIn, err = flags.start(db, log, lines.logger())
		require.NoError(t, err)
	}
	for _, change := range more {
		change(&options)
	}
	h := api.NewHandler(fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Name: "default"}}).Build())
	h.SetAudit(log)
	h.SetFleet(options.fleet)
	return &guarded{T: t, Handler: newHandler(h, options), db: db, keys: options.databaseKeys, log: log, logs: lines,
		signIn: options.signIn}
}

func (g *guarded) key(k apikey.Key) string {
	g.Helper()
	k.Name, k.CreatedBy = "test", actor.Actor{Kind: actor.System}
	token, _, err := g.keys.Create(g.Context(), k, time.Hour)
	require.NoError(g, err)
	return token
}

func (g *guarded) events(q audit.Query) []audit.Event {
	g.Helper()
	q.Scope, q.Limit = access.Everything(), 1000
	list, err := g.log.Events(g.Context(), q)
	require.NoError(g, err)
	return list
}

// route is a method and a path that a server has.
type route struct{ method, path string }

func allRoutes(t *testing.T) []route {
	t.Helper()
	spec, err := openapi3.NewLoader().LoadFromData(openapi.V2)
	require.NoError(t, err)
	routes := []route{{http.MethodPost, mcpPath}}
	for template, item := range spec.Paths.Map() {
		for method := range item.Operations() {
			routes = append(routes, route{method, "/api/v2" + strings.NewReplacer("{", "", "}", "").Replace(template)})
		}
	}
	for _, path := range access.V1 {
		if strings.HasSuffix(path, "/") {
			path += "apps/web"
		}
		routes = append(routes, route{http.MethodGet, path})
	}
	return append(routes, route{http.MethodPost, "/api/v1/argocd/apps/argocd/web/sync"},
		route{http.MethodPost, "/api/v1/argocd/apps/argocd/web/refresh"})
}

func TestAttack_NoCredential(t *testing.T) {
	t.Run("keys", func(t *testing.T) { attackWithoutCredential(t, newGuarded(t)) })
	t.Run("sign-in", func(t *testing.T) {
		attackWithoutCredential(t, newGuardedWith(t, new(signintest.NewSettings(t, signintest.NewProvider(t, "main")))))
	})
	t.Run("sign-in without any keys", func(t *testing.T) {
		settings := signintest.NewSettings(t, signintest.NewProvider(t, "main"))
		attackWithoutCredential(t, newGuardedOn(t, databasetest.New(t), &settings, nil))
	})
}

func attackWithoutCredential(t *testing.T, g *guarded) {
	// These are for who hasn't signed in yet. TestSignIn_Public has them.
	routes := slices.DeleteFunc(allRoutes(t), func(r route) bool { return publicOperations[r.path] != "" })
	require.Greater(t, len(routes), 80)
	receiver := map[string]bool{}
	for _, form := range []string{"%s", "%s?api_key=", "http://healthz%s"} {
		receiver[fmt.Sprintf(form, "/api/v2/alert-receivers/receiver")] = true
	}
	for _, r := range routes {
		_, rest, _ := strings.Cut(r.path[1:], "/")
		for _, path := range []string{
			r.path, "/" + r.path, r.path + "/", "/healthz/.." + r.path, "/readyz/../" + r.path, "/." + r.path,
			"/healthz%2f..%2f" + r.path[1:],
			"/%61pi/" + rest, "/api%2f" + rest, r.path + "?api_key=", r.path + ";/healthz", strings.ToUpper(r.path),
			"http://healthz" + r.path,
		} {
			for _, method := range []string{r.method, http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPost,
				http.MethodPut, http.MethodDelete, http.MethodTrace} {
				for _, headers := range []map[string]string{
					nil, {"X-HTTP-Method-Override": "GET", "X-Original-URL": "/healthz", "X-Rewrite-URL": "/healthz"},
					{"X-Sartor-Max-Role": "admin"},
				} {
					rec := do(g, method, path, headers, "{}")
					if method == http.MethodPost && receiver[path] {
						assert.Contains(t, receiverRefuses, rec.Code, path)
						continue
					}
					assert.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s: %s", method, path, rec.Body)
				}
			}
		}
	}
	assert.Empty(t, g.events(audit.Query{}), "nothing was done, and those without a key don't fill the audit log")
	assert.Zero(t, g.received())
}

// receiverRefuses has what a receiver of alerts can answer to a delivery that doesn't come from its
// service. The server passes these on without looking at credentials, because services have none
// of its own: only the receiver can check where a delivery comes from. 501 is for a server that has
// no receivers. 400 isn't here, because it would mean that the delivery was read.
var receiverRefuses = []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusNotImplemented}

// attackReceivers sends alerts with credentials that are for something else.
func attackReceivers(t *testing.T, g *guarded, send func(path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	const firing = `{"version": "4", "groupKey": "a", "status": "firing", "receiver": "sartor", "alerts": [{"status": "firing",
		"labels": {"alertname": "A"}, "startsAt": "2026-01-01T00:00:00Z", "fingerprint": "a"}]}`
	for _, name := range []string{"receiver", "alertmanager"} {
		for _, body := range []string{"{}", firing} {
			rec := send(auth.PathReceivers+name, body)
			assert.Contains(t, receiverRefuses, rec.Code, "%s: %s", name, rec.Body)
		}
	}
	assert.Zero(t, g.received())
}

// received returns how many alerts and incidents were stored.
func (g *guarded) received() (n int) {
	g.Helper()
	require.NoError(g, g.db.Query(g.Context(), scanInto(&n),
		"SELECT (SELECT count(*) FROM alerts) + (SELECT count(*) FROM alert_signals) + (SELECT count(*) FROM incidents)"))
	return n
}

// publicOperations are what needs no credentials, by path.
var publicOperations = map[string]string{
	"/api/v2/auth/session": "GetSession", "/api/v2/auth/logout": "Logout", "/api/v2/auth/recovery": "Recover",
	"/api/v2/auth/login/provider": "StartLogin", "/api/v2/auth/callback/provider": "FinishLogin",
	// The identity provider fetches the metadata and posts its answer here without our credentials.
	"/api/v2/saml/provider/metadata": "GetSAMLMetadata", "/api/v2/saml/provider/acs": "FinishSAMLLogin",
}

// TestAttack_Credentials sends valid, invalid and unusable keys in every combination of places.
// The first place that has one decides, and a key that isn't accepted never gives way to another one.
func TestAttack_Credentials(t *testing.T) {
	g := newGuarded(t)
	valid, revoked, expired := g.key(apikey.Key{Role: access.Operator}), g.key(apikey.Key{Role: access.Admin}),
		g.key(apikey.Key{Role: access.Admin})
	for sql, token := range map[string]string{
		"UPDATE api_keys SET revoked_at = now() WHERE id = $1": revoked,
		"UPDATE api_keys SET expires_at = now() WHERE id = $1": expired,
	} {
		k, err := g.keys.Check(t.Context(), token)
		require.NoError(t, err)
		_, err = g.db.Exec(t.Context(), sql, k.ID)
		require.NoError(t, err)
	}
	values := map[string]string{
		"": "", "secret": testAPIKey, "database": valid, "wrong": "wrong", "revoked": revoked, "expired": expired,
		"longer": valid + "x", "shorter": valid[:len(valid)-1], "both": testAPIKey + "," + valid,
		"case": strings.ToUpper(testAPIKey),
	}
	works := func(name string) bool { return name == "secret" || name == "database" }
	for inHeader, header := range values {
		for inBearer, bearing := range values {
			for inURL, query := range values {
				headers := map[string]string{}
				if header != "" {
					headers["X-API-Key"] = header
				}
				if bearing != "" {
					headers["Authorization"] = "Bearer " + bearing
				}
				for _, path := range []string{"/api/v1/strategies", "/api/v2/strategies"} {
					want := works(inHeader) || inHeader == "" && works(inBearer)
					if inHeader == "" && inBearer == "" {
						want = inURL == "secret" && strings.HasPrefix(path, "/api/v1") // Only there, and only the old kind of key.
					}
					rec := do(g, http.MethodGet, path+"?api_key="+query, headers, "")
					// The API v2 then says that it knows no such parameter.
					admitted := rec.Code == http.StatusOK || rec.Code == http.StatusBadRequest && strings.HasPrefix(path, "/api/v2")
					assert.Equal(t, want, admitted, "%s with %q as X-API-Key, %q as Bearer and %q in the URL: %d", path, inHeader,
						inBearer, inURL, rec.Code)
					if !want {
						assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, rec.Code)
					}
				}
			}
		}
	}
	for _, authorization := range []string{valid, "Basic " + valid, "Bearer", "Bearer  ", "Token " + valid,
		"Bearer " + valid + " x", "Digest username=" + valid} {
		assert.NotEqual(t, http.StatusOK, do(g, http.MethodGet, "/api/v2/strategies",
			map[string]string{"Authorization": authorization}, "").Code, authorization)
	}
}

// caller is what /server-info says about who asks.
func (g *guarded) caller(headers map[string]string) apiv2.Caller {
	g.Helper()
	rec := do(g, http.MethodGet, "/api/v2/server-info", headers, "")
	require.Equal(g, http.StatusOK, rec.Code, rec.Body.String())
	var info apiv2.ServerInfo
	require.NoError(g, json.Unmarshal(rec.Body.Bytes(), &info))
	return info.Caller
}

// TestAttack_MaxRole is the UI's proxy, which adds a key of its own to each request.
func TestAttack_MaxRole(t *testing.T) {
	g := newGuarded(t)
	viewer := g.key(apikey.Key{Role: access.Viewer})
	for _, key := range []string{testAPIKey, viewer} {
		for _, limits := range [][]string{{"viewer"}, {"admin", "viewer"}, {"viewer", "admin"}, {"admin, viewer"},
			{"viewer,admin"}, {" viewer "}} {
			r := httptest.NewRequest(http.MethodPut, "/api/v2/access-rules/mine", strings.NewReader("{}"))
			r.Header["X-Sartor-Max-Role"] = limits
			r.Header.Set("X-API-Key", key)
			rec := httptest.NewRecorder()
			g.ServeHTTP(rec, r)
			assert.Equal(t, http.StatusForbidden, rec.Code, limits)
		}
		for _, invalid := range []string{"root", "", "viewer;admin", "admin admin"} {
			rec := do(g, http.MethodGet, "/api/v2/strategies",
				map[string]string{"X-API-Key": key, "X-Sartor-Max-Role": invalid}, "")
			assert.Equal(t, http.StatusBadRequest, rec.Code, invalid)
		}
	}
	assert.EqualValues(t, access.Viewer, g.caller(map[string]string{"X-API-Key": viewer,
		"X-Sartor-Max-Role": "admin"}).Role, "it only takes rights away")

	// Somebody who has a key too can't combine it with that of the proxy.
	rec := do(g, http.MethodPut, "/api/v2/access-rules/mine", map[string]string{
		"X-API-Key": testAPIKey, "X-Sartor-Max-Role": "viewer", "Authorization": "Bearer " + testAPIKey,
	}, "{}")
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

// TestAttack_ForgedHeaders claims to be somebody else, or somewhere else.
func TestAttack_ForgedHeaders(t *testing.T) {
	g := newGuarded(t)
	viewer := g.key(apikey.Key{Role: access.Viewer})
	forged := map[string]string{
		"Forwarded": "for=127.0.0.1;host=localhost", "X-Forwarded-Host": "localhost", "X-Forwarded-Proto": "https",
		"X-Real-IP": "127.0.0.1", "Client-IP": "127.0.0.1",
		"X-Forwarded-User": "root", "X-Forwarded-Email": "root@example.com", "X-Forwarded-Groups": "admin",
		"X-Forwarded-Preferred-Username": "root",
		"X-Auth-Request-User":            "root", "X-Auth-Request-Groups": "admin", "X-Remote-User": "root",
		"X-Remote-Group": "system:masters", "Remote-User": "root",
		"Impersonate-User": "root", "Impersonate-Group": "system:masters", "X-User": "root", "X-Role": "admin",
		"X-Sartor-Role": "admin", "X-Client-Cert": "x",
		"X-Request-Id": "req_forged", "X-Forwarded-For": "127.0.0.1, 10.9.9.9, 192.0.2.7",
	}
	for _, host := range []string{"example.com", "localhost", "127.0.0.1:8080", "kubernetes.default.svc"} {
		assert.Equal(t, http.StatusUnauthorized, do(g, http.MethodGet, "http://"+host+"/api/v2/workloads", forged, "").Code,
			host)
		forged["Authorization"] = "Bearer " + viewer
		assert.Equal(t, g.caller(bearer(viewer)), g.caller(forged))
		rec := do(g, http.MethodPut, "http://"+host+"/api/v2/access-rules/mine", forged, "{}")
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.NotEqual(t, "req_forged", rec.Header().Get(api.RequestIDHeader))
		delete(forged, "Authorization")
	}
	refused := g.events(audit.Query{Action: string(audit.AccessRefused)})
	require.Len(t, refused, 1, "the same again within a minute only counts")
	assert.Equal(t, "192.0.2.7", refused[0].Address, "the one that the proxy has added")
	assert.Regexp(t, "^req_[a-z0-9]{26}$", refused[0].RequestID)
	assert.Equal(t, "test", refused[0].Actor.Name)
}

// TestAttack_ViewerWrites tries everything that isn't only read, except for what the test of
// the API v2 does itself.
func TestAttack_ViewerWrites(t *testing.T) {
	g := newGuarded(t)
	srv := httptest.NewServer(g)
	defer srv.Close()
	for name, k := range map[string]apikey.Key{"viewer": {Role: access.Viewer},
		"limited": {Role: access.Operator, Clusters: []string{"east"}}} {
		key := bearer(g.key(k))
		known := len(g.events(audit.Query{}))
		for _, r := range allRoutes(t) {
			for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
				if strings.HasPrefix(r.path, "/api/v1/") {
					rec := do(g, method, r.path, key, "{}")
					assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s %s", name, method, r.path)
				}
			}
		}
		assert.Greater(t, len(g.events(audit.Query{Action: string(audit.AccessRefused)})), known)

		if name == "limited" {
			assert.Equal(t, http.StatusForbidden, do(g, http.MethodPost, mcpPath, key, initializeBody).Code,
				"without the clusters of a fleet it knows only one")
			continue
		}
		session, err := connect(t, srv.URL+mcpPath, key)
		require.NoError(t, err)
		assert.NotContains(t, listToolNames(t, session), applyTool)
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`,
			applyTool, `{"dryRun":false,"confirm":true}`)
		headers := map[string]string{"Authorization": key["Authorization"], "Mcp-Protocol-Version": "2025-06-18",
			"User-Agent": "old-client/1.0"}
		rec := do(g, http.MethodPost, mcpPath, headers, body)
		assert.Contains(t, rec.Body.String(), `"error"`, name)
		tools := g.events(audit.Query{Action: string(audit.AccessRefused), Object: applyTool})
		require.Len(t, tools, 1)
		last := tools[0]
		assert.Equal(t, "old-client/1.0", last.Actor.Client)
		assert.Equal(t, actor.OriginMCP, last.Actor.Origin)
	}
	for _, e := range g.events(audit.Query{}) {
		assert.Contains(t, []audit.Action{audit.AccessRefused, audit.APIKeyCreate}, e.Action)
	}
	v1 := g.events(audit.Query{Action: string(audit.AccessRefused), Object: "POST /api/v1/argocd/apps/sync"})
	require.Len(t, v1, 2)
	assert.Equal(t, "The caller has no right to do this", v1[0].Reason)
}

// TestAttack_LimitedKeyOnV1 has keys that a rule or their own limits keep out of somewhere.
func TestAttack_LimitedKeyOnV1(t *testing.T) {
	g := newGuarded(t)
	for name, k := range map[string]apikey.Key{
		"cluster":   {Role: access.Admin, Clusters: []string{"home"}},
		"namespace": {Role: access.Operator, Namespaces: []string{"apps"}},
		"patterns":  {Role: access.Admin, Clusters: []string{"hom*"}},
		"both":      {Role: access.Viewer, Clusters: []string{"*"}, Namespaces: []string{"apps-*"}},
	} {
		key := bearer(g.key(k))
		for _, r := range allRoutes(t) {
			if strings.HasPrefix(r.path, "/api/v1/") {
				for _, path := range []string{r.path, r.path + "?cluster=home&namespace=apps"} {
					assert.Equal(t, http.StatusForbidden, do(g, r.method, path, key, "").Code, "%s: %s", name, path)
				}
			}
		}
	}
	unlimited := bearer(g.key(apikey.Key{Role: access.Viewer}))
	assert.Equal(t, http.StatusOK, do(g, http.MethodGet, "/api/v1/strategies", unlimited, "").Code)
}

// TestAttack_ChangeTheLog asks for every way to change or delete events.
func TestAttack_ChangeTheLog(t *testing.T) {
	g := newGuarded(t)
	g.key(apikey.Key{Role: access.Admin})
	before := g.events(audit.Query{})
	require.Len(t, before, 1)
	for _, path := range []string{"/audit-events", "/audit-events/" + before[0].ID, "/audit-events:export",
		"/audit-events:delete", "/audit-events:prune", "/audit-log"} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			rec := do(g, method, "/api/v2"+path, bearer(testAPIKey), `{"id": "x", "keep": "0"}`)
			assert.Contains(t, []int{http.StatusNotFound, http.StatusMethodNotAllowed}, rec.Code, "%s %s", method, path)
		}
	}
	for _, r := range allRoutes(t) {
		if strings.Contains(r.path, "/audit") {
			assert.Equal(t, http.MethodGet, r.method, r.path)
		}
	}
	after := g.events(audit.Query{})
	assert.True(t, slices.ContainsFunc(after, func(e audit.Event) bool { return e.ID == before[0].ID }))
}
