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
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/pki"
)

func kubeOf(c client.Client) kubeClient { return func() (client.Client, error) { return c, nil } }

func secretOf(t *testing.T, c client.Client, name string) *corev1.Secret {
	t.Helper()
	var secret corev1.Secret
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "sartor", Name: name}, &secret))
	return &secret
}

func TestClusters_Setup(t *testing.T) {
	proxy := databasetest.NewProxy(t, databasetest.URL(t))
	proxy.Cut() // The command starts before the database.
	dir := t.TempDir()
	authority, err := pki.CreateAuthority(dir)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(dir, pki.KeyFile)), "it only needs the certificate")
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	var all strings.Builder
	setup := func(wants string) {
		t.Helper()
		code, out, errOut := command(func(out, errOut io.Writer) int {
			args := []string{"setup", "shop", "--ca-dir", dir, "--token-secret", "sartor/token"}
			return runClusters(t.Context(), args, proxy.URL, kubeOf(c), out, errOut)
		})
		all.WriteString(errOut)
		require.Zero(t, code, errOut)
		assert.Empty(t, out)
		assert.Contains(t, errOut, wants)
	}
	timer := time.AfterFunc(100*time.Millisecond, proxy.Restore)
	defer timer.Stop()
	setup("Wrote a new bootstrap token")
	first := secretOf(t, c, "token")
	assert.Equal(t, authority.Pin(), string(first.Data["ca-hash"]))
	assert.Equal(t, corev1.SecretTypeOpaque, first.Type)
	setup("already has a bootstrap token")
	assert.Equal(t, first, secretOf(t, c, "token"))

	// The authority was replaced before the agent was there.
	require.NoError(t, os.Remove(filepath.Join(dir, pki.CertificateFile)))
	authority, err = pki.CreateAuthority(dir)
	require.NoError(t, err)
	setup("already has a bootstrap token")
	again := secretOf(t, c, "token")
	assert.Equal(t, authority.Pin(), string(again.Data["ca-hash"]))
	assert.Equal(t, first.Data["token"], again.Data["token"])

	db := databasetest.Connect(t, proxy.URL)
	exec := func(sql string) {
		t.Helper()
		_, err := db.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	exec("UPDATE agent_tokens SET expires_at = now()")
	again.Data["other"] = []byte("stays")
	require.NoError(t, c.Update(t.Context(), again))
	setup("Wrote a new bootstrap token")
	second := secretOf(t, c, "token")
	assert.NotEqual(t, first.Data["token"], second.Data["token"])
	assert.Equal(t, "stays", string(second.Data["other"]))

	// Somebody put another token there, which looks right.
	second.Data["token"] = append(second.Data["token"][:len(second.Data["token"])-1:len(second.Data["token"])-1], 'x')
	require.NoError(t, c.Update(t.Context(), second))
	setup("Wrote a new bootstrap token")

	store := clusters.NewStore(db)
	require.NoError(t, store.Revoke(t.Context(), "shop", keysActor))
	setup("were revoked")
	exec("UPDATE agents SET registered_at = now()")
	setup("was registered before")
	require.NoError(t, c.Delete(t.Context(), secretOf(t, c, "token")))
	setup("was registered before")
	require.Error(t, c.Get(t.Context(), client.ObjectKey{Namespace: "sartor", Name: "token"}, &corev1.Secret{}))
	assert.NotContains(t, all.String(), "sbt_")
}

func TestClusters_SetupTwice(t *testing.T) {
	url, dir := databasetest.URL(t), t.TempDir()
	_, err := pki.CreateAuthority(dir)
	require.NoError(t, err)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			code, _, errOut := command(func(out, errOut io.Writer) int {
				args := []string{"setup", "shop", "--ca-dir", dir, "--token-secret", "sartor/token"}
				return runClusters(t.Context(), args, url, kubeOf(c), out, errOut)
			})
			assert.Zero(t, code, errOut)
		})
	}
	wg.Wait()
	assert.Equal(t, 1, tokens(t, url))
	assert.Equal(t, []string{"cluster.create", "cluster_token.create"}, events(t, url))
}

func tokens(t *testing.T, url string) (count int) {
	t.Helper()
	err := databasetest.Connect(t, url).Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&count) },
		"SELECT count(*) FROM agent_tokens")
	require.NoError(t, err)
	return count
}

func events(t *testing.T, url string) (actions []string) {
	t.Helper()
	err := databasetest.Connect(t, url).Query(t.Context(), func(rows pgx.Rows) error { return rows.Scan(&actions) },
		"SELECT array_agg(action ORDER BY action) FROM audit_events")
	require.NoError(t, err)
	return actions
}

func TestClusters_SetupFails(t *testing.T) {
	url, dir := databasetest.URL(t), t.TempDir()
	_, err := pki.CreateAuthority(dir)
	require.NoError(t, err)
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "token", errors.New("no permission"))
	setup := func(url, dir string, funcs interceptor.Funcs, more ...string) string {
		t.Helper()
		c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(funcs).Build()
		code, out, errOut := command(func(out, errOut io.Writer) int {
			args := append([]string{"setup", "shop", "--ca-dir", dir}, more...)
			return runClusters(t.Context(), args, url, kubeOf(c), out, errOut)
		})
		assert.Equal(t, 1, code)
		assert.Empty(t, out)
		assert.NotContains(t, errOut, "sbt_")
		return errOut
	}
	secret := []string{"--token-secret", "sartor/token"}
	said := setup(url, dir, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return forbidden
		},
	}, secret...)
	assert.Contains(t, said, `reading the Secret sartor/token: secrets "token" is forbidden`)
	said = setup(url, dir, interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return forbidden },
	}, secret...)
	assert.Contains(t, said, `writing the Secret sartor/token: secrets "token" is forbidden`)
	assert.Zero(t, tokens(t, url), "nobody has it")
	assert.Empty(t, events(t, url))

	assert.Contains(t, setup(url, dir, interceptor.Funcs{}), "--token-secret is missing")
	assert.Contains(t, setup(url, "", interceptor.Funcs{}, secret...), "--ca-dir is missing")
	assert.Contains(t, setup(url, t.TempDir(), interceptor.Funcs{}, secret...), "no such file")
	assert.Contains(t, setup("", dir, interceptor.Funcs{}, secret...), "is not set")
	assert.Contains(t, setup(url, dir, interceptor.Funcs{}, append(secret, "--expires-in", "8d")...), "7 days")
	away := setup("postgres://user:hunter2@127.0.0.1:1/none", dir, interceptor.Funcs{},
		append(secret, "--timeout", "100ms")...)
	assert.Contains(t, away, "the database was not ready within 100ms")
	assert.NotContains(t, away, "hunter2")
	code, _, errOut := command(func(out, errOut io.Writer) int {
		args := append([]string{"setup", "shop", "--ca-dir", dir}, secret...)
		return runClusters(t.Context(), args, url, noKube, out, errOut)
	})
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "there is no cluster")
}

func TestAgentCA_Secret(t *testing.T) {
	// Helm can create the Secret first, so that a Role can name it.
	empty := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "sartor", Name: "empty"}, Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{"tls.crt": nil, "tls.key": nil}}
	broken := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "sartor", Name: "broken"},
		Data: map[string][]byte{"tls.crt": []byte("x")}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(empty, broken).Build()
	do := func(what, name string) (code int, out, errOut string) {
		return command(func(out, errOut io.Writer) int {
			return runAgentCA(t.Context(), []string{what, "--secret", "sartor/" + name}, kubeOf(c), out, errOut)
		})
	}
	code, _, errOut := do("hash", "new")
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "has no certificate authority")
	for _, name := range []string{"new", "empty"} {
		var wg sync.WaitGroup
		var mu sync.Mutex
		hashes := map[string]bool{}
		for range 5 {
			wg.Go(func() {
				code, out, errOut := do("create", name)
				assert.Zero(t, code, errOut)
				assert.NotContains(t, out+errOut, "PRIVATE")
				mu.Lock()
				defer mu.Unlock()
				hashes[out] = true
			})
		}
		wg.Wait()
		assert.Len(t, hashes, 1, "the first one stays")
		secret := secretOf(t, c, name)
		assert.Equal(t, corev1.SecretTypeTLS, secret.Type)
		a, err := pki.ParseAuthority(secret.Data["tls.crt"], secret.Data["tls.key"], nil)
		require.NoError(t, err)
		assert.True(t, hashes[a.Pin()+"\n"])
		_, out, _ := do("hash", name)
		assert.Equal(t, a.Pin()+"\n", out)
	}
	code, _, errOut = do("create", "broken")
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut, "sartor/broken")
	assert.Equal(t, "x", string(secretOf(t, c, "broken").Data["tls.crt"]))
}

// After it was removed, a cluster is unknown, so the next setup begins again.
func TestClusters_SetupAfterRemove(t *testing.T) {
	db := databasetest.New(t)
	store := clusters.NewStore(db)
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	setup := func() clusters.SetupResult {
		result, err := store.Setup(t.Context(), "shop", actor.Actor{Kind: actor.System}, time.Hour,
			&agentSecret{client: c, name: secretName{Namespace: "sartor", Name: "token"}})
		require.NoError(t, err)
		return result
	}
	assert.Equal(t, clusters.SetupNewToken, setup())
	require.NoError(t, store.Remove(t.Context(), "shop", keysActor))
	assert.Equal(t, clusters.SetupNewToken, setup())
	assert.Equal(t, clusters.SetupHasToken, setup())
}
