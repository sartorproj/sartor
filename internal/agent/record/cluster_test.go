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

package record

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/targetkind"
)

// watches makes the watches of a kind short, and can refuse them.
type watches struct {
	next    http.RoundTripper
	kind    string
	refused atomic.Bool
	// failed is how many watches were refused.
	failed  atomic.Int32
	expired atomic.Int32
}

func (w *watches) RoundTrip(q *http.Request) (*http.Response, error) {
	query := q.URL.Query()
	if query.Get("watch") == "" || !strings.HasSuffix(q.URL.Path, "/"+w.kind) {
		return w.next.RoundTrip(q)
	}
	if w.refused.Load() {
		w.failed.Add(1)
		return &http.Response{StatusCode: http.StatusTooManyRequests, Status: "429", Header: http.Header{}, Body: io.NopCloser(strings.NewReader("busy")), Request: q}, nil
	}
	q = q.Clone(q.Context())
	query.Set("timeoutSeconds", "4") // 5 to 10 minutes otherwise
	q.URL.RawQuery = query.Encode()
	res, err := w.next.RoundTrip(q)
	if err == nil && res.StatusCode == http.StatusOK && query.Get("sendInitialEvents") == "" {
		res.Body = &expiring{ReadCloser: res.Body, expired: &w.expired}
	}
	return res, err
}

// expiring counts the watches that couldn't go on where the last one ended.
type expiring struct {
	io.ReadCloser
	expired *atomic.Int32
}

func (b *expiring) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if strings.Contains(string(p[:n]), `"reason":"Expired"`) {
		b.expired.Add(1)
	}
	return n, err
}

// startCluster records the changes of an API server that forgets old versions soon.
func startCluster(t *testing.T, kind string, settings map[string]string) (*Recorder, *watches) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("needs the envtest binaries in KUBEBUILDER_ASSETS")
	}
	env := &envtest.Environment{}
	env.ControlPlane.GetAPIServer().Configure().Set("etcd-compaction-interval", "1s")
	for k, v := range settings {
		env.ControlPlane.GetAPIServer().Configure().Set(k, v)
	}
	config, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	config.QPS, config.Burst = 1000, 1000
	admin := dynamic.NewForConfigOrDie(config)
	w := &watches{kind: kind}
	agent := rest.CopyConfig(config)
	agent.Wrap(func(next http.RoundTripper) http.RoundTripper { w.next = next; return w })
	r := record(t, agent, true)
	go func() { // so that versions go on, as in every cluster
		accounts := admin.Resource(schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}).Namespace("default")
		for i := 0; t.Context().Err() == nil; i++ {
			_, _ = accounts.Create(t.Context(), &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "ServiceAccount", "metadata": map[string]any{"name": fmt.Sprint("a", i)},
			}}, metav1.CreateOptions{})
			time.Sleep(200 * time.Millisecond)
		}
	}()
	return r, w
}

// record records the changes of a cluster, and returns when everything was read once.
func record(t *testing.T, config *rest.Config, configs bool) *Recorder {
	t.Helper()
	client := dynamic.NewForConfigOrDie(config)
	kinds, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	all := collect.All(kinds)
	r := New(client, all, configs, logr.Discard())
	runner := collect.NewRunner(client, discovery.NewDiscoveryClientForConfigOrDie(config), logr.Discard())
	go runner.Run(t.Context(), append(all, r.Collectors()...))
	go r.Run(t.Context())
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return !r.since.IsZero()
	}, 2*time.Minute, 50*time.Millisecond)
	return r
}

func TestRecorder_QuietClusterHasNoGaps(t *testing.T) {
	r, w := startCluster(t, "events", nil)
	require.Eventually(t, func() bool { return w.expired.Load() >= 2 }, time.Minute, 100*time.Millisecond, "events are listed again and again")
	batch, _ := r.Next(1<<20, 1)
	assert.NotNil(t, batch)
	assert.Empty(t, batch.GetGaps())
}

func TestRecorder_GapUntilWatchWorks(t *testing.T) {
	r, w := startCluster(t, "nodes", map[string]string{"watch-cache": "false"})
	w.refused.Store(true)
	require.Eventually(t, func() bool { return w.failed.Load() > 0 }, 30*time.Second, 5*time.Millisecond)
	began := time.Now()
	time.Sleep(6 * time.Second)
	ended := time.Now()
	w.refused.Store(false)
	var gap *agentv1.RecordingGap
	require.Eventually(t, func() bool {
		batch, _ := r.Next(1<<20, 1)
		for _, g := range batch.GetGaps() {
			// There can be short ones from before, because versions are forgotten so soon.
			if g.GetTo() != nil && g.GetTo().AsTime().After(ended) {
				gap = g
				return true
			}
		}
		return false
	}, time.Minute, 50*time.Millisecond)
	assert.Positive(t, w.expired.Load(), "the watch was accepted before it turned out to be too old")
	assert.Equal(t, []agentv1.ChangeKind{node}, gap.GetKinds())
	from := gap.GetFrom().AsTime()
	assert.False(t, from.After(began), "since the first watch that failed")
	assert.WithinDuration(t, began, from, 10*time.Second, "or the one before it, if that never worked")
}

const (
	configMapsVariable = "SARTOR_TEST_CONFIG_MAPS" // such as 250x500000
	clusterVariable    = "SARTOR_TEST_CLUSTER"
	configsVariable    = "SARTOR_TEST_RECORD_CONFIG"
)

// TestMemoryOfConfigMaps measures how much memory a process needs for ConfigMaps. It takes
// a while, so it only runs with their number and size in a variable.
func TestMemoryOfConfigMaps(t *testing.T) {
	var n, size int
	if _, err := fmt.Sscanf(os.Getenv(configMapsVariable), "%dx%d", &n, &size); err != nil {
		t.Skip("needs a number and a size in " + configMapsVariable)
	}
	env := &envtest.Environment{}
	config, err := env.Start()
	require.NoError(t, err)
	defer func() { _ = env.Stop() }()
	config.QPS, config.Burst = 1000, 1000
	client := dynamic.NewForConfigOrDie(config).Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace("default")
	for i := range n {
		text := make([]byte, size)
		for j := range text {
			text[j] = byte('a' + rand.IntN(26))
		}
		for { // etcd is slower than this
			_, err := client.Create(t.Context(), &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": fmt.Sprint("c", i)}, "data": map[string]any{"dashboard.json": string(text)},
			}}, metav1.CreateOptions{})
			if err == nil || apierrors.IsAlreadyExists(err) {
				break
			}
			require.NoError(t, errors.Join(t.Context().Err(), err))
		}
	}
	file := clientcmdapi.NewConfig()
	file.Clusters["a"] = &clientcmdapi.Cluster{Server: config.Host, CertificateAuthorityData: config.CAData}
	file.AuthInfos["a"] = &clientcmdapi.AuthInfo{ClientCertificateData: config.CertData, ClientKeyData: config.KeyData}
	file.Contexts["a"] = &clientcmdapi.Context{Cluster: "a", AuthInfo: "a"}
	file.CurrentContext = "a"
	path := t.TempDir() + "/config"
	require.NoError(t, clientcmd.WriteToFile(*file, path))
	for _, configs := range []string{"", "yes"} {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMemoryOfConfigMaps_Child$", "-test.v")
		child.Env = append(os.Environ(), clusterVariable+"="+path, configsVariable+"="+configs)
		out, err := child.CombinedOutput()
		require.NoError(t, err, string(out))
		_, peak, _ := strings.Cut(string(out), "VmHWM:")
		var kib int
		_, err = fmt.Sscan(peak, &kib)
		require.NoError(t, err)
		t.Logf("%d ConfigMaps of %d bytes, recorded: %t, peak: %d MiB", n, size, configs != "", kib>>10)
		assert.Less(t, kib, 256<<10, "the memory limit of the agent")
	}
}

func TestMemoryOfConfigMaps_Child(t *testing.T) {
	path := os.Getenv(clusterVariable)
	if path == "" {
		t.Skip("TestMemoryOfConfigMaps runs it")
	}
	config, err := clientcmd.BuildConfigFromFlags("", path)
	require.NoError(t, err)
	config.QPS, config.Burst = 100, 100
	r := record(t, config, os.Getenv(configsVariable) != "")
	time.Sleep(3 * time.Second)
	r.mu.Lock()
	defer r.mu.Unlock()
	status, err := os.ReadFile("/proc/self/status")
	require.NoError(t, err)
	t.Logf("%d ConfigMaps\n%s", len(r.configMaps), status)
}
