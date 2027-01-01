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
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
)

const isFalse = "False"

// nodeConditions are those that are recorded, with what they are when all is well.
var nodeConditions = [...]struct{ name, good string }{
	{"Ready", "True"}, {"MemoryPressure", isFalse}, {"DiskPressure", isFalse}, {"PIDPressure", isFalse}, {"NetworkUnavailable", isFalse},
}

// nodeState is what is kept of a node.
type nodeState struct {
	conditions [len(nodeConditions)]string
	cordoned   bool
	kubelet    string
}

type nodes struct{ *Recorder }

func nodeKey(name string) agentlink.Key { return agentlink.Key{Kind: kindNode, Name: name} }

func (w nodes) known(fn func(agentlink.Key)) {
	for name := range w.nodes {
		fn(nodeKey(name))
	}
}

func (w nodes) deleted(k agentlink.Key) {
	if _, ok := w.nodes[k.Name]; !ok {
		return
	}
	delete(w.nodes, k.Name)
	c := changeOf(node, w.now(), k, nil)
	c.Reason = "Removed"
	w.put(c)
}

func (w nodes) seen(o *unstructured.Unstructured, live bool) {
	k := nodeKey(o.GetName())
	old, known := w.nodes[k.Name]
	var next nodeState
	next.cordoned, _, _ = unstructured.NestedBool(o.Object, "spec", "unschedulable")
	next.kubelet, _, _ = unstructured.NestedString(o.Object, "status", "nodeInfo", "kubeletVersion")
	for i, c := range nodeConditions {
		next.conditions[i], _ = conditionOf(o, c.name)["status"].(string)
	}
	w.nodes[k.Name] = next
	if !known {
		if live {
			c := changeOf(node, w.timeOf(o.GetCreationTimestamp().Time), k, nil)
			c.Reason = "Added"
			w.put(c)
		}
		return
	}
	change := func(reason, path, before, after string) *agentv1.RecordedChange {
		c := changeOf(node, w.now(), k, nil)
		c.Reason, c.Fields = reason, []*agentv1.FieldChange{{Path: path, Before: present(before), After: present(after)}}
		return c
	}
	for i, condition := range nodeConditions {
		before, after := old.conditions[i], next.conditions[i]
		// A node has no conditions until its kubelet has started.
		if before == after || before == "" && after == condition.good && i > 0 {
			continue
		}
		reason := condition.name
		if i == 0 && after != condition.good {
			reason = "NotReady"
		}
		c := change(reason, "status.conditions[type="+condition.name+"].status", before, after)
		state := conditionOf(o, condition.name)
		message, _ := state["message"].(string)
		c.Message = textOf(message)
		if changed, ok := state["lastTransitionTime"].(string); ok {
			if at, err := time.Parse(time.RFC3339, changed); err == nil && w.now().Sub(at) < time.Hour {
				c.At = timestamppb.New(w.timeOf(at))
			}
		}
		w.put(c)
	}
	if old.cordoned != next.cordoned {
		reason, before, after := "Cordoned", "", "true"
		if old.cordoned {
			reason, before, after = "Uncordoned", after, ""
		}
		w.put(change(reason, "spec.unschedulable", before, after))
	}
	if old.kubelet != next.kubelet && old.kubelet != "" {
		w.put(change("Updated", "status.nodeInfo.kubeletVersion", old.kubelet, next.kubelet))
	}
}

func present(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
