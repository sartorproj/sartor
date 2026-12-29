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

package scan

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/pricing"
)

// providerIDs maps the scheme of a node's spec.providerID to the provider in
// the built-in price tables.
var providerIDs = map[string]string{"aws": "aws", "azure": "azure", "gce": "gcp"}

// GuessPrices returns the built-in prices of the provider and region most
// nodes run in. The note says that they are guessed, or why there are none.
// It never replaces an unknown region by another one.
func GuessPrices(ctx context.Context, reader client.Reader) pricing.Prices {
	noPrice := func(format string, args ...any) pricing.Prices {
		return pricing.Prices{Note: fmt.Sprintf(format, args...) + "; set --pricing-provider and --pricing-region to get cost figures"}
	}
	nodes := &corev1.NodeList{}
	// One page is enough to tell where the cluster runs.
	if err := reader.List(ctx, nodes, client.Limit(listPageSize)); err != nil {
		return noPrice("the cloud provider is unknown because the nodes cannot be read (%v)", err)
	}

	type place struct{ provider, region string }
	counts := map[place]int{}
	var most place
	for _, n := range nodes.Items {
		scheme, _, _ := strings.Cut(n.Spec.ProviderID, "://")
		p := place{provider: providerIDs[scheme], region: n.Labels[corev1.LabelTopologyRegion]}
		if p.provider == "" {
			continue
		}
		counts[p]++
		if c := counts[p]; c > counts[most] || (c == counts[most] && p.provider+p.region < most.provider+most.region) {
			most = p
		}
	}
	if most.provider == "" {
		return noPrice("the nodes do not name a cloud provider with built-in prices")
	}
	if most.region == "" {
		return noPrice("the nodes run on %s but do not name their region", most.provider)
	}
	price, err := pricing.Lookup(most.provider, most.region)
	if err != nil {
		return noPrice("there is no built-in price for %s region %s, where the nodes run", most.provider, most.region)
	}

	var out pricing.Prices
	out.Fill(price)
	share := ""
	if n := counts[most]; n < len(nodes.Items) {
		share = fmt.Sprintf(" of %d of %d nodes", n, len(nodes.Items))
	}
	out.Note = fmt.Sprintf("%s %s is guessed from the provider ID and region%s; set --pricing-provider and --pricing-region to change it",
		price.Provider, price.Region, share)
	return out
}
