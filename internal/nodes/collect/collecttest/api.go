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

// Package collecttest has a Kubernetes API for tests of what reads nodes and pods.
package collecttest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"
)

// List returns the objects from offset on, at most limit, and how many there are.
type List func(offset, limit int) (page runtime.Object, total int)

// API serves lists in pages, which the fake clients of client-go can't do.
type API struct {
	URL string

	mu        sync.Mutex
	lists     map[string]List
	forbidden map[string]bool
	// before runs before a page is served, and can answer instead.
	before   func(resource, token string) error
	status   *corev1.ConfigMap
	pools    []unstructured.Unstructured
	requests []string
}

// New starts a server without any objects.
func New(t testing.TB) *API {
	a := &API{lists: map[string]List{}, forbidden: map[string]bool{}}
	s := httptest.NewServer(a)
	t.Cleanup(s.Close)
	a.URL = s.URL
	return a
}

// Config returns the configuration of a client, which never waits.
func (a *API) Config() *rest.Config {
	return &rest.Config{Host: a.URL, RateLimiter: flowcontrol.NewFakeAlwaysRateLimiter()}
}

// Serve sets the objects of a resource such as pods.
func (a *API) Serve(resource string, list List) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lists[resource] = list
}

// Of returns a List of these objects. wrap makes a page of some of them.
func Of[T any](wrap func([]T) runtime.Object, items ...T) List {
	return func(offset, limit int) (runtime.Object, int) {
		return wrap(items[min(offset, len(items)):min(offset+limit, len(items))]), len(items)
	}
}

// Pods serves these pods.
func (a *API) Pods(pods ...corev1.Pod) {
	a.Serve("pods", Of(func(l []corev1.Pod) runtime.Object { return &corev1.PodList{Items: l} }, pods...))
}

// Nodes serves these nodes.
func (a *API) Nodes(nodes ...corev1.Node) {
	a.Serve("nodes", Of(func(l []corev1.Node) runtime.Object { return &corev1.NodeList{Items: l} }, nodes...))
}

// Forbid takes away the permission for these resources, and gives back all others.
func (a *API) Forbid(resources ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	clear(a.forbidden)
	for _, r := range resources {
		a.forbidden[r] = true
	}
}

// Before sets a function that runs before a page is served, a permission is checked
// ("review:pods") or Karpenter is looked for ("discovery"). An error is the answer.
func (a *API) Before(fn func(resource, token string) error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.before = fn
}

// Status serves the status of the Cluster Autoscaler.
func (a *API) Status(m *corev1.ConfigMap) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status = m
}

// NodePools installs Karpenter's API with these objects.
func (a *API) NodePools(pools ...unstructured.Unstructured) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pools = append([]unstructured.Unstructured{}, pools...)
}

// Requests returns the lists that were asked for, as "pods?token".
func (a *API) Requests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.requests)
}

var encoder = protobuf.NewSerializer(scheme.Scheme, scheme.Scheme)

func answer(w http.ResponseWriter, code int, o runtime.Object) {
	_, failed := o.(*metav1.Status)
	_, custom := o.(runtime.Unstructured)
	if !failed && !custom {
		if kinds, _, err := scheme.Scheme.ObjectKinds(o); err == nil {
			o.GetObjectKind().SetGroupVersionKind(kinds[0])
			w.Header().Set("Content-Type", runtime.ContentTypeProtobuf)
			w.WriteHeader(code)
			_ = encoder.Encode(o, w)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(o)
}

func fail(w http.ResponseWriter, err error) {
	if known, ok := err.(apierrors.APIStatus); ok {
		s := known.Status()
		s.Kind, s.APIVersion = "Status", "v1"
		answer(w, int(s.Code), &s)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	resource := parts[len(parts)-1]
	switch {
	case resource == "selfsubjectaccessreviews":
		a.review(w, r)
		return
	case r.URL.Path == "/apis/karpenter.sh/v1" || r.URL.Path == "/apis/karpenter.sh/v1beta1":
		a.mu.Lock()
		before := a.before
		a.mu.Unlock()
		if before != nil {
			if err := before("discovery", ""); err != nil {
				fail(w, err)
				return
			}
		}
		a.discover(w, parts[2])
		return
	}
	a.mu.Lock()
	forbidden, before, list, status, pools := a.forbidden[resource], a.before, a.lists[resource], a.status, a.pools
	if len(parts) > 2 && parts[len(parts)-2] == "configmaps" {
		forbidden = a.forbidden["configmaps"]
	}
	token := r.URL.Query().Get("continue")
	a.requests = append(a.requests, resource+"?"+token)
	a.mu.Unlock()

	group := schema.GroupResource{Resource: resource}
	if before != nil {
		if err := before(resource, token); err != nil {
			fail(w, err)
			return
		}
	}
	switch {
	case forbidden:
		fail(w, apierrors.NewForbidden(group, "", nil))
	case len(parts) > 2 && parts[len(parts)-2] == "configmaps":
		if status == nil || status.Name != resource {
			fail(w, apierrors.NewNotFound(group, resource))
			return
		}
		answer(w, http.StatusOK, status.DeepCopy())
	case resource == "nodepools":
		answer(w, http.StatusOK, &unstructured.UnstructuredList{
			Object: map[string]any{"apiVersion": "karpenter.sh/v1", "kind": "NodePoolList", "metadata": map[string]any{}}, Items: pools,
		})
	default:
		a.page(w, r, resource, list)
	}
}

func (a *API) page(w http.ResponseWriter, r *http.Request, resource string, list List) {
	if list == nil {
		gv := schema.GroupVersion{Version: "v1"}
		if parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/"); parts[0] == "apis" {
			gv = schema.GroupVersion{Group: parts[1], Version: parts[2]}
		}
		w.Header().Set("Content-Type", "application/json")
		kinds := map[string]string{
			"poddisruptionbudgets": "PodDisruptionBudgetList", "persistentvolumeclaims": "PersistentVolumeClaimList",
			"persistentvolumes": "PersistentVolumeList", "csinodes": "CSINodeList", "deployments": "DeploymentList",
			"pods": "PodList", "nodes": "NodeList",
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"apiVersion": gv.String(), "kind": kinds[resource], "metadata": map[string]any{}, "items": []any{}})
		return
	}
	q := r.URL.Query()
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil {
		limit = 1 << 30
	}
	offset, _ := strconv.Atoi(strings.TrimPrefix(q.Get("continue"), "again-"))
	page, total := list(offset, limit)
	if offset+limit < total {
		if l, ok := page.(metav1.ListMetaAccessor); ok {
			l.GetListMeta().SetContinue(strconv.Itoa(offset + limit))
		}
	}
	answer(w, http.StatusOK, page)
}

func (a *API) review(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, err)
		return
	}
	review := &authorizationv1.SelfSubjectAccessReview{}
	if _, _, err := encoder.Decode(body, nil, review); err != nil {
		fail(w, err)
		return
	}
	a.mu.Lock()
	review.Status.Allowed = !a.forbidden[review.Spec.ResourceAttributes.Resource]
	before := a.before
	a.mu.Unlock()
	if before != nil {
		if err := before("review:"+review.Spec.ResourceAttributes.Resource, ""); err != nil {
			fail(w, err)
			return
		}
	}
	answer(w, http.StatusCreated, review)
}

func (a *API) discover(w http.ResponseWriter, version string) {
	a.mu.Lock()
	installed := a.pools != nil
	a.mu.Unlock()
	if !installed || version != "v1" {
		fail(w, apierrors.NewNotFound(schema.GroupResource{}, version))
		return
	}
	answer(w, http.StatusOK, &metav1.APIResourceList{
		GroupVersion: "karpenter.sh/v1", APIResources: []metav1.APIResource{{Name: "nodepools", Kind: "NodePool"}},
	})
}
