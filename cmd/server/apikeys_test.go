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
	"net/http"
	"net/http/httptest"
	"slices"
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
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/sartorproj/sartor/internal/server/api"
	"github.com/sartorproj/sartor/internal/service"
)

// secretReader is a Kubernetes API that holds one Secret, or none when data is
// nil, and can fail.
type secretReader struct {
	client.Reader
	mu    sync.Mutex
	data  map[string]string
	err   error
	reads int
}

func (r *secretReader) set(data map[string]string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.data, r.err = data, err
}

func (r *secretReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	if r.err != nil {
		return r.err
	}
	c := fake.NewClientBuilder().WithScheme(scheme)
	if r.data != nil {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}, Data: map[string][]byte{}}
		for name, value := range r.data {
			secret.Data[name] = []byte(value)
		}
		c = c.WithObjects(secret)
	}
	return c.Build().Get(ctx, key, obj, opts...)
}

var (
	errAPIDown   = errors.New("connection refused")
	errForbidden = apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, defaultAPIKeySecretName, errors.New("no"))
)

func TestAPIKeySecret_Load(t *testing.T) {
	for _, tt := range []struct {
		name, secret string
		data         map[string]string
		err          error
		want         map[string]bool
		wantErr      string
	}{
		// Not configured: the server is open.
		{name: "default Secret missing", secret: defaultAPIKeySecretName},
		{name: "Secret empty", secret: defaultAPIKeySecretName, data: map[string]string{}},
		{name: "other Secret empty", secret: "my-keys", data: map[string]string{}},
		{name: "no Secret name", secret: "", err: errAPIDown},

		{name: "keys", secret: "my-keys", data: map[string]string{"api-key": "a", "key-2": "b\n", "key-3": "", "note": "c"},
			want: map[string]bool{"a": true, "b": true}},

		{name: "other Secret missing", secret: "my-keys", wantErr: "create it"},
		{name: "entries with other names", secret: defaultAPIKeySecretName, data: map[string]string{"token": "a"}, wantErr: "no usable API key"},
		{name: "entry without a value", secret: defaultAPIKeySecretName, data: map[string]string{"api-key": " \n"}, wantErr: "no usable API key"},
		{name: "access denied", secret: defaultAPIKeySecretName, err: errForbidden, wantErr: `grant "get"`},
		{name: "API down", secret: defaultAPIKeySecretName, err: errAPIDown, wantErr: "connection refused"},
		{name: "API too slow", secret: defaultAPIKeySecretName, err: context.DeadlineExceeded, wantErr: "deadline exceeded"},
		{name: "API error", secret: defaultAPIKeySecretName, err: apierrors.NewInternalError(errors.New("etcd")), wantErr: "etcd"},
		{name: "unauthorized", secret: defaultAPIKeySecretName, err: apierrors.NewUnauthorized("expired"), wantErr: "expired"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := apiKeySecret{reader: &secretReader{data: tt.data, err: tt.err}, namespace: "sartor-system", name: tt.secret}
			keys, err := s.load(context.Background())
			assert.Equal(t, tt.want, keys)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
			assert.ErrorContains(t, err, "sartor-system/"+tt.secret)
		})
	}
}

// A 404 of something in front of the Kubernetes API is not a missing Secret.
func TestAPIKeySecret_NotFoundOfAProxy(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		open       bool
	}{
		{"Kubernetes API", `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404,` +
			`"message":"secrets \"sartor-api-keys\" not found","details":{"name":"sartor-api-keys","kind":"secrets"}}`, true},
		{"proxy", "404 page not found", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api":
					_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
				case "/apis":
					_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`))
				case "/api/v1":
					_, _ = w.Write([]byte(`{"kind":"APIResourceList","groupVersion":"v1","resources":[` +
						`{"name":"secrets","namespaced":true,"kind":"Secret","verbs":["get"]}]}`))
				default:
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(tt.body))
				}
			}))
			defer srv.Close()
			c, err := client.New(&rest.Config{Host: srv.URL}, client.Options{Scheme: scheme})
			require.NoError(t, err)
			keys, err := apiKeySecret{reader: c, namespace: "sartor-system", name: defaultAPIKeySecretName}.load(context.Background())
			assert.Empty(t, keys)
			assert.Equal(t, tt.open, err == nil, "%v", err)
		})
	}
}

func TestAPIKeySecret_LoadAtStart(t *testing.T) {
	const timeout, period = 200 * time.Millisecond, 5 * time.Millisecond
	var log errorLog

	t.Run("the API comes back", func(t *testing.T) {
		r := &secretReader{err: errAPIDown}
		time.AfterFunc(timeout/4, func() { r.set(map[string]string{"api-key": "a"}, nil) })
		keys, err := apiKeySecret{reader: r, name: defaultAPIKeySecretName}.loadAtStart(context.Background(), 20*timeout, period, log.logger())
		require.NoError(t, err)
		assert.Equal(t, map[string]bool{"a": true}, keys)
		assert.Greater(t, r.reads, 1)
	})
	t.Run("the API stays down", func(t *testing.T) {
		r := &secretReader{err: errAPIDown}
		keys, err := apiKeySecret{reader: r, name: defaultAPIKeySecretName}.loadAtStart(context.Background(), timeout, period, log.logger())
		require.ErrorIs(t, err, errAPIDown)
		assert.Nil(t, keys)
		assert.Greater(t, r.reads, 1)
	})
	t.Run("no keys", func(t *testing.T) {
		r := &secretReader{}
		keys, err := apiKeySecret{reader: r, name: defaultAPIKeySecretName}.loadAtStart(context.Background(), timeout, period, log.logger())
		require.NoError(t, err)
		assert.Empty(t, keys)
		assert.Equal(t, 1, r.reads, "an install without keys starts right away")
	})
}

// The Secret changes while the server runs.
func TestAPIKeySecret_Watch(t *testing.T) {
	r := &secretReader{}
	secret := apiKeySecret{reader: r, namespace: "sartor-system", name: defaultAPIKeySecretName}
	apiHandler := api.NewHandler(fake.NewClientBuilder().WithScheme(scheme).Build())
	h := &swapHandler{}
	apply := func(keys map[string]bool) {
		h.use(apiHandler, handlerOptions{enableMCP: true}, keys, true, logr.Discard())
	}
	apply(nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var log errorLog
	go func() {
		defer close(done)
		secret.watch(ctx, nil, time.Millisecond, log.logger(), apply)
	}()
	defer func() { cancel(); <-done }()

	const ok, missing, invalid = http.StatusOK, http.StatusUnauthorized, http.StatusForbidden
	for _, step := range []struct {
		name               string
		data               map[string]string
		err                error
		none, first, other int // status without a key, with "first" and with "other"
	}{
		{"no Secret", nil, nil, ok, ok, ok},
		{"API down without keys", nil, errAPIDown, ok, ok, ok},
		{"Secret without a usable key", map[string]string{"token": "first"}, nil, missing, invalid, invalid},
		{"API down after that", nil, errAPIDown, missing, invalid, invalid},
		{"entry renamed", map[string]string{"api-key": "first"}, nil, missing, ok, invalid},
		{"second key", map[string]string{"api-key": "first", "key-2": "other"}, nil, missing, ok, ok},
		{"first key removed", map[string]string{"key-2": "other"}, nil, missing, invalid, ok},
		{"Secret deleted", nil, nil, missing, invalid, ok},
		{"Secret emptied", map[string]string{}, nil, missing, invalid, ok},
		{"access denied", nil, errForbidden, missing, invalid, ok},
		{"Secret without a usable key again", map[string]string{"token": "first"}, nil, missing, invalid, ok},
		{"Secret created again", map[string]string{"api-key": "first"}, nil, missing, ok, invalid},
	} {
		r.set(step.data, step.err)
		r.mu.Lock()
		reads := r.reads
		r.mu.Unlock()
		// Two more reads: the result of the first one is applied by then.
		require.Eventually(t, func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.reads >= reads+2 }, 5*time.Second, time.Millisecond)
		for key, want := range map[string]int{"": step.none, "first": step.first, "other": step.other} {
			headers := map[string]string{}
			if key != "" {
				headers = bearer(key)
			}
			assert.Equal(t, want, do(h, http.MethodPost, mcpPath, headers, initializeBody).Code, "%s: /mcp with %q", step.name, key)
			if want == invalid {
				want = http.StatusUnauthorized // Only MCP answers with the other one.
			}
			assert.Equal(t, want, do(h, http.MethodGet, "/api/v2/strategies", headers, "").Code, "%s: API with %q", step.name, key)
		}
	}
}

// The write tool follows the API keys, also when they change while the server
// runs.
func TestSwapHandler_Use(t *testing.T) {
	apiHandler := api.NewHandler(fake.NewClientBuilder().WithScheme(scheme).Build())
	writes := &service.ApplyOptions{ControllerNamespace: "sartor-system"}
	h := &swapHandler{}
	srv := httptest.NewServer(h)
	defer srv.Close()

	for _, step := range []struct {
		name   string
		keys   map[string]bool
		log    string
		denied bool
		want   bool
	}{
		{name: "no keys", log: "No API keys loaded"},
		{name: "keys", keys: testKeys, log: "Loaded API keys", want: true},
		{name: "no usable key", keys: rejectAll, denied: true},
	} {
		t.Run(step.name, func(t *testing.T) {
			var log errorLog
			h.use(apiHandler, handlerOptions{enableMCP: true, mcpWrites: writes}, step.keys, true, log.logger())
			assert.Contains(t, log.infos[0], step.log)
			cs, err := connect(t, srv.URL+mcpPath, bearer(testAPIKey))
			if step.denied {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, step.want, slices.Contains(listToolNames(t, cs), applyTool))
		})
	}
}

func TestSwapHandler_Start(t *testing.T) {
	apiHandler := api.NewHandler(fake.NewClientBuilder().WithScheme(scheme).Build())
	timing := apiKeyTiming{startTimeout: 50 * time.Millisecond, retry: time.Millisecond, reload: time.Millisecond}
	r := &secretReader{err: errAPIDown}
	secret := apiKeySecret{reader: r, namespace: "sartor-system", name: defaultAPIKeySecretName}

	h := &swapHandler{}
	err := h.start(t.Context(), secret, timing, apiHandler, handlerOptions{enableMCP: true}, true, logr.Discard())
	require.ErrorIs(t, err, errAPIDown)
	assert.Nil(t, h.current.Load(), "nothing is served")

	r.set(map[string]string{"api-key": "first"}, nil)
	require.NoError(t, h.start(t.Context(), secret, timing, apiHandler, handlerOptions{enableMCP: true}, true, logr.Discard()))
	status := func(key string) int { return do(h, http.MethodPost, mcpPath, bearer(key), initializeBody).Code }
	assert.Equal(t, http.StatusOK, status("first"))
	r.set(map[string]string{"api-key": "second"}, nil)
	require.Eventually(t, func() bool { return status("second") == http.StatusOK }, 5*time.Second, time.Millisecond)
	assert.Equal(t, http.StatusForbidden, status("first"))
}

// Command lines written for earlier versions keep working.
func TestAccessFlags(t *testing.T) {
	defaults := accessFlags{
		apiKeySecretName: defaultAPIKeySecretName, apiKeySecretNamespace: "sartor-system", enableMCP: true, mcpAuth: true,
	}
	for _, tt := range []struct {
		args []string
		want func(*accessFlags)
	}{
		{nil, func(*accessFlags) {}},
		{[]string{"--mcp-auth"}, func(*accessFlags) {}},
		{[]string{"--mcp-auth=true"}, func(*accessFlags) {}},
		{[]string{"--mcp-auth=false"}, func(f *accessFlags) { f.mcpAuth = false }},
		{[]string{"--mcp-auth=true", "--mcp-allow-writes"}, func(f *accessFlags) { f.mcpAllowWrites = true }},
		{[]string{"--enable-mcp=false"}, func(f *accessFlags) { f.enableMCP = false }},
		{[]string{"--api-key-secret-name="}, func(f *accessFlags) { f.apiKeySecretName = "" }},
	} {
		want := defaults
		tt.want(&want)
		var got accessFlags
		fs := flag.NewFlagSet("server", flag.ContinueOnError)
		got.bind(fs)
		require.NoError(t, fs.Parse(tt.args), "%v", tt.args)
		assert.Equal(t, want, got, "%v", tt.args)
	}
}
