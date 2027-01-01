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

package drain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// NodeLabel has the id of the drain for which a node is cordoned. Without it, Sartor
	// never uncordons a node.
	NodeLabel = "sartor.sartorproj.io/drain"
	// manager is who the cordon belongs to in the managedFields of a node.
	manager = "sartor-drain"
)

// cordoned is who has cordoned a node.
type cordoned int

const (
	byNobody cordoned = iota
	byUs
	byOthers
)

// cordonOf finds out who has cordoned a node. Kubernetes keeps who has set each field, and
// somebody who uncordons a node and cordons it again owns the field from then on.
func cordonOf(n *corev1.Node) cordoned {
	if !n.Spec.Unschedulable {
		return byNobody
	}
	ours := false
	for _, m := range n.ManagedFields {
		if m.FieldsV1 == nil {
			continue
		}
		var fields struct {
			Spec map[string]json.RawMessage `json:"f:spec"`
		}
		if json.Unmarshal(m.FieldsV1.GetRawBytes(), &fields) != nil {
			return byOthers // It can't be read, so it isn't known.
		}
		if _, ok := fields.Spec["f:unschedulable"]; !ok {
			continue
		}
		if m.Manager != manager {
			return byOthers
		}
		ours = true
	}
	if !ours {
		return byOthers
	}
	return byUs
}

// node returns a node, or nil if it is gone. It asks for a list, because the agent isn't
// allowed anything else.
func (d *Drainer) node(ctx context.Context, name, uid string) (*corev1.Node, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	var list corev1.NodeList
	if err := d.Client.List(ctx, &list, client.MatchingFields{"metadata.name": name}); err != nil {
		return nil, fmt.Errorf("reading the node %s: %w", name, err)
	}
	for i := range list.Items {
		if n := &list.Items[i]; n.Name == name && string(n.UID) == uid {
			return n, nil
		}
	}
	return nil, nil
}

// patchNode changes the label and the cordon together, if the node still is as it was read.
func (d *Drainer) patchNode(ctx context.Context, name, version string, label, unschedulable any) (*corev1.Node, error) {
	change := map[string]any{"metadata": map[string]any{"resourceVersion": version, "labels": map[string]any{NodeLabel: label}}}
	if unschedulable != keep {
		change["spec"] = map[string]any{"unschedulable": unschedulable}
	}
	patch, err := json.Marshal(change)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTime)
	defer cancel()
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := d.Client.Patch(ctx, n, client.RawPatch(types.MergePatchType, patch), client.FieldOwner(manager)); err != nil {
		return nil, err
	}
	return n, nil
}

// keep leaves the cordon as it is.
const keep = "keep"

var errNotOurs = errors.New("the cordon isn't from Sartor, as far as Kubernetes knows")

// cordon cordons the node that was checked. It is an error if the node changed since.
func (d *Drainer) cordon(ctx context.Context, name, version, drain string) error {
	ctx, cancel, err := d.lock.safe(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	n, err := d.patchNode(ctx, name, version, drain, true)
	if err != nil {
		return err
	}
	if cordonOf(n) != byUs {
		// Nobody could tell later whose it is, so it is taken back while that is certain.
		_, err := d.patchNode(ctx, name, n.ResourceVersion, nil, nil)
		return errors.Join(errNotOurs, err)
	}
	return nil
}

// release takes back what cordon did, and nothing else. A cordon that somebody else has
// made stays.
func (d *Drainer) release(ctx context.Context, n *corev1.Node) (left bool, err error) {
	if cordonOf(n) == byUs {
		_, err = d.patchNode(ctx, n.Name, n.ResourceVersion, nil, nil)
		return false, err
	}
	_, err = d.patchNode(ctx, n.Name, n.ResourceVersion, nil, keep)
	return true, err
}
