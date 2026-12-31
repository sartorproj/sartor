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
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
)

const (
	controllerCheck = 30 * time.Second
	// controllerGone is how old a Lease of a controller that runs can be. It
	// renews it every few seconds, but the clocks can be apart.
	controllerGone = 2 * time.Minute
)

// controllerWatch looks for a controller in the cluster. It would analyze the
// same Tailorings as the server.
type controllerWatch struct {
	leases client.Reader

	mu      sync.Mutex
	checked bool
	// namespaces are where controllers run.
	namespaces string
	problem    string
}

func (w *controllerWatch) run(ctx context.Context, every time.Duration) {
	if w.leases == nil {
		return
	}
	for {
		w.check(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

func (w *controllerWatch) check(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, controllerCheck/2)
	defer cancel()
	list := &coordinationv1.LeaseList{}
	// The name is all the permission is for.
	err := w.leases.List(ctx, list, client.MatchingFields{"metadata.name": agentlink.ControllerLease})
	w.mu.Lock()
	defer w.mu.Unlock()
	w.checked, w.problem = true, ""
	if err != nil {
		// What was known stays.
		w.problem = err.Error()
		return
	}
	var namespaces []string
	for _, l := range list.Items {
		if holder := l.Spec.HolderIdentity; holder != nil && *holder != "" && l.Spec.RenewTime != nil &&
			time.Since(l.Spec.RenewTime.Time) < controllerGone {
			namespaces = append(namespaces, l.Namespace)
		}
	}
	slices.Sort(namespaces)
	w.namespaces = strings.Join(namespaces, ", ")
}

// settled reports whether it has looked once.
func (w *controllerWatch) settled() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.leases == nil || w.checked
}

func (w *controllerWatch) state() *agentv1.Controller {
	w.mu.Lock()
	defer w.mu.Unlock()
	if cmp.Or(w.namespaces, w.problem) == "" {
		return nil
	}
	return &agentv1.Controller{Namespace: w.namespaces, Unknown: w.problem}
}
