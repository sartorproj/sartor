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

// Package integrationenv runs tests against real tools in a test cluster. See
// TESTING.md for how to start it; without one the tests are skipped.
package integrationenv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	kubeconfigEnv = "SARTOR_INTEGRATION_KUBECONFIG"
	// hostAddress is what the Service test-host of the cluster leads to.
	hostAddress = ":18080"
	namespace   = "integration-env"
	testCluster = "test-cluster"
)

// cluster returns a client of the test cluster.
func cluster(t *testing.T) client.Client {
	t.Helper()
	path := os.Getenv(kubeconfigEnv)
	if path == "" {
		t.Skipf("%s is not set", kubeconfigEnv)
	}
	config, err := clientcmd.BuildConfigFromFlags("", path)
	require.NoError(t, err)
	c, err := client.New(config, client.Options{})
	require.NoError(t, err)
	return c
}

// nodePort returns the address of a NodePort Service of the environment.
func nodePort(t *testing.T, c client.Client, port int) string {
	t.Helper()
	var nodes corev1.NodeList
	require.NoError(t, c.List(t.Context(), &nodes))
	for _, node := range nodes.Items {
		for _, address := range node.Status.Addresses {
			if address.Type == corev1.NodeInternalIP {
				return fmt.Sprintf("http://%s:%d", address.Address, port)
			}
		}
	}
	require.Fail(t, "the test cluster has no node with an internal address")
	return ""
}

// credential returns a password that up.sh generated.
func credential(t *testing.T, c client.Client, key string) string {
	t.Helper()
	return secretValue(t, c, "credentials", key)
}

func secretValue(t *testing.T, c client.Client, name, key string) string {
	t.Helper()
	var secret corev1.Secret
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: name}, &secret))
	require.NotEmpty(t, secret.Data[key])
	return string(secret.Data[key])
}

var host struct {
	once sync.Once
	mux  *http.ServeMux
	err  error
}

// serve handles requests that pods send to the Service test-host.
func serve(t *testing.T, pattern string, h http.Handler) {
	t.Helper()
	host.once.Do(func() {
		host.mux = http.NewServeMux()
		server := &http.Server{Addr: hostAddress, Handler: host.mux, ReadHeaderTimeout: 10 * time.Second}
		failed := make(chan error, 1)
		go func() { failed <- server.ListenAndServe() }()
		select {
		case host.err = <-failed:
		case <-time.After(200 * time.Millisecond):
		}
	})
	require.NoError(t, host.err)
	host.mux.Handle(pattern, h)
}

// eventually repeats try until it returns nil and reports its last error.
func eventually(t *testing.T, what string, timeout time.Duration, try func(ctx context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	start := time.Now()
	for {
		err := try(ctx)
		if err == nil {
			t.Logf("%s after %s", what, time.Since(start).Round(time.Second))
			return
		}
		select {
		case <-ctx.Done():
			require.NoError(t, err, "%s: not within %s", what, timeout)
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func rolledOut(t *testing.T, c client.Client, key client.ObjectKey) {
	t.Helper()
	eventually(t, key.Name+" is rolled out", 3*time.Minute, func(ctx context.Context) error {
		var d appsv1.Deployment
		if err := c.Get(ctx, key, &d); err != nil {
			return err
		}
		s := d.Status
		if s.ObservedGeneration < d.Generation || s.UpdatedReplicas != *d.Spec.Replicas || s.AvailableReplicas != *d.Spec.Replicas || s.Replicas != *d.Spec.Replicas {
			return fmt.Errorf("%s has the status %+v", key, s)
		}
		return nil
	})
}

// receiver takes the webhooks of Alertmanager. It stands in for Sartor's.
type receiver struct {
	token string

	mu         sync.Mutex
	deliveries []delivery
	// failures is how many of the next deliveries get the answer 503.
	failures int
	refused  int
}

// delivery has the fields of version 4 of Alertmanager's webhook that tell
// which workload an alert is about.
type delivery struct {
	Version  string `json:"version"`
	GroupKey string `json:"groupKey"`
	Status   string `json:"status"`
	Alerts   []struct {
		Status       string            `json:"status"`
		Labels       map[string]string `json:"labels"`
		Annotations  map[string]string `json:"annotations"`
		StartsAt     time.Time         `json:"startsAt"`
		EndsAt       time.Time         `json:"endsAt"`
		GeneratorURL string            `json:"generatorURL"`
		Fingerprint  string            `json:"fingerprint"`
	} `json:"alerts"`
}

func (r *receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil || req.Header.Get("Authorization") != "Bearer "+r.token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var d delivery
	if err := json.Unmarshal(body, &d); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if strings.Contains(string(body), storyNamespace) && r.failures > 0 {
		r.failures--
		r.refused++
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	r.deliveries = append(r.deliveries, d)
	w.WriteHeader(http.StatusAccepted)
}

// last returns the latest accepted delivery with the status that is about the
// namespace.
func (r *receiver) last(status, namespace string) (delivery, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.deliveries) - 1; i >= 0; i-- {
		d := r.deliveries[i]
		if d.Status == status && len(d.Alerts) > 0 && d.Alerts[0].Labels["namespace"] == namespace {
			return d, nil
		}
	}
	return delivery{}, fmt.Errorf("no %s alert of %s among %d deliveries, %d refused", status, namespace, len(r.deliveries), r.refused)
}
