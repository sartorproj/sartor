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

// Package snapshot reads what the agent of a cluster sent as if it was the
// Kubernetes API of that cluster.
package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/jackc/pgx/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/recommender/runtimecap"
	"github.com/sartorproj/sartor/internal/workload"
)

var scheme = runtime.NewScheme()

func init() {
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), autoscalingv1alpha1.AddToScheme(scheme)); err != nil {
		panic(err)
	}
}

// ErrNoSnapshot means that the agent hasn't sent everything there is yet.
var ErrNoSnapshot = errors.New("the agent of the cluster has not sent its objects yet")

// Reader reads the objects of one cluster. They have no resource version, and of
// their containers only what an analysis needs. Errors are those of the
// Kubernetes API where the agent got one.
type Reader struct {
	db         *database.DB
	cluster    int64
	collectors map[schema.GroupKind]clusters.Collector
}

var (
	_ client.Reader         = (*Reader)(nil)
	_ workload.MemoryReader = (*Reader)(nil)
)

// Open returns the objects of a cluster. What its agent can read is looked up
// once, so a Reader is for one analysis.
func Open(ctx context.Context, db *database.DB, cluster int64) (*Reader, error) {
	r := &Reader{db: db, cluster: cluster, collectors: map[schema.GroupKind]clusters.Collector{}}
	complete := false
	err := db.Query(ctx, func(rows pgx.Rows) error {
		var data []byte
		if err := rows.Scan(&data, &complete); err != nil {
			return err
		}
		var list []clusters.Collector
		if err := json.Unmarshal(data, &list); err != nil {
			return err
		}
		for _, c := range list {
			gk := schema.GroupKind{Group: c.Group, Kind: c.Kind}
			if r.collectors[gk].State != clusters.CollectorActive {
				r.collectors[gk] = c
			}
		}
		return nil
	}, "SELECT collectors, snapshot_at IS NOT NULL FROM agents WHERE cluster_id = $1", cluster)
	if err == nil && !complete {
		err = ErrNoSnapshot
	}
	return r, err
}

// usable returns why objects of a kind can't be read. stale is true when they are
// those of a while ago.
func (r *Reader) usable(gvk schema.GroupVersionKind) (stale, err error) {
	c := r.collectors[gvk.GroupKind()]
	switch c.State {
	case clusters.CollectorActive:
	case clusters.CollectorFailed:
		stale = fmt.Errorf("the agent can't read %s now: %s", gvk.GroupKind(), c.Message)
	case clusters.CollectorForbidden:
		forbidden := apierrors.NewForbidden(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, "", nil)
		forbidden.ErrStatus.Message = "the agent has no permission: " + c.Message
		return nil, forbidden
	default:
		return nil, &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
	}
	if c.Version != "" && c.Version != gvk.Version {
		return nil, &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
	}
	return stale, nil
}

// Get implements client.Reader.
func (r *Reader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	gvk, err := apiutil.GVKForObject(obj, scheme)
	if err != nil {
		return err
	}
	stale, err := r.usable(gvk)
	if err != nil {
		return err
	}
	found := false
	err = r.db.Query(ctx, func(rows pgx.Rows) error {
		var content []byte
		if err := rows.Scan(&content); err != nil {
			return err
		}
		found = true
		return json.Unmarshal(content, obj)
	}, `SELECT content FROM cluster_objects WHERE cluster_id = $1 AND api_group = $2 AND kind = $3 AND namespace = $4 AND name = $5`,
		r.cluster, gvk.Group, gvk.Kind, key.Namespace, key.Name)
	switch omitted := r.collectors[gvk.GroupKind()].Omitted; {
	case err != nil:
		return fmt.Errorf("reading %s %s: %w", gvk.Kind, key, err)
	case found:
		return nil
	case stale != nil:
		return stale
	case omitted > 0:
		return fmt.Errorf("the agent didn't send %s %s, which can be one of the %d that are too large", gvk.Kind, key, omitted)
	}
	return apierrors.NewNotFound(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, key.Name)
}

// List implements client.Reader. Of the options it supports the namespace, labels,
// Limit and Continue.
func (r *Reader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	gvk, err := apiutil.GVKForObject(list, scheme)
	if err != nil {
		return err
	}
	gvk.Kind = strings.TrimSuffix(gvk.Kind, "List")
	stale, err := r.usable(gvk)
	if err != nil {
		return err
	}
	var o client.ListOptions
	o.ApplyOptions(opts)
	if o.FieldSelector != nil {
		return errors.New("field selectors are not supported")
	}
	afterNamespace, afterName, _ := strings.Cut(o.Continue, "/")
	limit := &o.Limit
	if o.Limit <= 0 {
		limit = nil
	}
	item, err := itemOf(list, gvk)
	if err != nil {
		return err
	}
	var (
		items []runtime.Object
		last  string
		count int64
	)
	err = r.db.Query(ctx, func(rows pgx.Rows) error {
		var namespace, name string
		var content []byte
		if err := rows.Scan(&namespace, &name, &content); err != nil {
			return err
		}
		obj := item()
		if err := json.Unmarshal(content, obj); err != nil {
			return fmt.Errorf("%s/%s: %w", namespace, name, err)
		}
		count, last = count+1, namespace+"/"+name
		if o.LabelSelector == nil || o.LabelSelector.Matches(labels.Set(obj.GetLabels())) {
			items = append(items, obj)
		}
		return nil
	}, `SELECT namespace, name, content FROM cluster_objects
		WHERE cluster_id = $1 AND api_group = $2 AND kind = $3 AND ($4 = '' OR namespace = $4) AND ($5 = '' OR (namespace, name) > ($6, $7))
		ORDER BY namespace, name LIMIT $8`,
		r.cluster, gvk.Group, gvk.Kind, o.Namespace, o.Continue, afterNamespace, afterName, limit)
	if err != nil {
		return fmt.Errorf("listing %s: %w", gvk.Kind, err)
	}
	if stale != nil && count == 0 && o.Continue == "" {
		return stale
	}
	if limit == nil || count < o.Limit {
		last = ""
	}
	list.SetContinue(last)
	return meta.SetList(list, items)
}

// itemOf returns what makes new items for a list.
func itemOf(list client.ObjectList, gvk schema.GroupVersionKind) (func() client.Object, error) {
	if _, ok := list.(*unstructured.UnstructuredList); ok {
		return func() client.Object { return &unstructured.Unstructured{} }, nil
	}
	obj, err := scheme.New(gvk)
	if err != nil {
		return nil, err
	}
	typ := reflect.TypeOf(obj).Elem()
	return func() client.Object { return reflect.New(typ).Interface().(client.Object) }, nil
}

// Named returns the objects of a kind with this name, whatever their API group is.
func (r *Reader) Named(ctx context.Context, kind string, key client.ObjectKey) (list []*unstructured.Unstructured, err error) {
	err = r.db.Query(ctx, func(rows pgx.Rows) error {
		var content []byte
		if err := rows.Scan(&content); err != nil {
			return err
		}
		obj := &unstructured.Unstructured{}
		list = append(list, obj)
		return json.Unmarshal(content, obj)
	}, "SELECT content FROM cluster_objects WHERE cluster_id = $1 AND kind = $2 AND namespace = $3 AND name = $4 ORDER BY api_group",
		r.cluster, kind, key.Namespace, key.Name)
	return list, err
}

// Memory implements workload.MemoryReader.
func (r *Reader) Memory(ctx context.Context, gk schema.GroupKind, key client.ObjectKey) (workload.Memory, error) {
	var out workload.Memory
	err := r.db.Query(ctx, func(rows pgx.Rows) error {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return err
		}
		var list []clusters.ContainerMemory
		if err := json.Unmarshal(data, &list); err != nil {
			return err
		}
		out = make(workload.Memory, len(list))
		for _, m := range list {
			out[m.Path] = workload.ContainerMemory{
				Set:       runtimecap.Result{Caps: capsOf(m.Effective), Warnings: m.Warnings, WithoutValues: m.Warnings},
				Variables: capsOf(m.Variables),
			}
		}
		return nil
	}, "SELECT memory FROM cluster_objects WHERE cluster_id = $1 AND api_group = $2 AND kind = $3 AND namespace = $4 AND name = $5",
		r.cluster, gk.Group, gk.Kind, key.Namespace, key.Name)
	if err != nil {
		return nil, fmt.Errorf("reading the memory settings of %s %s: %w", gk.Kind, key, err)
	}
	return out, nil
}

func capsOf(in []clusters.MemoryCap) []runtimecap.Cap {
	if len(in) == 0 {
		return nil
	}
	out := make([]runtimecap.Cap, 0, len(in))
	for _, c := range in {
		out = append(out, runtimecap.Cap{Runtime: runtimecap.Runtime(c.Runtime), Setting: c.Setting, Source: c.Source, Bytes: c.Bytes})
	}
	return out
}

// RESTMapper tells in which version the cluster has a kind. It has nothing else.
func (r *Reader) RESTMapper() meta.RESTMapper { return mapper{collectors: r.collectors} }

type mapper struct {
	meta.RESTMapper
	collectors map[schema.GroupKind]clusters.Collector
}

func (m mapper) RESTMappings(gk schema.GroupKind, _ ...string) ([]*meta.RESTMapping, error) {
	c := m.collectors[gk]
	if c.Version == "" {
		if c.State == clusters.CollectorFailed {
			return nil, errors.New(c.Message)
		}
		return nil, &meta.NoKindMatchError{GroupKind: gk}
	}
	return []*meta.RESTMapping{{GroupVersionKind: gk.WithVersion(c.Version), Scope: meta.RESTScopeNamespace}}, nil
}
