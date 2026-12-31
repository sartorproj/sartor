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

package forecast

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agentlink"
	load "github.com/sartorproj/sartor/internal/forecast"
)

var (
	start = time.Date(2026, 3, 11, 8, 0, 0, 0, time.UTC)
	api   = types.NamespacedName{Namespace: "shop", Name: "api"}
)

// world is a cluster with pods of the agent, at a time that the test sets.
type world struct {
	t         *testing.T
	client    client.WithWatch
	now       atomic.Int64
	objects   *collect.Collector
	workloads *collect.Collector
}

func newWorld(t *testing.T) *world {
	w := &world{
		t: t, client: fake.NewClientBuilder().Build(),
		objects:   collect.Own(collect.CapabilityScaledObject, "keda.sh", "ScaledObject"),
		workloads: collect.Own("workloads", "apps", "Deployment"),
	}
	w.at(start)
	w.scale("70", "1", 50, true)
	return w
}

func (w *world) at(t time.Time) { w.now.Store(t.UnixNano()) }

// scale sets the target, the request and the maximum of the workload api.
func (w *world) scale(target, request string, highest int, reads bool) {
	w.t.Helper()
	triggers := []any{map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": target}}}
	if reads {
		triggers = append(triggers, map[string]any{"type": "metrics-api", "name": agentlink.ForecastTrigger})
	}
	set(w.t, w.objects, agentlink.Key{Group: "keda.sh", Kind: "ScaledObject", Namespace: "shop", Name: "api"}, map[string]any{
		"spec": map[string]any{"scaleTargetRef": map[string]any{"name": "web"}, "maxReplicaCount": highest, "triggers": triggers},
	})
	set(w.t, w.workloads, agentlink.Key{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "web"}, map[string]any{
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{
			map[string]any{"name": "app", "resources": map[string]any{"requests": map[string]any{"cpu": request}}},
		}}}},
	})
}

func set(t *testing.T, c *collect.Collector, k agentlink.Key, content any) {
	t.Helper()
	require.NoError(t, c.Set(map[agentlink.Key]collect.OwnObject{k: {Content: content, Stable: content}}))
}

func (w *world) inputs() (inputs string) {
	w.t.Helper()
	content := func(c *collect.Collector) (out []byte) {
		c.Items(func(i *collect.Item) { out = i.Object.GetContent() })
		return out
	}
	inputs, err := agentlink.ScalingInputs(content(w.objects), content(w.workloads))
	require.NoError(w.t, err)
	return inputs
}

// pod starts a pod of the agent. The returned function makes it the leader.
func (w *world) pod() (*Store, func()) {
	elected := make(chan struct{})
	s := New(Options{
		Client: w.client, Namespace: "sartor", Collectors: []*collect.Collector{w.objects, w.workloads}, Elected: elected,
		Log: testr.New(w.t), Now: func() time.Time { return time.Unix(0, w.now.Load()) },
	})
	s.timing = timing{tick: 2 * time.Millisecond}
	ctx, cancel := context.WithCancel(w.t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Start(ctx) }()
	w.t.Cleanup(func() { cancel(); assert.NoError(w.t, <-done) })
	<-s.loaded
	return s, func() { close(elected); <-s.ready }
}

func (w *world) leader() *Store {
	s, lead := w.pod()
	lead()
	return s
}

// forecast needs 4 pods for an hour and then 60.
func (w *world) forecast() *agentv1.Forecast {
	return &agentv1.Forecast{
		Namespace: api.Namespace, ScaledObject: api.Name, Start: timestamppb.New(start), Step: durationpb.New(5 * time.Minute),
		Runs: []*agentv1.PodRun{{Steps: 12, Pods: 4}, {Steps: 276, Pods: 60}}, ValidUntil: timestamppb.New(start.Add(24 * time.Hour)), Inputs: w.inputs(),
	}
}

func (w *world) take(s *Store, seen Seen, complete bool, list ...*agentv1.Forecast) {
	w.t.Helper()
	require.NoError(w.t, s.Take(w.t.Context(), &agentv1.Forecasts{Forecasts: list, Complete: complete}, seen))
}

func (w *world) eventually(s *Store, pods int32, reason load.AnswerReason) {
	w.t.Helper()
	require.EventuallyWithT(w.t, func(c *assert.CollectT) {
		a := s.Answer(api)
		assert.Equal(c, reason, a.Reason)
		assert.Equal(c, pods, a.Pods)
	}, 5*time.Second, 2*time.Millisecond)
}

func TestStore_Answer(t *testing.T) {
	w := newWorld(t)
	s := w.leader()
	assert.Equal(t, load.Answer{Pods: 1, Reason: load.AnswerNotReceived}, s.Answer(api))
	w.take(s, Seen{}, true, w.forecast())
	w.eventually(s, 4, load.AnswerForecast)
	assert.Equal(t, start.Add(24*time.Hour), *s.Answer(api).ValidUntil)

	w.at(start.Add(-10 * time.Minute))
	w.eventually(s, 4, load.AnswerForecast) // The clocks can differ a little.
	w.at(start.Add(-time.Hour))
	w.eventually(s, 1, load.AnswerExpired)
	w.at(start.Add(time.Hour - time.Second))
	w.eventually(s, 4, load.AnswerForecast)
	w.at(start.Add(time.Hour))
	w.eventually(s, 50, load.AnswerForecast) // Not more than the maximum.
	w.at(start.Add(24*time.Hour - time.Second))
	w.eventually(s, 50, load.AnswerForecast)
	w.at(start.Add(24 * time.Hour))
	w.eventually(s, 1, load.AnswerExpired)
	w.at(start.Add(time.Hour))

	// Whoever changes the maximum gets the new one, without another forecast.
	w.scale("70", "1", 55, true)
	w.eventually(s, 55, load.AnswerForecast)
	// With another target or request, the number of pods would be wrong.
	w.scale("60", "1", 55, true)
	w.eventually(s, 1, load.AnswerTargetChanged)
	w.scale("70", "2", 55, true)
	w.eventually(s, 1, load.AnswerTargetChanged)
	w.scale("70", "1000m", 55, true)
	w.eventually(s, 55, load.AnswerForecast)
	w.scale("70", "2", 55, true)
	w.eventually(s, 1, load.AnswerTargetChanged)
	w.take(s, Seen{}, false, w.forecast())
	w.eventually(s, 55, load.AnswerForecast)

	f := w.forecast()
	f.Withheld = agentv1.ForecastWithheld_FORECAST_WITHHELD_NOT_ACCURATE
	w.take(s, Seen{}, false, f)
	w.eventually(s, 1, load.AnswerNotAccurate)
	f = &agentv1.Forecast{Namespace: api.Namespace, ScaledObject: api.Name, Withheld: agentv1.ForecastWithheld_FORECAST_WITHHELD_OFF}
	w.take(s, Seen{}, false, f)
	w.eventually(s, 1, load.AnswerOff)
}

func TestStore_Clock(t *testing.T) {
	w := newWorld(t)
	s := w.leader()
	w.take(s, Seen{}, true, w.forecast())
	for _, ahead := range []time.Duration{-14 * time.Minute, 14 * time.Minute} {
		s.SetServerTime(start.Add(-ahead))
		assert.Equal(t, load.AnswerForecast, s.Answer(api).Reason, "%s", ahead)
	}
	for _, ahead := range []time.Duration{-16 * time.Minute, 16 * time.Minute} {
		s.SetServerTime(start.Add(-ahead))
		assert.Equal(t, load.Answer{Pods: 1, Reason: load.AnswerClockWrong}, s.Answer(api), "%s", ahead)
	}
	s.SetServerTime(start)
	assert.Equal(t, load.AnswerForecast, s.Answer(api).Reason)
	s.SetClusterTime(start.Add(-time.Hour))
	assert.Equal(t, load.AnswerForecast, s.Answer(api).Reason, "that of the server counts")
}

// Only the pod that is connected to the server knows the time there. The others have a
// clock of their own, and answer KEDA too.
func TestStore_ClockWithoutServer(t *testing.T) {
	w := newWorld(t)
	w.take(w.leader(), Seen{}, true, w.forecast())
	s, _ := w.pod()
	w.eventually(s, 4, load.AnswerForecast)

	date := start.Add(-16 * time.Minute).Format(http.TimeFormat)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("Date", date) }))
	reader := &http.Client{Transport: s.ReadClock(http.DefaultTransport)}
	get := func() error {
		r, err := reader.Get(server.URL) //nolint:noctx // A test.
		if err == nil {
			err = r.Body.Close()
		}
		return err
	}
	require.NoError(t, get())
	assert.Equal(t, load.Answer{Pods: 1, Reason: load.AnswerClockWrong}, s.Answer(api))
	date = start.Add(-2 * time.Minute).Format(http.TimeFormat)
	require.NoError(t, get())
	assert.Equal(t, load.AnswerForecast, s.Answer(api).Reason)
	date = "now"
	require.NoError(t, get())
	server.Close()
	require.Error(t, get())
	assert.Equal(t, load.AnswerForecast, s.Answer(api).Reason, "what isn't known changes nothing")
}

// Two namespaces with the same file have the same address in their ScaledObjects. KEDA
// doesn't say for which one it asks, so nobody gets the forecast.
func TestStore_ReadByAnother(t *testing.T) {
	w := newWorld(t)
	s := w.leader()
	w.take(s, Seen{}, true, w.forecast())
	w.eventually(s, 4, load.AnswerForecast)
	object := func(url string) collect.OwnObject {
		content := map[string]any{"spec": map[string]any{"scaleTargetRef": map[string]any{"name": "web"}, "maxReplicaCount": 50, "triggers": []any{
			map[string]any{"type": "cpu", "metricType": "Utilization", "metadata": map[string]any{"value": "70"}},
			map[string]any{"type": "metrics-api", "name": agentlink.ForecastTrigger, "metadata": map[string]any{"url": url}},
		}}}
		return collect.OwnObject{Content: content, Stable: content}
	}
	key := func(namespace string) agentlink.Key {
		return agentlink.Key{Group: "keda.sh", Kind: "ScaledObject", Namespace: namespace, Name: "api"}
	}
	const address = "http://sartor-forecast.sartor.svc:8082"
	own := agentlink.ForecastURL(address, "shop", "api")
	require.NoError(t, w.objects.Set(map[agentlink.Key]collect.OwnObject{key("shop"): object(own), key("staging"): object(own)}))
	w.eventually(s, 1, load.AnswerReadByAnother)
	w.take(s, Seen{}, false, func() *agentv1.Forecast { f := w.forecast(); f.Runs[0].Pods = 5; return f }())
	assert.Equal(t, load.AnswerReadByAnother, s.Answer(api).Reason, "a new forecast doesn't change that")
	replica, _ := w.pod()
	w.eventually(replica, 1, load.AnswerReadByAnother)

	require.NoError(t, w.objects.Set(map[agentlink.Key]collect.OwnObject{
		key("shop"): object(own), key("staging"): object(agentlink.ForecastURL(address, "staging", "api")),
	}))
	w.eventually(s, 5, load.AnswerForecast)
}

// What isn't sent any more on a connection is forgotten, but only once all is there.
func TestStore_Complete(t *testing.T) {
	w := newWorld(t)
	s := w.leader()
	other := w.forecast()
	other.ScaledObject = "other"
	w.take(s, Seen{}, true, w.forecast(), other)
	seen := Seen{}
	w.take(s, seen, false, other)
	assert.Equal(t, load.AnswerForecast, s.Answer(api).Reason)
	w.take(s, seen, true)
	assert.Equal(t, load.AnswerNotReceived, s.Answer(api).Reason)
	assert.Equal(t, load.AnswerForecast, s.Answer(types.NamespacedName{Namespace: "shop", Name: "other"}).Reason)
}

func TestStore_Refused(t *testing.T) {
	w := newWorld(t)
	s := w.leader()
	for name, change := range map[string]func(*agentv1.Forecast){
		"it has no name":       func(f *agentv1.Forecast) { f.ScaledObject = "" },
		"it has no time":       func(f *agentv1.Forecast) { f.Step = durationpb.New(0) },
		"it has negative":      func(f *agentv1.Forecast) { f.Runs[0].Pods = -1 },
		"it has 0 steps":       func(f *agentv1.Forecast) { f.Runs = nil },
		"it has 1000000 steps": func(f *agentv1.Forecast) { f.Runs = []*agentv1.PodRun{{Steps: 1e6}} },
		"more than 25h":        func(f *agentv1.Forecast) { f.ValidUntil = timestamppb.New(start.Add(26 * time.Hour)) },
	} {
		w.take(s, Seen{}, true, w.forecast())
		f := w.forecast()
		change(f)
		err := s.Take(t.Context(), &agentv1.Forecasts{Forecasts: []*agentv1.Forecast{f}}, Seen{})
		require.ErrorContains(t, err, name)
		if f.ScaledObject != "" {
			assert.Equal(t, load.AnswerNotReceived, s.Answer(api).Reason, name)
		}
	}
}

// A new pod answers with what is stored, without the server and before it is the leader.
func TestStore_Restart(t *testing.T) {
	w := newWorld(t)
	first := w.leader()
	second, lead := w.pod()
	w.take(first, Seen{}, true, w.forecast())
	w.eventually(second, 4, load.AnswerForecast)
	third, _ := w.pod()
	assert.Equal(t, load.AnswerForecast, third.Answer(api).Reason, "from its first answer on")

	// All pods know what only the leader finds out.
	w.at(start.Add(time.Hour))
	w.scale("70", "1", 20, true)
	w.eventually(second, 20, load.AnswerForecast)
	w.scale("70", "3", 20, true)
	w.eventually(second, 1, load.AnswerTargetChanged)

	lead()
	w.take(second, Seen{}, true)
	w.eventually(third, 1, load.AnswerNotReceived)
}

// The API server is away when a pod starts. It must not answer 1 pod because of that.
func TestStore_ReadFails(t *testing.T) {
	w := newWorld(t)
	w.take(w.leader(), Seen{}, true, w.forecast())
	other, _ := w.pod()
	w.eventually(other, 4, load.AnswerForecast)

	var asked atomic.Int64
	w.client = interceptor.NewClient(w.client, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, o client.Object, opts ...client.GetOption) error {
			if asked.Add(1) <= 2*pieces {
				return errors.New("connection refused")
			}
			return c.Get(ctx, key, o, opts...)
		},
	})
	late, _ := w.pod()
	assert.Equal(t, load.AnswerForecast, late.Answer(api).Reason, "from its first answer on")

	asked.Store(-1 << 40)
	never, _ := w.pod()
	assert.Equal(t, load.AnswerNotReceived, never.Answer(api).Reason, "it doesn't wait forever")
}

func TestStore_BrokenConfigMap(t *testing.T) {
	w := newWorld(t)
	name := fmt.Sprintf(pieceName, pieceOf(api))
	require.NoError(t, w.client.Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "sartor", Name: name}, BinaryData: map[string][]byte{pieceField: []byte("broken")},
	}))
	s := w.leader()
	assert.Equal(t, load.AnswerNotReceived, s.Answer(api).Reason)
	w.take(s, Seen{}, true, w.forecast())
	other, _ := w.pod()
	w.eventually(other, 4, load.AnswerForecast)

	data, err := compressed([]storedForecast{{Forecast: []byte{}}})
	require.NoError(t, err)
	_, err = unpack(data)
	require.ErrorContains(t, err, "it has no name", "what the store itself wouldn't take")
}

// Without a change of anything but the numbers, there is at most one write in an hour.
func TestStore_Writes(t *testing.T) {
	w := newWorld(t)
	s := New(Options{Client: w.client, Namespace: "sartor", Log: testr.New(t), Now: func() time.Time { return time.Unix(0, w.now.Load()) }})
	close(s.ready)
	version := func() string {
		var m corev1.ConfigMap
		s.save(t.Context())
		require.NoError(t, w.client.Get(t.Context(), types.NamespacedName{Namespace: "sartor", Name: fmt.Sprintf(pieceName, pieceOf(api))}, &m))
		return m.ResourceVersion
	}
	f := w.forecast()
	w.take(s, Seen{}, true, f)
	first := version()
	f = w.forecast()
	f.Runs[0].Pods = 5
	w.take(s, Seen{}, true, f)
	w.at(start.Add(59 * time.Minute))
	assert.Equal(t, first, version())
	w.at(start.Add(time.Hour))
	second := version()
	assert.NotEqual(t, first, second)
	f = &agentv1.Forecast{Namespace: api.Namespace, ScaledObject: api.Name, Withheld: agentv1.ForecastWithheld_FORECAST_WITHHELD_OFF}
	w.take(s, Seen{}, true, f)
	assert.Equal(t, second, version())
	w.at(start.Add(61 * time.Minute))
	assert.NotEqual(t, second, version())
}

// While the API server takes no writes, the forecast stays due.
func TestStore_WriteFails(t *testing.T) {
	w := newWorld(t)
	var broken atomic.Bool
	s := New(Options{Namespace: "sartor", Log: testr.New(t), Now: func() time.Time { return time.Unix(0, w.now.Load()) }, Client: interceptor.NewClient(w.client, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			if broken.Load() {
				return errors.New("connection refused")
			}
			return c.Create(ctx, o, opts...)
		},
	})})
	close(s.ready)
	stored := func() bool {
		s.save(t.Context())
		err := w.client.Get(t.Context(), types.NamespacedName{Namespace: "sartor", Name: fmt.Sprintf(pieceName, pieceOf(api))}, &corev1.ConfigMap{})
		return err == nil
	}
	w.take(s, Seen{}, true, w.forecast())
	broken.Store(true)
	assert.False(t, stored())
	broken.Store(false)
	w.at(start.Add(time.Minute))
	assert.True(t, stored())
}

// What doesn't fit into the ConfigMaps is only in memory.
func TestStore_TooMany(t *testing.T) {
	w := newWorld(t)
	s := New(Options{Client: w.client, Namespace: "sartor", Log: testr.New(t), Now: func() time.Time { return start }})
	random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // A test.
	for i := 0; len(s.forecasts) < 1500; i++ {
		name := types.NamespacedName{Namespace: "shop", Name: fmt.Sprintf("workload-%d", i)}
		if pieceOf(name) != 0 {
			continue
		}
		f := w.forecast()
		f.ScaledObject, f.Runs = name.Name, nil
		for range 288 {
			f.Runs = append(f.Runs, &agentv1.PodRun{Steps: 1, Pods: random.Int32N(1 << 30)})
		}
		s.forecasts[name] = &entry{Forecast: f}
	}
	s.touch(types.NamespacedName{Namespace: "shop", Name: "workload"}, true)
	s.pieces[0].changed = true
	data, left, err := s.pack(0)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(data), maxPiece)
	list, err := unpack(data)
	require.NoError(t, err)
	assert.Positive(t, left)
	assert.Len(t, list, 1500-left)
	s.save(t.Context())
	assert.True(t, s.pieces[0].full)
}

// A ScaledObject or workload that can't be read doesn't change what KEDA gets for others,
// and its own forecast isn't taken for one that no longer fits.
func TestStore_UnreadableObjects(t *testing.T) {
	w := newWorld(t)
	s := New(Options{
		Client: w.client, Namespace: "sartor", Collectors: []*collect.Collector{w.objects, w.workloads},
		Log: testr.New(t), Now: func() time.Time { return time.Unix(0, w.now.Load()) },
	})
	close(s.ready)
	w.take(s, Seen{}, true, w.forecast())
	require.NoError(t, s.compare())
	assert.Equal(t, load.AnswerForecast, s.Answer(api).Reason)

	set(t, w.workloads, agentlink.Key{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "web"}, []int{1})
	require.ErrorContains(t, s.compare(), "shop/api")
	assert.Equal(t, load.AnswerForecast, s.Answer(api).Reason)
	set(t, w.objects, agentlink.Key{Group: "keda.sh", Kind: "ScaledObject", Namespace: "shop", Name: "api"}, map[string]any{"spec": 1})
	require.Error(t, s.compare())
	assert.Equal(t, load.AnswerForecast, s.Answer(api).Reason)
	s.lead(t.Context())

	// Long after it expired, it is forgotten.
	w.scale("70", "1", 50, true)
	w.at(start.Add(24*time.Hour + keepExpired + time.Minute))
	require.NoError(t, s.compare())
	assert.Equal(t, load.AnswerNotReceived, s.Answer(api).Reason)
}

// Before the stored forecasts are read, nothing is taken that they would replace.
func TestStore_TakeWaits(t *testing.T) {
	w := newWorld(t)
	s := New(Options{Client: w.client, Log: testr.New(t)})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.Take(ctx, &agentv1.Forecasts{Forecasts: []*agentv1.Forecast{w.forecast()}}, Seen{}), context.Canceled)
	assert.Empty(t, s.forecasts)
}

func TestServer_Start(t *testing.T) {
	w := newWorld(t)
	s, _ := w.pod()
	require.ErrorContains(t, Server{Store: s, Address: "nowhere"}.Start(t.Context()), "the address for forecasts")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Server{Store: s, Address: "127.0.0.1:0"}.Start(ctx) }()
	cancel()
	require.NoError(t, <-done)
	require.NoError(t, Server{Store: New(Options{Client: w.client, Log: testr.New(t)}), Address: "nowhere"}.Start(ctx), "it never had an answer")
}

func TestStore_Handler(t *testing.T) {
	w := newWorld(t)
	s := w.leader()
	w.take(s, Seen{}, true, w.forecast())
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	get := func(path string) (int, string) {
		r, err := http.Get(server.URL + path) //nolint:noctx // A test.
		require.NoError(t, err)
		defer func() { _ = r.Body.Close() }()
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.True(t, r.Close, "KEDA has to ask another pod next time")
		return r.StatusCode, string(body)
	}
	answer := func() (a agentlink.ForecastAnswer) {
		s.Answers.Items(func(i *collect.Item) { assert.NoError(t, json.Unmarshal(i.Object.GetContent(), &a)) })
		return a
	}
	require.Eventually(t, func() bool { return answer().Reason == "Forecast" }, 5*time.Second, time.Millisecond)
	assert.Nil(t, answer().LastReadAt)

	code, body := get("/v1/shop/api")
	assert.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, `{"pods": 4, "reason": "Forecast", "validUntil": "2026-03-12T08:00:00Z"}`, body)
	require.Eventually(t, func() bool { return answer().LastReadAt != nil }, 5*time.Second, time.Millisecond)
	assert.Equal(t, agentlink.ForecastAnswer{Kind: "Deployment", Name: "web", Reason: "Forecast", LastReadAt: &start}, answer())

	code, body = get("/v1/shop/unknown")
	assert.Equal(t, http.StatusOK, code, "an error would keep the autoscaler from removing pods")
	assert.JSONEq(t, `{"pods": 1, "reason": "NotReceived"}`, body)
	s.mu.RLock()
	assert.Len(t, s.reads, 1, "nobody can fill the memory")
	s.mu.RUnlock()

	// Without the trigger, the server isn't told anything.
	w.scale("70", "1", 50, false)
	require.Eventually(t, func() bool { return answer().Reason == "" }, 5*time.Second, time.Millisecond)
}

// The forecasts of 2,000 workloads that change all the time fit into the ConfigMaps.
func TestStore_Many(t *testing.T) {
	w := newWorld(t)
	s := w.leader()
	list := make([]*agentv1.Forecast, 0, 2000)
	random := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // A test.
	for i := range 2000 {
		f := w.forecast()
		f.ScaledObject, f.Runs = fmt.Sprintf("workload-%d", i), nil
		for range 288 {
			f.Runs = append(f.Runs, &agentv1.PodRun{Steps: 1, Pods: random.Int32N(100)})
		}
		list = append(list, f)
	}
	w.take(s, Seen{}, true, list...)
	for i := range pieces {
		s.mu.Lock()
		data, left, err := s.pack(i)
		s.mu.Unlock()
		require.NoError(t, err)
		assert.Zero(t, left)
		assert.LessOrEqual(t, len(data), maxPiece)
		t.Logf("piece %d: %d KiB", i, len(data)>>10)
	}
}
