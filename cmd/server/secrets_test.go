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
	"encoding/base64"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/sartorproj/sartor/internal/webhook"
)

func createSecrets(t *testing.T, c client.Client, args ...string) (code int, said string) {
	t.Helper()
	if len(args) == 0 {
		args = []string{
			"create", "--database-password", "sartor/db", "--encryption-key", "sartor/key",
			"--database-volume", "sartor/volume", "--agent-ca", "sartor/ca", "--server", "sartor/server",
		}
	}
	code, _, said = command(func(_, errOut io.Writer) int { return runSecrets(t.Context(), args, kubeOf(c), errOut) })
	return code, said
}

func meta(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: "sartor", Name: name} }

func serverWith(env ...corev1.EnvVar) *appsv1.Deployment {
	d := &appsv1.Deployment{ObjectMeta: meta("server")}
	d.Spec.Template.Spec.Containers = []corev1.Container{{Name: "server", Env: env}}
	return d
}

func TestSecrets_Create(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(serverWith()).Build()
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			code, said := createSecrets(t, c)
			assert.Zero(t, code, said)
		})
	}
	wg.Wait()
	password, key := secretOf(t, c, "db"), secretOf(t, c, "key")
	assert.Len(t, password.Data["password"], 26)
	_, err := webhook.NewSealer(string(key.Data["key"]))
	require.NoError(t, err)
	raw, err := base64.StdEncoding.DecodeString(string(key.Data["key"]))
	require.NoError(t, err)
	assert.Len(t, raw, 32)

	// The installation uses them now.
	for _, o := range []client.Object{
		&corev1.PersistentVolumeClaim{ObjectMeta: meta("volume")}, &corev1.Secret{ObjectMeta: meta("ca")},
	} {
		require.NoError(t, c.Create(t.Context(), o))
	}
	code, said := createSecrets(t, c)
	require.Zero(t, code, said)
	assert.Contains(t, said, "The Secret sartor/key with the encryption key exists")
	assert.NotContains(t, said, string(password.Data["password"]))
	assert.NotContains(t, said, string(key.Data["key"]))
	assert.Equal(t, password, secretOf(t, c, "db"))
	assert.Equal(t, key, secretOf(t, c, "key"))
}

func TestSecrets_Lost(t *testing.T) {
	password := &corev1.Secret{ObjectMeta: meta("db"), Data: map[string][]byte{"password": []byte("x")}}
	key := &corev1.Secret{ObjectMeta: meta("key"), Data: map[string][]byte{"key": []byte("x")}}
	volume := &corev1.PersistentVolumeClaim{ObjectMeta: meta("volume")}
	for name, test := range map[string]struct {
		objects []client.Object
		wants   []string
	}{
		"password": {[]client.Object{volume, key}, []string{"sartor/db", "the volume sartor/volume", "the old password"}},
		"key, with its volume": {[]client.Object{volume, password}, []string{
			"sartor/key", "the volume sartor/volume", "can't be read with a new one"}},
		"key, with its authority": {[]client.Object{&corev1.Secret{ObjectMeta: meta("ca")}}, []string{
			"sartor/key", "the Secret sartor/ca"}},
		"key, with its server": {[]client.Object{serverWith(corev1.EnvVar{Name: webhook.KeyVariable})}, []string{
			"sartor/key", "the Deployment sartor/server"}},
		"empty": {[]client.Object{&corev1.Secret{ObjectMeta: meta("key")}}, []string{
			"sartor/key exists, but its field key is missing"}},
	} {
		t.Run(name, func(t *testing.T) {
			created := 0
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(test.objects...).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					created++
					return nil
				},
			}).Build()
			code, said := createSecrets(t, c)
			assert.Equal(t, 1, code)
			for _, want := range test.wants {
				assert.Contains(t, said, want)
			}
			assert.Zero(t, created, "also not the other one")
		})
	}
}

func TestSecrets_Mistakes(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(
			ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption,
		) error {
			if _, ok := o.(*corev1.PersistentVolumeClaim); ok {
				return errors.New("no permission")
			}
			return c.Get(ctx, key, o, opts...)
		},
	}).Build()
	code, said := createSecrets(t, c)
	assert.Equal(t, 1, code)
	assert.Contains(t, said, "looking for the volume sartor/volume: no permission")
	code, said = createSecrets(t, c, "create")
	assert.Equal(t, 1, code)
	assert.Contains(t, said, "are needed")
	code, _ = createSecrets(t, c, "delete")
	assert.Equal(t, 2, code)
	code, said = createSecrets(t, c, "create", "--database-password", "sartor/only")
	assert.Zero(t, code, said)
}
