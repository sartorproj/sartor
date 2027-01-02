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

// Package collect reads what package nodes describes from a cluster.
package collect

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/nodes"
)

const (
	active       = agentv1.CollectorState_COLLECTOR_STATE_ACTIVE
	notInstalled = agentv1.CollectorState_COLLECTOR_STATE_NOT_INSTALLED
	forbidden    = agentv1.CollectorState_COLLECTOR_STATE_FORBIDDEN
	failed       = agentv1.CollectorState_COLLECTOR_STATE_FAILED
)

// Kind is a kind of object that is read, and how that works.
type Kind struct {
	Group, Kind, Version string
	State                agentv1.CollectorState
	// Message is for people, and empty while everything is as it should be.
	Message string
	Count   int

	resource string
}

// The kinds in the order in which they are read. The nodes come late, because the
// pods say which of their labels matter.
const (
	budgets = iota
	pods
	claims
	volumes
	csiNodes
	nodeList
	nodePools
	status
	kindCount
)

// newKinds returns the kinds in a state that says that nothing is known yet.
func newKinds() []Kind {
	k := make([]Kind, kindCount)
	k[budgets] = Kind{Group: "policy", Kind: "PodDisruptionBudget", Version: "v1", resource: "poddisruptionbudgets"}
	k[pods] = Kind{Kind: "Pod", Version: "v1", resource: "pods"}
	k[claims] = Kind{Kind: "PersistentVolumeClaim", Version: "v1", resource: "persistentvolumeclaims"}
	k[volumes] = Kind{Kind: "PersistentVolume", Version: "v1", resource: "persistentvolumes"}
	k[csiNodes] = Kind{Group: "storage.k8s.io", Kind: "CSINode", Version: "v1", resource: "csinodes"}
	k[nodeList] = Kind{Kind: "Node", Version: "v1", resource: "nodes"}
	k[nodePools] = Kind{Group: karpenterGroup, Kind: "NodePool", resource: karpenterResource}
	k[status] = Kind{Kind: "ConfigMap", Version: "v1", resource: "configmaps"}
	return k
}

func (k *Kind) name() string { return strings.TrimSuffix(k.resource+"."+k.Group, ".") }

func (k *Kind) set(state agentv1.CollectorState, format string, args ...any) {
	k.State, k.Message = state, fmt.Sprintf(format, args...)
}

func (k *Kind) forbid() {
	if k.Kind == "ConfigMap" {
		k.set(forbidden, "missing permission to read the status of the Cluster Autoscaler")
		return
	}
	k.set(forbidden, "missing permission to list %s in the whole cluster", k.name())
}

// Reader reads a cluster once.
type Reader struct {
	client  kubernetes.Interface
	dynamic dynamic.Interface
	// page is how many objects are asked for at once.
	page int64
	// Identify also reads the UIDs and versions of nodes and pods, for a drain.
	Identify bool
	// Replaced returns a pod as its workload would make it again, or nil if that is the same.
	Replaced func(p *corev1.Pod) *corev1.Pod
}

const (
	karpenterGroup    = "karpenter.sh"
	karpenterResource = "nodepools"

	defaultPage = 500
	// requestTime is how long one answer can take.
	requestTime = time.Minute
	// checkTime is shorter, because the agent sends nothing before the first check.
	checkTime = 10 * time.Second
)

// NewReader returns a Reader.
func NewReader(cfg *rest.Config) (*Reader, error) {
	// Thousands of pods are read much faster as protobuf than as JSON. A page after
	// another is no burst, so the client doesn't have to slow them down.
	typed := rest.CopyConfig(cfg)
	typed.ContentType, typed.AcceptContentTypes = "application/vnd.kubernetes.protobuf", "application/vnd.kubernetes.protobuf,application/json"
	typed.QPS, typed.Burst = 20, 20
	client, err := kubernetes.NewForConfig(typed)
	if err != nil {
		return nil, err
	}
	pools, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &Reader{client: client, dynamic: pools, page: defaultPage}, nil
}

// Check finds out which kinds there are and which of them can be read.
func (r *Reader) Check(ctx context.Context) []Kind {
	kinds := newKinds()
	for i := range kinds {
		k := &kinds[i]
		if i == nodePools {
			version, err := r.poolVersion(ctx)
			switch {
			case err != nil:
				k.set(failed, "can't find out whether %s is installed: %v", k.name(), err)
				continue
			case version == "":
				k.State = notInstalled
				continue
			}
			k.Version = version
		}
		attributes := &authorizationv1.ResourceAttributes{Verb: "list", Group: k.Group, Resource: k.resource}
		if i == status {
			// Which one it is can be different. That is only known once it is needed.
			attributes.Verb, attributes.Namespace, attributes.Name = "get", metav1.NamespaceSystem, autoscalerName+"-status"
		}
		allowed, err := r.allowed(ctx, attributes)
		switch {
		case err != nil:
			k.set(failed, "can't find out whether the agent may read %s: %v", k.name(), err)
		case allowed:
			k.State = active
		default:
			k.forbid()
		}
	}
	return kinds
}

// ReadOnce reads the cluster without asking for permissions first, which takes a
// POST request. It returns what each kind turned out to be. Like Read, it returns no
// snapshot without the permission for pods or nodes.
func (r *Reader) ReadOnce(ctx context.Context) (*nodes.Snapshot, []Kind, error) {
	kinds := newKinds()
	for i := range kinds {
		kinds[i].State = active
	}
	pools := &kinds[nodePools]
	version, err := r.poolVersion(ctx)
	switch {
	case err != nil:
		pools.set(failed, "can't find out whether %s is installed: %v", pools.name(), err)
	case version == "":
		pools.State = notInstalled
	default:
		pools.Version = version
	}
	snapshot, err := r.Read(ctx, kinds)
	return snapshot, kinds, err
}

func (r *Reader) allowed(ctx context.Context, attributes *authorizationv1.ResourceAttributes) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTime)
	defer cancel()
	review, err := r.client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: attributes},
	}, metav1.CreateOptions{})
	if err != nil {
		return false, err
	}
	return review.Status.Allowed, nil
}

// poolVersion returns the version of Karpenter's API, or nothing without one.
func (r *Reader) poolVersion(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTime)
	defer cancel()
	client := discovery.ToDiscoveryInterfaceWithContext(r.client.Discovery())
	for _, version := range []string{"v1", "v1beta1"} {
		list, err := client.ServerResourcesForGroupVersionWithContext(ctx, schema.GroupVersion{Group: karpenterGroup, Version: version}.String())
		switch {
		case ctx.Err() != nil:
			return "", ctx.Err()
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return "", err
		}
		if slices.ContainsFunc(list.APIResources, func(a metav1.APIResource) bool { return a.Name == karpenterResource }) {
			return version, nil
		}
	}
	return "", nil
}

// ready reports whether there can be a snapshot: without pods or nodes it would
// say nothing.
func ready(kinds []Kind) bool { return kinds[pods].State == active && kinds[nodeList].State == active }

// round is one reading of the cluster.
type round struct {
	*Reader
	*builder
	kinds []Kind
	out   *nodes.Writer
	// missing are kinds that aren't in kinds.
	missing []string
}

// Read reads everything that kinds says can be read, and changes the states of
// those for which that isn't true any more. It returns nil if there is no
// permission for pods or nodes, and an error if something went wrong, so that
// another attempt can help.
func (r *Reader) Read(ctx context.Context, kinds []Kind) (*nodes.Snapshot, error) {
	c := &round{Reader: r, builder: newBuilder(), kinds: kinds, out: nodes.NewWriter()}
	c.identify, c.replaced = r.Identify, r.Replaced
	core := r.client.CoreV1()
	err := c.read(ctx, budgets, pages(r.client.PolicyV1().PodDisruptionBudgets("").List,
		func(l *policyv1.PodDisruptionBudgetList) []policyv1.PodDisruptionBudget { return l.Items }, c.addBudget))
	if err != nil {
		return nil, err
	}
	collectedAt := time.Now()
	running := func(ctx context.Context, o metav1.ListOptions) (*corev1.PodList, error) {
		o.FieldSelector = "status.phase!=Succeeded,status.phase!=Failed"
		return core.Pods("").List(ctx, o)
	}
	if err := c.read(ctx, pods, pages(running, func(l *corev1.PodList) []corev1.Pod { return l.Items }, c.addPod)); err != nil {
		return nil, err
	}
	c.addSelectors()
	if err := c.readVolumes(ctx); err != nil {
		return nil, err
	}
	err = c.read(ctx, csiNodes, pages(r.client.StorageV1().CSINodes().List,
		func(l *storagev1.CSINodeList) []storagev1.CSINode { return l.Items }, c.addCSINode))
	if err != nil {
		return nil, err
	}
	if err := c.read(ctx, nodeList, pages(core.Nodes().List, func(l *corev1.NodeList) []corev1.Node { return l.Items }, c.addNode)); err != nil {
		return nil, err
	}
	if err := c.readAutoscalers(ctx); err != nil {
		return nil, err
	}
	if !ready(kinds) {
		return nil, nil
	}
	c.addCollected()
	for i := range kinds {
		if kinds[i].State != active && kinds[i].State != notInstalled {
			c.missing = append(c.missing, kinds[i].Kind)
		}
	}
	c.piece.Missing = c.missing
	if err := c.out.Add(c.take()); err != nil {
		return nil, err
	}
	data, err := c.out.Finish()
	if err != nil {
		return nil, err
	}
	return &nodes.Snapshot{Data: data, CollectedAt: collectedAt, Partial: len(c.missing) > 0}, nil
}

func (c *round) readVolumes(ctx context.Context) error {
	if len(c.claims) == 0 {
		return nil
	}
	core := c.client.CoreV1()
	err := c.read(ctx, claims, pages(core.PersistentVolumeClaims("").List,
		func(l *corev1.PersistentVolumeClaimList) []corev1.PersistentVolumeClaim { return l.Items }, c.addClaim))
	if err != nil {
		return err
	}
	return c.read(ctx, volumes, pages(core.PersistentVolumes().List,
		func(l *corev1.PersistentVolumeList) []corev1.PersistentVolume { return l.Items }, c.addVolume))
}

func (c *round) readAutoscalers(ctx context.Context) error {
	resource := c.dynamic.Resource(schema.GroupVersionResource{Group: karpenterGroup, Version: c.kinds[nodePools].Version, Resource: karpenterResource})
	pools := func(ctx context.Context, o metav1.ListOptions) (*unstructured.UnstructuredList, error) {
		return resource.List(ctx, o)
	}
	err := c.read(ctx, nodePools, pages(pools,
		func(l *unstructured.UnstructuredList) []unstructured.Unstructured { return l.Items },
		func(u *unstructured.Unstructured) { c.piece.NodePools = append(c.piece.NodePools, newNodePool(u)) }))
	if err != nil {
		return err
	}
	// The agent reads these for the analysis too, so they are not one of the kinds
	// that need another permission.
	deployments := Kind{Group: "apps", Kind: "Deployment", State: active, resource: "deployments"}
	var found *autoscaler
	err = c.list(ctx, &deployments, pages(c.client.AppsV1().Deployments("").List,
		func(l *appsv1.DeploymentList) []appsv1.Deployment { return l.Items }, func(d *appsv1.Deployment) {
			if found == nil {
				found = newAutoscaler(d)
			}
			if version, ok := karpenterVersion(d); ok {
				c.piece.Karpenter = &agentv1.Karpenter{Version: version}
			}
		}))
	if err != nil {
		return err
	}
	if deployments.State != active {
		c.missing = append(c.missing, deployments.Kind)
	}
	return c.readStatus(ctx, found)
}

// readStatus reads the status of the Cluster Autoscaler. If there is one but no
// Deployment, the provider of the cluster runs it.
func (c *round) readStatus(ctx context.Context, found *autoscaler) error {
	k := &c.kinds[status]
	if found == nil {
		found = &autoscaler{statusNamespace: metav1.NamespaceSystem, statusMap: autoscalerName + "-status"}
	} else {
		c.piece.ClusterAutoscaler = found.facts
	}
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	m, err := c.client.CoreV1().ConfigMaps(found.statusNamespace).Get(ctx, found.statusMap, metav1.GetOptions{})
	switch {
	case apierrors.IsForbidden(err):
		k.set(forbidden, "missing permission to read the ConfigMap %s/%s with the status of the Cluster Autoscaler",
			found.statusNamespace, found.statusMap)
		return nil
	case apierrors.IsNotFound(err):
		k.State, k.Message = active, ""
		return nil
	case err != nil:
		k.set(failed, "can't read the status of the Cluster Autoscaler: %v", err)
		return err
	}
	k.State, k.Message, k.Count = active, "", 1
	if found.facts == nil {
		found.facts = &agentv1.ClusterAutoscaler{}
		c.piece.ClusterAutoscaler = found.facts
	}
	addStatus(found.facts, m)
	return nil
}

// lister reads one page, and returns how many objects it had and how to go on.
type lister func(context.Context, metav1.ListOptions) (n int, next string, err error)

func pages[L metav1.ListInterface, T any](
	list func(context.Context, metav1.ListOptions) (L, error), items func(L) []T, add func(*T),
) lister {
	return func(ctx context.Context, o metav1.ListOptions) (int, string, error) {
		page, err := list(ctx, o)
		if err != nil {
			return 0, "", err
		}
		all := items(page)
		for i := range all {
			add(&all[i])
		}
		return len(all), page.GetContinue(), nil
	}
}

// read reads all objects of a kind, if that is possible.
func (c *round) read(ctx context.Context, kind int, page lister) error {
	if c.kinds[kind].State != active {
		return nil
	}
	return c.list(ctx, &c.kinds[kind], page)
}

func (c *round) list(ctx context.Context, k *Kind, page lister) error {
	o := metav1.ListOptions{Limit: c.page}
	for restarted := false; ; {
		n, next, err := func() (int, string, error) {
			ctx, cancel := context.WithTimeout(ctx, requestTime)
			defer cancel()
			return page(ctx, o)
		}()
		var answer apierrors.APIStatus
		switch {
		case apierrors.IsForbidden(err):
			k.forbid()
			return nil
		case o.Continue == "" && k.Group == karpenterGroup && apierrors.IsNotFound(err):
			k.set(notInstalled, "")
			return nil
		case apierrors.IsResourceExpired(err) && !restarted && errors.As(err, &answer) && answer.Status().Continue != "":
			// The version that was listed is gone. This token goes on after the last
			// object with a newer one, which is good enough: a list of all kinds isn't
			// one moment anyway.
			o.Continue, restarted = answer.Status().Continue, true
			continue
		case err != nil:
			k.set(failed, "can't read %s: %v", k.name(), err)
			return fmt.Errorf("can't read %s: %w", k.name(), err)
		}
		k.Count += n
		if err := c.out.Add(c.take()); err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		o.Continue, restarted = next, false
	}
}
