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

package consolidation

import agentv1 "github.com/sartorproj/sartor/api/agent/v1"

// Fits returns the names of the nodes that could take each waiting pod, by the name
// of the pod. The test in test/scheduler compares it with what kube-scheduler says.
func Fits(facts *agentv1.NodeFacts) map[string][]string {
	c := newCluster(facts)
	out := map[string][]string{}
	for _, p := range c.pods {
		if p.node != nil {
			continue
		}
		out[p.Name] = []string{}
		for _, n := range c.nodes {
			if c.canRun(p, n) {
				out[p.Name] = append(out[p.Name], n.Name)
			}
		}
	}
	return out
}
