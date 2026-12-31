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
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/database/databasetest"
)

// uiKeyFixture runs "keys setup", and checks that it never prints a key.
type uiKeyFixture struct {
	t     *testing.T
	url   string
	db    *database.DB
	store *apikey.Store
	c     client.Client
}

func newUIKeyFixture(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) *uiKeyFixture {
	url := databasetest.URL(t)
	db := databasetest.Connect(t, url)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(funcs).Build()
	return &uiKeyFixture{t: t, url: url, db: db, store: apikey.NewStore(db), c: c}
}

func (f *uiKeyFixture) run() (code int, said string) {
	f.t.Helper()
	var out, errOut bytes.Buffer
	code = runKeys(f.t.Context(), []string{"setup", "--secret", "sartor/ui"}, f.url, kubeOf(f.c), &out, &errOut)
	assert.Empty(f.t, out.String())
	assert.NotContains(f.t, errOut.String(), "sartor_")
	return code, errOut.String()
}

func (f *uiKeyFixture) setup(wants string) {
	f.t.Helper()
	code, said := f.run()
	require.Zero(f.t, code, said)
	assert.Contains(f.t, said, wants)
}

func (f *uiKeyFixture) value() string {
	f.t.Helper()
	return string(secretOf(f.t, f.c, "ui").Data["api-key"])
}

func (f *uiKeyFixture) exec(sql string, args ...any) {
	f.t.Helper()
	_, err := f.db.Exec(f.t.Context(), sql, args...)
	require.NoError(f.t, err)
}

// logged checks that the audit log says who made the key, and doesn't have the key itself.
func (f *uiKeyFixture) logged(value string) {
	f.t.Helper()
	key, err := f.store.Find(f.t.Context(), value)
	require.NoError(f.t, err)
	log, err := audit.NewLog(f.db, "", logr.Discard()).Events(f.t.Context(),
		audit.Query{Scope: access.Everything(), Action: string(audit.APIKeyCreate), Limit: 10})
	require.NoError(f.t, err)
	require.NotEmpty(f.t, log)
	assert.Equal(f.t, audit.Object{Type: audit.TypeAPIKey, ID: key.ID, Name: "ui"}, log[0].Object)
	assert.Equal(f.t, uiKeyActor, log[0].Actor)
	content, err := json.Marshal(log)
	require.NoError(f.t, err)
	assert.Contains(f.t, string(content), `"role":"viewer"`)
	assert.NotContains(f.t, string(content), value)
}

func (f *uiKeyFixture) usable() (count int) {
	f.t.Helper()
	keys, err := f.store.List(f.t.Context())
	require.NoError(f.t, err)
	for _, k := range keys {
		if k.RevokedAt == nil && k.ExpiresAt.After(time.Now()) {
			count++
		}
	}
	return count
}

func TestKeys_Setup(t *testing.T) {
	f := newUIKeyFixture(t, interceptor.Funcs{}, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "sartor", Name: "ui", Labels: map[string]string{"a": "b"}},
	})
	f.setup("Wrote the new key")
	first := f.value()
	key, err := f.store.Find(t.Context(), first)
	require.NoError(t, err)
	assert.Equal(t, "ui", key.Name)
	assert.EqualValues(t, "viewer", key.Role)
	assert.Nil(t, key.LastUsedAt)
	assert.Equal(t, uiKeyActor, key.CreatedBy)
	assert.WithinDuration(t, time.Now().Add(90*24*time.Hour), key.ExpiresAt, time.Minute)
	assert.Equal(t, []access.Grant{{Role: access.Viewer}}, key.Grants(), "it only reads, but everything")
	assert.Equal(t, map[string]string{"a": "b"}, secretOf(t, f.c, "ui").Labels)
	f.setup("is valid until")
	assert.Equal(t, first, f.value())
	assert.Equal(t, []string{"api_key.create"}, events(t, f.url))

	// It expires in less than 30 days.
	f.exec("UPDATE api_keys SET expires_at = now() + interval '29 days', last_used_at = now()")
	f.setup("Wrote the new key")
	second := f.value()
	require.NotEqual(t, first, second)
	replacement, err := f.store.Find(t.Context(), second)
	require.NoError(t, err)

	still := func(why string) {
		t.Helper()
		f.setup("is still valid")
		assert.Equal(t, 2, f.usable(), why)
		assert.Equal(t, second, f.value())
	}
	still("the new one wasn't used")
	f.exec("UPDATE api_keys SET last_used_at = now() WHERE id = $1", replacement.ID)
	still("the old one was used just now")
	f.exec("UPDATE api_keys SET last_used_at = now() - interval '2 hours' WHERE id = $1", key.ID)
	still("another replica may have the old one")
	f.exec("UPDATE api_keys SET created_at = now() - interval '2 hours' WHERE id = $1", replacement.ID)
	f.setup("Revoked the key " + key.ID)
	_, err = f.store.Find(t.Context(), first)
	require.ErrorIs(t, err, apikey.ErrRevoked)
	_, err = f.store.Check(t.Context(), second)
	require.NoError(t, err)
	assert.Empty(t, secretOf(t, f.c, "ui").Annotations)
	assert.Equal(t, []string{"api_key.create", "api_key.create", "api_key.revoke"}, events(t, f.url))
	f.logged(second)

	// Somebody revoked it because it leaked, or the database is another one.
	require.NoError(t, f.store.Revoke(t.Context(), replacement.ID, keysActor))
	f.setup("Wrote the new key")
	assert.Equal(t, 1, f.usable())
	f.exec("DELETE FROM api_keys")
	f.setup("Wrote the new key")
	assert.Equal(t, 1, f.usable())
	require.NoError(t, f.c.Delete(t.Context(), secretOf(t, f.c, "ui")))
	f.setup("Wrote the new key")
}

// The old key expires before the UI uses the new one.
func TestKeys_SetupOldKeyExpires(t *testing.T) {
	f := newUIKeyFixture(t, interceptor.Funcs{})
	f.setup("Wrote the new key")
	f.exec("UPDATE api_keys SET expires_at = now() + interval '1 day'")
	f.setup("Wrote the new key")
	assert.NotEmpty(t, secretOf(t, f.c, "ui").Annotations[replacedKeysAnnotation])
	f.exec("UPDATE api_keys SET expires_at = now() WHERE expires_at < now() + interval '2 days'")
	f.setup("is valid until")
	assert.Empty(t, secretOf(t, f.c, "ui").Annotations)
	assert.Equal(t, []string{"api_key.create", "api_key.create"}, events(t, f.url))
}

func TestKeys_SetupTwice(t *testing.T) {
	f := newUIKeyFixture(t, interceptor.Funcs{})
	together := func() {
		t.Helper()
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				code, said := f.run()
				assert.Zero(t, code, said)
			})
		}
		wg.Wait()
	}
	together()
	assert.Equal(t, 1, f.usable(), "keys that nobody has are revoked")
	_, err := f.store.Check(t.Context(), f.value())
	require.NoError(t, err)

	f.exec("UPDATE api_keys SET expires_at = now() + interval '1 day'")
	together()
	assert.Equal(t, 2, f.usable(), "the old and the new one")
	_, err = f.store.Check(t.Context(), f.value())
	require.NoError(t, err)
}

func TestKeys_SetupKeepsOthers(t *testing.T) {
	f := newUIKeyFixture(t, interceptor.Funcs{}, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "sartor", Name: "ui"}, Data: map[string][]byte{"api-key": []byte("hunter2")},
	})
	refuses := func(wants string) {
		t.Helper()
		before := f.value()
		code, said := f.run()
		assert.Equal(t, 1, code)
		assert.Contains(t, said, wants)
		assert.NotContains(t, said, "hunter2")
		assert.Equal(t, before, f.value())
	}
	refuses("isn't an API key from the database")
	admin, _, err := f.store.Create(t.Context(), apikey.Key{Name: "mine", Role: "admin", CreatedBy: keysActor}, time.Hour)
	require.NoError(t, err)
	secret := secretOf(t, f.c, "ui")
	secret.Data["api-key"] = []byte(admin)
	require.NoError(t, f.c.Update(t.Context(), secret))
	refuses("has a key with the role admin")
	f.exec("UPDATE api_keys SET expires_at = now()")
	refuses("has a key with the role admin")
	limited, _, err := f.store.Create(t.Context(),
		apikey.Key{Name: "mine", Role: "viewer", Namespaces: []string{"shop"}, CreatedBy: keysActor}, time.Hour)
	require.NoError(t, err)
	secret = secretOf(t, f.c, "ui")
	secret.Data["api-key"] = []byte(limited)
	require.NoError(t, f.c.Update(t.Context(), secret))
	refuses("only some clusters or namespaces")
}

func TestKeys_SetupFails(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "ui", errors.New("no permission"))
	var arrives bool
	f := newUIKeyFixture(t, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if arrives {
				return errors.Join(errors.New("the answer was lost"), c.Create(ctx, o, opts...))
			}
			return forbidden
		},
	})
	code, said := f.run()
	assert.Equal(t, 1, code)
	assert.Contains(t, said, `writing the Secret sartor/ui: secrets "ui" is forbidden`)
	assert.Zero(t, f.usable(), "nobody has the key")
	arrives = true
	f.setup("Wrote the new key")
	_, err := f.store.Check(t.Context(), f.value())
	require.NoError(t, err)

	for wants, args := range map[string][]string{
		"--secret is missing":    {"setup"},
		"takes no --secret":      {"setup", "--revoke", "--secret", "a/b"},
		"less than --expires-in": {"setup", "--secret", "a/b", "--expires-in", "30d"},
		"more than 0":            {"setup", "--secret", "a/b", "--renew-before", "0d"},
		"is not set":             {"setup", "--secret", "a/b"},
	} {
		var out, errOut strings.Builder
		assert.Equal(t, 1, runKeys(t.Context(), args, "", noKube, &out, &errOut))
		assert.Contains(t, errOut.String(), wants)
	}
}

func TestKeys_SetupRevoke(t *testing.T) {
	f := newUIKeyFixture(t, interceptor.Funcs{})
	f.setup("Wrote the new key")
	f.exec("UPDATE api_keys SET expires_at = now() + interval '1 day'")
	f.setup("Wrote the new key")
	mine, _, err := f.store.Create(t.Context(), apikey.Key{Name: "ui", Role: "viewer", CreatedBy: keysActor}, time.Hour)
	require.NoError(t, err)
	require.Equal(t, 3, f.usable())
	revoke := func() (said string) {
		t.Helper()
		var out, errOut strings.Builder
		require.Zero(t, runKeys(t.Context(), []string{"setup", "--revoke"}, f.url, noKube, &out, &errOut), errOut.String())
		assert.Empty(t, out.String())
		return errOut.String()
	}
	assert.Equal(t, 2, strings.Count(revoke(), "Revoked the key"), "also the one before")
	assert.NotContains(t, revoke(), "Revoked")
	assert.Equal(t, 1, f.usable())
	_, err = f.store.Check(t.Context(), mine)
	require.NoError(t, err, "somebody made it with the same name")
	assert.Equal(t, []string{"api_key.create", "api_key.create", "api_key.create", "api_key.revoke", "api_key.revoke"},
		events(t, f.url))
	f.setup("Wrote the new key")
	assert.Equal(t, 2, f.usable(), "it can be turned on again")
}
