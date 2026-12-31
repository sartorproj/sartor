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

package collect

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

const (
	active       = agentv1.CollectorState_COLLECTOR_STATE_ACTIVE
	notInstalled = agentv1.CollectorState_COLLECTOR_STATE_NOT_INSTALLED
	forbidden    = agentv1.CollectorState_COLLECTOR_STATE_FORBIDDEN
	failed       = agentv1.CollectorState_COLLECTOR_STATE_FAILED
)

// Runner fills collectors from the Kubernetes API.
type Runner struct {
	Client    dynamic.Interface
	Discovery discovery.DiscoveryInterface
	Log       logr.Logger
	// Recheck is how often a kind is looked for that is not installed or that the
	// agent may not read.
	Recheck time.Duration
	// Retry is the shortest time between two attempts to read a kind.
	Retry time.Duration
}

// NewRunner returns a Runner with the usual times.
func NewRunner(client dynamic.Interface, disco discovery.DiscoveryInterface, log logr.Logger) *Runner {
	return &Runner{Client: client, Discovery: disco, Log: log, Recheck: 5 * time.Minute, Retry: time.Second}
}

// Run keeps the collectors up to date until ctx is done.
func (r *Runner) Run(ctx context.Context, collectors []*Collector) {
	ctx = klog.NewContext(ctx, r.Log)
	var wg sync.WaitGroup
	for _, c := range collectors {
		wg.Go(func() { r.run(ctx, c) })
	}
	wg.Wait()
}

func (r *Runner) run(ctx context.Context, c *Collector) {
	wait := r.Retry
	for {
		began := time.Now()
		state := r.read(ctx, c)
		if time.Since(began) > time.Minute {
			wait = r.Retry
		}
		pause := wait
		if state == notInstalled || state == forbidden {
			pause, wait = r.Recheck, r.Retry
		} else {
			wait = min(2*wait, r.Recheck)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
	}
}

// read watches the kind until something is wrong, and returns the state it left.
func (r *Runner) read(ctx context.Context, c *Collector) agentv1.CollectorState {
	version, message, err := r.version(ctx, c)
	switch {
	case ctx.Err() != nil:
		return failed
	case err != nil:
		return r.stop(c, failed, "", fmt.Sprintf("can't find out whether %s is installed: %v", resourceName(c), err))
	case version == "":
		return r.stop(c, notInstalled, "", message)
	}
	c.mu.Lock()
	c.status.Version = version
	c.mu.Unlock()

	resource := r.Client.Resource(schema.GroupVersionResource{Group: c.Group, Version: version, Resource: c.Resource})
	source := cache.ToListWatcherWithWatchListSemantics(&cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
			o.FieldSelector = c.selector
			return resource.List(ctx, o)
		},
		WatchFuncWithContext: func(ctx context.Context, o metav1.ListOptions) (watch.Interface, error) {
			o.FieldSelector = c.selector
			w, err := resource.Watch(ctx, o)
			if c.observer != nil && o.SendInitialEvents == nil {
				c.observer.Watching(err == nil)
			}
			return w, err
		},
	}, r.Client)
	var sink cache.TransformingStore = store{c}
	if c.sink != nil {
		sink = c.sink
	}
	reflector := cache.NewReflectorWithOptions(source, &unstructured.Unstructured{}, sink, cache.ReflectorOptions{
		Name: resourceName(c), TypeDescription: resourceName(c),
	})
	reflector.WatchListPageSize = c.pageSize
	for wait := r.Retry; ; {
		began := time.Now()
		err := reflector.ListAndWatchWithContext(ctx)
		if c.observer != nil && ctx.Err() == nil {
			c.observer.Watching(false)
		}
		switch {
		case ctx.Err() != nil:
			return failed
		case err == nil:
			// The watch ended and everything has to be listed again.
			if time.Since(began) > time.Minute {
				wait = r.Retry
			}
			select {
			case <-ctx.Done():
				return failed
			case <-time.After(wait):
			}
			wait = min(2*wait, time.Minute)
		case apierrors.IsForbidden(err):
			return r.stop(c, forbidden, version, fmt.Sprintf("missing permission to list and watch %s", resourceName(c)))
		default:
			// Also when the kind is gone: the next attempt finds out.
			return r.stop(c, failed, version, fmt.Sprintf("can't read %s: %v", resourceName(c), err))
		}
	}
}

func resourceName(c *Collector) string { return strings.TrimSuffix(c.Resource+"."+c.Group, ".") }

// stop records why a kind isn't read. Its objects stay while that is unknown.
func (r *Runner) stop(c *Collector, state agentv1.CollectorState, version, message string) agentv1.CollectorState {
	if before := c.Status(); before.State != state || before.Message != message {
		log := r.Log
		if state == notInstalled && message == "" {
			log = log.V(1) // Most clusters have only a few of the operators.
		}
		log.Info("Kind is not read", "kind", resourceName(c), "state", state.String(), "reason", message)
	}
	c.set(state, version, message, state != failed)
	return state
}

// version returns the first version of the collector that the cluster serves, or
// an empty one, with a message if there are others.
func (r *Runner) version(ctx context.Context, c *Collector) (version, message string, err error) {
	serves := func(v string) (bool, error) {
		list, err := r.Discovery.ServerResourcesForGroupVersion(schema.GroupVersion{Group: c.Group, Version: v}.String())
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(list.APIResources, func(res metav1.APIResource) bool { return res.Name == c.Resource }), nil
	}
	for _, v := range c.Versions {
		if ok, err := serves(v); err != nil || ok {
			return v, "", err
		}
	}
	groups, err := r.Discovery.ServerGroups()
	if err != nil {
		return "", "", err
	}
	var others []string
	for _, g := range groups.Groups {
		if g.Name != c.Group {
			continue
		}
		for _, v := range g.Versions {
			if ok, err := serves(v.Version); err == nil && ok {
				others = append(others, v.Version)
			}
		}
	}
	if len(others) > 0 && ctx.Err() == nil {
		message = fmt.Sprintf("the cluster serves %s in %s, but this agent reads %s", resourceName(c),
			strings.Join(others, ", "), strings.Join(c.Versions, ", "))
	}
	return "", message, nil
}
