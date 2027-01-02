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

package fleettest

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agent/apply"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/podvalues"
	"github.com/sartorproj/sartor/internal/server/agents"
)

// ErrLost is what the server gets instead of an answer that is lost.
var ErrLost = errors.New("the connection was lost")

// Applier is the part of an agent that applies changes. It takes and refuses messages like a real
// one, but doesn't touch pods: a test says with Go how far a change got, and with Report when the
// server learns about it.
type Applier struct {
	cluster *Cluster
	client  client.Client
	real    *apply.Applier

	limits podvalues.Limits

	mu sync.Mutex
	// Ahead is how much the clock of the server is ahead of the one of the agent.
	Ahead func() time.Duration
	// Lose is asked before and after each message that a real agent would get. When it returns
	// true, the message or its answer is lost.
	Lose func(answered bool) bool
	// Untried is true when no pod has shown yet that the values are good.
	Untried bool
	// messages are the ones that arrived.
	messages []any
}

// Apply lets the agent of a connected cluster apply changes in these namespaces.
func (a *Agents) Apply(t testing.TB, c *Cluster, namespaces ...string) *Applier {
	t.Helper()
	policy, err := apply.Policy()
	require.NoError(t, err)
	s := Scheme(t)
	require.NoError(t, scheme.AddToScheme(s))
	x := &Applier{cluster: c, Ahead: func() time.Duration { return 0 }, Lose: func(bool) bool { return false }}
	builder := fake.NewClientBuilder().WithScheme(s).WithObjects(policy, apply.Binding(namespaces))
	for _, o := range []client.Object{&appsv1.Deployment{}, &appsv1.StatefulSet{}, &appsv1.DaemonSet{}} {
		builder = builder.WithIndex(o, "metadata.name", func(o client.Object) []string { return []string{o.GetName()} })
	}
	x.client = builder.WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, w client.WithWatch, o client.Object, opts ...client.CreateOption) error {
		if review, ok := o.(*authorizationv1.SelfSubjectAccessReview); ok {
			review.Status.Allowed = true
			return nil
		}
		return w.Create(ctx, o, opts...)
	}}).Build()
	floor, err := podvalues.ParseResources("cpu=10m,memory=32Mi")
	require.NoError(t, err)
	x.limits = podvalues.Limits{MaxDecreasePercent: cmp.Or(a.MaxDecreasePercent, 50), Floor: floor}
	x.real = apply.New(apply.Options{
		Client: x.client, ClusterUID: c.Name, KubernetesVersion: "v1.37.0", Namespaces: namespaces, Log: logr.Discard(),
		Limits: x.limits,
	})
	x.sync(t.Context(), t)

	// It finds out what it may do, and creates its records.
	ctx, cancel := context.WithCancel(t.Context())
	var running sync.WaitGroup
	running.Go(func() { _ = x.real.Start(ctx) })
	require.Eventually(t, func() bool {
		var list autoscalingv1alpha1.AppliedResourcesList
		return x.client.List(ctx, &list) == nil && len(list.Items) == len(namespaces)
	}, 10*time.Second, time.Millisecond)
	cancel()
	running.Wait()

	c.applier = x
	c.Set(t, "capabilities = array_append(capabilities, $2), kubernetes_version = 'v1.37.0'", agentlink.CapabilityApply)
	a.mu.Lock()
	a.appliers[c.Name] = x
	a.mu.Unlock()
	x.Report(t)
	return x
}

// TellLimits lets the server know what the agent allows. Without it, it is like one of an older version.
func (x *Applier) TellLimits(t testing.TB) {
	t.Helper()
	x.cluster.Set(t, "apply_limits = $2", x.limits)
}

// sync puts what the agent looks at into its cluster.
func (x *Applier) sync(ctx context.Context, t testing.TB) {
	t.Helper()
	x.cluster.mu.Lock()
	sent := slices.Clone(x.cluster.sent)
	x.cluster.mu.Unlock()
	for _, u := range sent {
		if group := u.GroupVersionKind().Group; group != "" && group != "apps" {
			continue
		}
		o, err := x.client.Scheme().New(u.GroupVersionKind())
		require.NoError(t, err)
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, o))
		wanted := o.(client.Object)
		now := wanted.DeepCopyObject().(client.Object)
		err = x.client.Get(ctx, client.ObjectKeyFromObject(wanted), now)
		if apierrors.IsNotFound(err) {
			require.NoError(t, x.client.Create(ctx, wanted))
			continue
		}
		require.NoError(t, err)
		if now.GetUID() != wanted.GetUID() {
			require.NoError(t, x.client.Delete(ctx, now))
			require.NoError(t, x.client.Create(ctx, wanted))
			continue
		}
		wanted.SetResourceVersion(now.GetResourceVersion())
		require.NoError(t, x.client.Update(ctx, wanted))
	}
}

// Record returns what the agent keeps about a namespace.
func (x *Applier) Record(t testing.TB, namespace string) *autoscalingv1alpha1.AppliedResources {
	t.Helper()
	r := &autoscalingv1alpha1.AppliedResources{}
	require.NoError(t, x.client.Get(context.WithoutCancel(t.Context()), client.ObjectKey{Namespace: namespace, Name: autoscalingv1alpha1.AppliedResourcesName}, r))
	return r
}

// Change changes what the agent keeps about a namespace, as in its loop or as a person with kubectl.
func (x *Applier) Change(t testing.TB, namespace string, change func(*autoscalingv1alpha1.AppliedResources)) {
	t.Helper()
	r := x.Record(t, namespace)
	change(r)
	require.NoError(t, x.client.Update(t.Context(), r))
}

// Go lets the change of a workload, as in Deployment/api, get to a phase, as it does in the
// cluster, and reports that.
func (x *Applier) Go(t testing.TB, namespace, workload string, phase autoscalingv1alpha1.AppliedPhase) {
	t.Helper()
	x.Change(t, namespace, func(r *autoscalingv1alpha1.AppliedResources) {
		e, ok := r.Workloads[workload]
		require.True(t, ok, "no change of %s", workload)
		now := metav1.NewTime(time.Now().Add(x.Ahead()))
		started, active, everywhere := false, false, false
		switch phase {
		case autoscalingv1alpha1.AppliedFirst:
			started = true
		case autoscalingv1alpha1.AppliedBatches, autoscalingv1alpha1.AppliedWaiting:
			started, active = true, true
		case autoscalingv1alpha1.AppliedWatching, autoscalingv1alpha1.AppliedDone:
			started, active, everywhere = true, true, true
		default:
			e.Active = false
		}
		if started && e.StartedAt == nil {
			e.StartedAt = &now
		}
		if active && (!e.Active || e.EarlierChange != "") {
			e.Active, e.ActiveAt, e.EarlierChange = true, &now, ""
			for name, c := range e.Containers {
				c.NewPods = c.To.DeepCopy()
				e.Containers[name] = c
			}
		}
		if active && !x.Untried && e.TriedAt == nil {
			e.TriedAt = &now
		}
		if everywhere && e.RolledOutAt == nil {
			e.RolledOutAt = &now
			e.Wanted = max(e.Wanted, 1)
		}
		e.Phase, e.Since, e.Reason, e.Message = phase, now, "", "It is "+string(phase)+"."
		r.Workloads[workload] = e
	})
	x.Report(t)
}

// Report sends the records to the server.
func (x *Applier) Report(t testing.TB) {
	t.Helper()
	x.cluster.resend(t)
}

// records are what the agent sends besides the objects of the cluster.
func (x *Applier) records(t testing.TB) []client.Object {
	t.Helper()
	var list autoscalingv1alpha1.AppliedResourcesList
	require.NoError(t, x.client.List(t.Context(), &list))
	out := make([]client.Object, len(list.Items))
	for i := range list.Items {
		list.Items[i].ResourceVersion = ""
		out[i] = &list.Items[i]
	}
	return out
}

// Messages returns the ones that arrived.
func (x *Applier) Messages() []any {
	x.mu.Lock()
	defer x.mu.Unlock()
	return slices.Clone(x.messages)
}

func (x *Applier) take(m any, do func() error) error {
	if x.Lose(false) {
		return ErrLost
	}
	x.mu.Lock()
	x.messages = append(x.messages, m)
	x.mu.Unlock()
	err := do()
	if x.Lose(true) {
		return ErrLost
	}
	if apply.Refused(err) {
		return &agents.RefusedError{Message: err.Error()}
	}
	return err
}

func (a *Agents) applier(cluster string) (*Applier, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, connected := a.metrics[cluster]; !connected {
		return nil, agents.ErrNotConnected
	}
	if x := a.appliers[cluster]; x != nil {
		return x, nil
	}
	return nil, agents.ErrNoCapability
}

// ApplyChange implements fleet.Agents.
func (a *Agents) ApplyChange(ctx context.Context, cluster string, m *agentv1.ApplyChange) error {
	x, err := a.applier(cluster)
	if err != nil {
		return err
	}
	return x.take(m, func() error {
		sent := agentv1.ApplyChange{
			Id: m.GetId(), ClusterUid: m.GetClusterUid(), Workload: m.GetWorkload(), Change: m.GetChange(), Revision: m.GetRevision(),
			SentAt: timestamppb.New(m.GetSentAt().AsTime().Add(-x.Ahead())), StartBefore: m.GetStartBefore(), Containers: m.GetContainers(),
			Automatic: m.GetAutomatic(),
		}
		return x.real.Apply(ctx, &sent)
	})
}

// UndoChange implements fleet.Agents.
func (a *Agents) UndoChange(ctx context.Context, cluster string, m *agentv1.UndoChange) error {
	x, err := a.applier(cluster)
	if err != nil {
		return err
	}
	return x.take(m, func() error { return x.real.Undo(ctx, m) })
}

// SetBrake implements fleet.Agents.
func (a *Agents) SetBrake(ctx context.Context, cluster string, m *agentv1.SetBrake) error {
	x, err := a.applier(cluster)
	if err != nil {
		return err
	}
	return x.take(m, func() error { return x.real.Brake(ctx, m) })
}
