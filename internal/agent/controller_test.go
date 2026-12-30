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

package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusters"
)

func lease(namespace, name, holder string, age time.Duration) *coordinationv1.Lease {
	return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: coordinationv1.LeaseSpec{
		HolderIdentity: &holder, RenewTime: &metav1.MicroTime{Time: time.Now().Add(-age)},
	}}
}

func TestControllerWatch(t *testing.T) {
	c := newCluster(t, "uid-1")
	broken := false
	watch := controllerWatch{leases: interceptor.NewClient(c.client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, w client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if broken {
				return errors.New("forbidden")
			}
			return w.List(ctx, list, opts...)
		},
	})}
	for _, l := range []*coordinationv1.Lease{
		lease("a", agentlink.ControllerLease, "gone", time.Hour), lease("b", agentlink.ControllerLease, "", 0), lease("c", "other", "x", 0),
		{ObjectMeta: metav1.ObjectMeta{Namespace: "d", Name: agentlink.ControllerLease}},
	} {
		require.NoError(t, c.client.Create(t.Context(), l))
	}
	assert.False(t, watch.settled())
	watch.check(t.Context())
	assert.True(t, watch.settled())
	assert.Nil(t, watch.state())

	for _, namespace := range []string{"z", "y"} {
		require.NoError(t, c.client.Create(t.Context(), lease(namespace, agentlink.ControllerLease, "x", time.Minute)))
	}
	watch.check(t.Context())
	assert.Equal(t, "y, z", watch.state().GetNamespace())
	broken = true
	watch.check(t.Context())
	assert.Equal(t, "forbidden", watch.state().GetUnknown())
	assert.Equal(t, "y, z", watch.state().GetNamespace(), "it may still run")
	assert.Nil(t, (&controllerWatch{}).state())
	assert.True(t, (&controllerWatch{}).settled())
}

// TestAgent_Controller tells the server when a controller starts and stops.
func TestAgent_Controller(t *testing.T) {
	ca, _ := newAuthority(t)
	s := newServer(t)
	r := s.start(ca, "1.4.0", "127.0.0.1:0")
	c := newCluster(t, "uid-1", deployment("web", 1))
	running := lease("sartor", agentlink.ControllerLease, "x", 0)
	require.NoError(t, c.client.Create(t.Context(), running))
	c.putToken(s.token("shop", false))
	c.run(c.options(r, r.grpc), testTiming)
	s.waitFor("web=1")
	problems := s.cluster("shop").Problems
	require.Len(t, problems, 1, "it is known before the objects are")
	assert.Equal(t, clusters.ProblemControllerRunning, problems[0].Code)
	assert.Contains(t, problems[0].Message, "in the namespace sartor.")

	require.NoError(t, c.client.Delete(t.Context(), running))
	eventually(t, func() bool { return len(s.cluster("shop").Problems) == 0 }, "the controller is gone")
	places, err := s.store.Places(t.Context())
	require.NoError(t, err)
	assert.False(t, places[0].Controller)
}
