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
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/sartorproj/sartor/internal/consolidation"
	"github.com/sartorproj/sartor/internal/nodes"
)

// Consolidation is what keeps Karpenter or the Cluster Autoscaler from removing nodes.
type Consolidation struct {
	*consolidation.Report
	// Unavailable is why there is nothing else.
	Unavailable string `json:"unavailable,omitempty"`
}

func checkNodes(ctx context.Context, opts Options) *Consolidation {
	unavailable := func(format string, args ...any) *Consolidation {
		return &Consolidation{Unavailable: fmt.Sprintf(format, args...)}
	}
	switch {
	case opts.Nodes == nil:
		return nil
	case len(opts.Namespaces) > 0:
		return unavailable("This needs the pods of all namespaces, so it is left out of a scan of some.")
	}
	snapshot, kinds, err := opts.Nodes.ReadOnce(ctx)
	switch {
	case ctx.Err() != nil:
		return unavailable("The nodes and pods could not be read before the time ran out.")
	case err != nil:
		return unavailable("The nodes and pods could not be read: %v", err)
	case snapshot == nil:
		var missing []string
		for _, k := range kinds {
			if (k.Kind == "Pod" || k.Kind == "Node") && k.Message != "" {
				missing = append(missing, k.Message)
			}
		}
		return unavailable("The nodes and pods could not be read: %s.", strings.Join(missing, ", "))
	}
	facts, err := nodes.Decode(snapshot.Data)
	if err != nil {
		return unavailable("The nodes and pods could not be read: %v", err)
	}
	out := &Consolidation{Report: consolidation.Assess(ctx, facts, consolidation.Options{
		Cluster: opts.Cluster, CollectedAt: snapshot.CollectedAt.UTC(), Prices: consolidation.Prices{Source: consolidation.PriceList},
	}).Report}
	for _, k := range kinds {
		if k.Message != "" {
			out.Notes = append(out.Notes, "Warning: "+k.Message+".")
		}
	}
	return out
}

func (c *Consolidation) part() *part {
	p := &part{title: "Nodes that can't be removed", notesTitle: "Notes about nodes"}
	switch {
	case c.Unavailable != "":
		p.remarks = []string{c.Unavailable}
		return p
	case len(c.Autoscalers) == 0:
		p.remarks = append([]string{"Neither Karpenter nor the Cluster Autoscaler was found, so nothing removes nodes that are not needed."}, c.Notes...)
		return p
	}
	p.summary = c.summary()
	if c.Totals.Removable.PerMonth > 0 {
		p.remarks = append(p.remarks, "The amounts are list prices of whole nodes. They can be about the same resources as the savings above, so don't add them up. "+
			"Each node counts once in the total, but in the row of every blocker that holds it.")
	}
	p.remarks = append(p.remarks, c.Notes...)
	table := partTable{
		title: "What keeps them", noun: "more blocker",
		header: []string{"Object", "Blocker", "Autoscaler", "Nodes", "Saved per month", "With all fixed", "Why not more"},
	}
	for i := range c.Blockers {
		b := &c.Blockers[i]
		id := objectText(b.Object)
		table.rows = append(table.rows, []string{
			id, blockerTexts[b.Code], autoscalerTexts[b.Autoscaler], number(float64(b.Nodes)),
			savingText(b.Alone, b.Currency), savingText(b.Together, b.Currency), cmp.Or(reasonTexts[b.Reason], "-"),
		})
		if i >= tableRows {
			continue
		}
		p.notes = append(p.notes, partNote{id, b.Message})
		if b.Fix != nil {
			p.notes = append(p.notes, partNote{id, strings.TrimSpace(b.Fix.Text + " " + b.Fix.Warning)})
		}
	}
	if len(table.rows) > 0 {
		p.tables = []partTable{table}
	}
	return p
}

func (c *Consolidation) summary() [][2]string {
	r := c.Totals.Removable
	text := "none"
	switch {
	case r.PerMonth > 0:
		text = moneyIn(r.PerMonth, c.Pricing.Currency) + " per month once " + count(r.Nodes, "node") + " can be removed"
		if r.WithoutPrice > 0 {
			text += fmt.Sprintf(", %d of them without a price", r.WithoutPrice)
		}
	case r.Nodes > 0:
		text = count(r.Nodes, "node") + " without a price can be removed"
	}
	names := make([]string, 0, len(c.Autoscalers))
	for _, a := range c.Autoscalers {
		name := autoscalerTexts[a.Name]
		if a.Version != "" {
			name += " " + a.Version
		}
		names = append(names, fmt.Sprintf("%s (%s)", name, count(a.Nodes, "node")))
	}
	out := [][2]string{
		{"Savings", text},
		{"Nodes", fmt.Sprintf("%d, of which %d are held", c.Totals.Nodes, c.Totals.Blocked)},
		{"Autoscalers", strings.Join(names, ", ")},
	}
	if c.Pricing.AsOf != "" {
		out = append(out, [2]string{"Prices", "list prices as of " + c.Pricing.AsOf})
	}
	return out
}

func objectText(o consolidation.Object) string {
	id := o.Kind + "/" + o.Name
	if o.Namespace != "" {
		id = o.Namespace + "/" + id
	}
	return id
}

func savingText(s consolidation.Saving, currency string) string {
	switch {
	case s.Nodes == 0:
		return "-"
	case s.WithoutPrice == s.Nodes:
		return count(s.Nodes, "node")
	}
	return moneyIn(s.PerMonth, currency)
}

var autoscalerTexts = map[consolidation.Autoscaler]string{
	consolidation.Karpenter: "Karpenter", consolidation.ClusterAutoscaler: "Cluster Autoscaler",
}

var blockerTexts = map[consolidation.Code]string{
	consolidation.CodePDBNeverAllows:       "budget never allows an eviction",
	consolidation.CodePDBNotNow:            "budget allows no eviction now",
	consolidation.CodePDBSyncFailed:        "budget can't be worked out",
	consolidation.CodeSeveralPDBs:          "several budgets for a pod",
	consolidation.CodeDoNotDisrupt:         "do-not-disrupt",
	consolidation.CodeNotSafeToEvict:       "not safe to evict",
	consolidation.CodeLocalStorage:         "local storage",
	consolidation.CodePodWithoutController: "pod without a controller",
	consolidation.CodeCustomController:     "custom controller",
	consolidation.CodeSystemPod:            "system pod without a budget",
	consolidation.CodeNodeAnnotation:       "annotation on the node",
	consolidation.CodeConsolidationOff:     "consolidation is off",
	consolidation.CodeOnlyEmptyNodes:       "only empty nodes",
	consolidation.CodeBudgetZero:           "disruption budget is zero",
	consolidation.CodeStaticPool:           "fixed number of nodes",
	consolidation.CodePinnedToNode:         "pinned to the node",
	consolidation.CodeVolumeOnNode:         "volume on the node",
	consolidation.CodeOutdatedAnnotation:   "outdated annotation",
}

var reasonTexts = map[consolidation.Reason]string{
	consolidation.ReasonRecent:        "less than a day old",
	consolidation.ReasonOtherBlockers: "other blockers",
	consolidation.ReasonNoRoom:        "pods fit nowhere else",
	consolidation.ReasonTooBusy:       "above the utilization threshold",
	consolidation.ReasonPoolMinimum:   "pool can't get smaller",
	consolidation.ReasonTemporary:     "goes by itself",
	consolidation.ReasonJob:           "a job runs",
	consolidation.ReasonNotSure:       "can't be judged",
	consolidation.ReasonNoPrice:       "no price",
	consolidation.ReasonNoEffect:      "has no effect",
}
