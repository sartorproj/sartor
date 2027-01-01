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
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"

	"k8s.io/apimachinery/pkg/api/resource"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/savings"
)

// Output formats of Write.
const (
	FormatTable    = "table"
	FormatJSON     = "json"
	FormatMarkdown = "markdown"
)

// unknownText stands for a value that is not known.
const unknownText = "unknown"

const noneText = "none"

// tableRows is the number of workloads FormatTable shows.
const tableRows = 20

// Write writes the report in one of the output formats.
func (r *Report) Write(w io.Writer, format string) error {
	switch format {
	case FormatJSON:
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	case FormatMarkdown:
		_, err := io.WriteString(w, r.markdown())
		return err
	case FormatTable:
		_, err := io.WriteString(w, r.table())
		return err
	}
	return fmt.Errorf("unknown output format %q", format)
}

func (r *Report) table() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Sartor scan of %s, usage of the last %s\n\n", plain(r.clusterName()), r.Window)
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	for _, line := range r.summary() {
		_, _ = fmt.Fprintf(tw, "%s\t%s\n", line[0], plain(line[1]))
	}
	_ = tw.Flush()
	for _, s := range r.remarks() {
		fmt.Fprintf(&b, "\n%s\n", plain(s))
	}

	var shown []*Workload
	for _, sec := range r.sections() {
		rows := sec.workloads[:min(len(sec.workloads), tableRows)]
		shown = append(shown, rows...)
		fmt.Fprintf(&b, "\n%s\n\n", sec.title)
		tw = tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, strings.ToUpper(strings.Join(r.columns(sec), "\t")))
		for _, wl := range rows {
			cells := r.row(sec, wl)
			for j := range cells {
				cells[j] = plain(cells[j])
			}
			_, _ = fmt.Fprintln(tw, strings.Join(cells, "\t"))
		}
		_ = tw.Flush()
		if hidden := len(sec.workloads) - len(rows); hidden > 0 {
			fmt.Fprintf(&b, "\n%s not shown; use --output markdown or json for all.\n", count(hidden, "more workload"))
		}
	}
	var notes strings.Builder
	for _, wl := range shown {
		for i, note := range wl.details() {
			if i == 0 {
				fmt.Fprintf(&notes, "\n%s:\n", plain(wl.id()))
			}
			fmt.Fprintf(&notes, "  - %s\n", plain(note))
		}
	}
	if notes.Len() > 0 {
		b.WriteString("\nNotes\n" + notes.String())
	}
	for _, p := range r.parts() {
		p.table(&b)
	}
	return b.String()
}

// part is a part of the report after the workloads.
type part struct {
	title, notesTitle string
	summary           [][2]string
	remarks           []string
	tables            []partTable
	notes             []partNote
}

type partTable struct {
	title  string
	header []string
	rows   [][]string
	// noun names a row.
	noun string
}

// partNote is a note about something in the tables.
type partNote struct{ id, text string }

func (r *Report) parts() []*part {
	var out []*part
	if r.GPU != nil {
		out = append(out, r.GPU.part(r.clusterName()))
	}
	if r.Consolidation != nil {
		out = append(out, r.Consolidation.part())
	}
	return out
}

// table writes the part for FormatTable.
func (p *part) table(b *strings.Builder) {
	fmt.Fprintf(b, "\n%s\n", p.title)
	if len(p.summary) > 0 {
		b.WriteString("\n")
		tw := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
		for _, line := range p.summary {
			_, _ = fmt.Fprintf(tw, "%s\t%s\n", line[0], plain(line[1]))
		}
		_ = tw.Flush()
	}
	for _, s := range p.remarks {
		fmt.Fprintf(b, "\n%s\n", plain(s))
	}
	for _, t := range p.tables {
		fmt.Fprintf(b, "\n%s\n\n", t.title)
		tw := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, strings.ToUpper(strings.Join(t.header, "\t")))
		rows := t.rows[:min(len(t.rows), tableRows)]
		for _, cells := range rows {
			for i := range cells {
				cells[i] = plain(cells[i])
			}
			_, _ = fmt.Fprintln(tw, strings.Join(cells, "\t"))
		}
		_ = tw.Flush()
		if hidden := len(t.rows) - len(rows); hidden > 0 {
			fmt.Fprintf(b, "\n%s not shown; use --output markdown or json for all.\n", count(hidden, t.noun))
		}
	}
	if len(p.notes) > 0 {
		fmt.Fprintf(b, "\n%s\n", p.notesTitle)
	}
	for i, n := range p.notes {
		if i == 0 || p.notes[i-1].id != n.id {
			fmt.Fprintf(b, "\n%s:\n", plain(n.id))
		}
		fmt.Fprintf(b, "  - %s\n", plain(n.text))
	}
}

func (r *Report) markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Sartor scan of %s\n\nUsage of the last %s, generated %s.\n\n",
		escape(r.clusterName()), r.Window, r.GeneratedAt.Format("2006-01-02 15:04 MST"))
	b.WriteString("| | |\n|---|---|\n")
	for _, line := range r.summary() {
		fmt.Fprintf(&b, "| %s | %s |\n", line[0], escape(line[1]))
	}
	for _, s := range r.remarks() {
		fmt.Fprintf(&b, "\n%s\n", escape(s))
	}

	var notes strings.Builder
	for _, sec := range r.sections() {
		header := r.columns(sec)
		fmt.Fprintf(&b, "\n## %s\n\n| %s |\n|%s\n", sec.title, strings.Join(header, " | "), strings.Repeat("---|", len(header)))
		for _, wl := range sec.workloads {
			cells := r.row(sec, wl)
			for j := range cells {
				cells[j] = escape(cells[j])
			}
			fmt.Fprintf(&b, "| %s |\n", strings.Join(cells, " | "))
			for _, note := range wl.details() {
				fmt.Fprintf(&notes, "- %s: %s\n", escape(wl.id()), escape(note))
			}
		}
	}
	if notes.Len() > 0 {
		fmt.Fprintf(&b, "\n## Notes\n\n%s", notes.String())
	}
	if len(r.Skipped) > 0 {
		b.WriteString("\n## Skipped\n\n| Workload | Reason |\n|---|---|\n")
		for _, s := range r.Skipped {
			reason := skipReasons[s.Reason]
			if s.Message != "" {
				reason += ": " + s.Message
			}
			fmt.Fprintf(&b, "| %s | %s |\n", escape(workloadID(s.Namespace, s.Kind, s.Name, s.Component)), escape(reason))
		}
	}
	for _, p := range r.parts() {
		p.markdown(&b)
	}
	return b.String()
}

// markdown writes the part for FormatMarkdown.
func (p *part) markdown(b *strings.Builder) {
	fmt.Fprintf(b, "\n## %s\n", p.title)
	if len(p.summary) > 0 {
		b.WriteString("\n| | |\n|---|---|\n")
		for _, line := range p.summary {
			fmt.Fprintf(b, "| %s | %s |\n", line[0], escape(line[1]))
		}
	}
	for _, s := range p.remarks {
		fmt.Fprintf(b, "\n%s\n", escape(s))
	}
	for _, t := range p.tables {
		fmt.Fprintf(b, "\n### %s\n\n| %s |\n|%s\n", t.title, strings.Join(t.header, " | "), strings.Repeat("---|", len(t.header)))
		for _, cells := range t.rows {
			for i := range cells {
				cells[i] = escape(cells[i])
			}
			fmt.Fprintf(b, "| %s |\n", strings.Join(cells, " | "))
		}
	}
	for i, n := range p.notes {
		if i == 0 {
			fmt.Fprintf(b, "\n### %s\n\n", p.notesTitle)
		}
		fmt.Fprintf(b, "- %s: %s\n", escape(n.id), escape(n.text))
	}
}

// section is a table of workloads.
type section struct {
	title string
	// cost is the title of the cost column, and sign turns a net saving into
	// its value.
	cost      string
	sign      float64
	workloads []*Workload
}

// sections splits the workloads into those with too little, which need
// attention first and are not savings, the savings, and those that are not in
// the totals because the confidence is low.
func (r *Report) sections() []section {
	under := section{title: "Under-provisioned workloads", cost: "Added per month", sign: -1}
	rest := section{title: "Savings by workload", cost: "Saved per month", sign: 1}
	low := section{title: "Low confidence, not in the net savings", cost: "Would save per month", sign: 1}
	for i := range r.Workloads {
		w := &r.Workloads[i]
		switch {
		case w.Provisioning == autoscalingv1alpha1.ProvisioningUnder:
			under.workloads = append(under.workloads, w)
		case w.lowConfidence() && (w.CPUCores > 0 || w.MemoryGiB > 0):
			low.workloads = append(low.workloads, w)
		default:
			rest.workloads = append(rest.workloads, w)
		}
	}
	slices.SortStableFunc(under.workloads, func(a, b *Workload) int {
		switch {
		case a.Protected == b.Protected:
			return 0
		case a.Protected:
			return -1
		}
		return 1
	})
	return slices.DeleteFunc([]section{under, rest, low}, func(s section) bool { return len(s.workloads) == 0 })
}

// details are the message of an under-provisioned workload, why the confidence
// is low, and the notes.
func (w *Workload) details() []string {
	var out []string
	if w.Provisioning == autoscalingv1alpha1.ProvisioningUnder && w.Message != "" {
		out = append(out, w.Message)
	}
	if w.lowConfidence() {
		text := fmt.Sprintf("Confidence is low (%d of 100).", w.Confidence.Score)
		for _, reason := range w.Confidence.Reasons {
			text += " " + reason.Message
		}
		out = append(out, text)
	}
	return append(out, w.Notes...)
}

// signals summarizes the OOM kills and the throttling of the containers.
func (w *Workload) signals() string {
	var kills, throttled int32
	atLeast := ""
	for _, s := range w.Signals {
		if s.OOMKills != nil {
			kills += *s.OOMKills
		}
		if s.OOMKillsAtLeast {
			atLeast = "at least "
		}
		if s.CPUThrottledPercent != nil {
			throttled = max(throttled, *s.CPUThrottledPercent)
		}
	}
	var out []string
	if kills > 0 {
		out = append(out, atLeast+count(int(kills), "OOM kill"))
	}
	if throttled > 0 {
		out = append(out, fmt.Sprintf("throttled %d%%", throttled))
	}
	switch {
	case w.signalsUnknown():
		out = append(out, unknownText)
	case len(out) == 0:
		out = append(out, "none")
	}
	return strings.Join(out, ", ")
}

func (w *Workload) confidence() string {
	if w.Confidence == nil {
		return unknownText
	}
	return string(w.Confidence.Level)
}

func (r *Report) clusterName() string {
	if r.Cluster == "" {
		return "the cluster"
	}
	return r.Cluster
}

func (w *Workload) id() string { return workloadID(w.Namespace, w.Kind, w.Name, w.Component) }

// workloadID names a workload, with its component if it has one.
func workloadID(namespace, kind, name, component string) string {
	id := namespace + "/" + kind + "/" + name
	if component != "" {
		id += "/" + component
	}
	return id
}

// skipReasons describes the values of Skipped.Reason.
var skipReasons = map[string]string{
	SkippedNoMetrics:    "no usage metrics",
	SkippedScaledToZero: "scaled to zero",
	SkippedSuspended:    "suspended",
	SkippedTimeout:      "not reached in time",
	SkippedNoPermission: "can't be read",
	SkippedNotSupported: "not supported",
	SkippedFailed:       "failed",
}

// summary returns the headline figures as label and value.
func (r *Report) summary() [][2]string {
	var out [][2]string
	add := func(label, value string) { out = append(out, [2]string{label, value}) }

	t := r.Totals
	if t.Cost != nil {
		value := r.money(t.Cost.NetPerMonth) + " per month"
		if t.Cost.IncreasePerMonth > 0 {
			value += fmt.Sprintf(" (%s saved, %s more for under-provisioned containers)",
				r.money(t.Cost.ReclaimablePerMonth), r.money(t.Cost.IncreasePerMonth))
		}
		add("Net savings", value)
	}
	add("CPU requests", change(t.RequestedCPUCores, t.CPUCores, "cores"))
	add("Memory requests", change(t.RequestedMemoryGiB, t.MemoryGiB, "GiB"))

	if low := t.LowConfidence; low.CPUCores > 0 || low.MemoryGiB > 0 {
		value := fmt.Sprintf("%s cores and %s GiB", number(low.CPUCores), number(low.MemoryGiB))
		if low.Cost != nil {
			value = r.money(low.Cost.ReclaimablePerMonth) + " per month"
		}
		add("Low confidence", fmt.Sprintf("%s more from %s, not counted above: Sartor does not lower their requests automatically",
			value, count(low.Workloads, "workload")))
	}

	analyzed := fmt.Sprintf("%d of %d analyzed", t.Analyzed, t.Workloads)
	reasons := map[string]int{}
	for _, s := range r.Skipped {
		reasons[s.Reason]++
	}
	for _, reason := range []string{SkippedNoMetrics, SkippedScaledToZero, SkippedSuspended, SkippedTimeout, SkippedNoPermission, SkippedNotSupported, SkippedFailed} {
		if n := reasons[reason]; n > 0 {
			analyzed += fmt.Sprintf(", %d %s", n, skipReasons[reason])
		}
	}
	add("Workloads", analyzed)
	if t.UnderProvisioned > 0 {
		value := strconv.Itoa(t.UnderProvisioned)
		if t.Protected > 0 {
			value += fmt.Sprintf(", of which %d were OOM-killed or throttled and never count as a saving", t.Protected)
		}
		add("Under-provisioned", value)
	}
	if r.MetricsSource != "" {
		add("Metrics", r.MetricsSource)
	}
	add("Prices", r.priceSummary())
	return out
}

func (r *Report) priceSummary() string {
	p := r.Pricing
	if !p.Priced() {
		return "none, so there are no cost figures"
	}
	unit := func(price *float64, per string) string {
		if price == nil {
			return "no price per " + per
		}
		return r.symbol(strconv.FormatFloat(*price, 'g', 4, 64)) + " per " + per
	}
	out := unit(p.CPUPricePerCoreHour, "core hour") + ", " + unit(p.MemPricePerGiBHour, "GiB hour")
	switch p.Source {
	case pricing.SourceStatic:
		out += fmt.Sprintf(", %s %s list price as of %s", p.Provider, p.Region, p.AsOf)
	case pricing.SourceOpenCost:
		out += ", from OpenCost"
		if p.AsOf != "" {
			out += " as of " + p.AsOf
		}
	case pricing.SourceOverride:
		out += ", configured"
	}
	return out
}

// remarks returns what limits the figures, one sentence each.
func (r *Report) remarks() []string {
	var out []string
	if r.Partial {
		out = append(out, "This report is partial: some workloads could not be analyzed. "+
			"The largest ones are analyzed first; raise --timeout or --concurrency to cover more.")
	}
	if r.Pricing.Note != "" {
		out = append(out, "About the prices: "+r.Pricing.Note+".")
	}
	if r.Pricing.Priced() {
		if r.Pricing.Currency == "" {
			reason := "The prices have no currency"
			if r.Pricing.Source == pricing.SourceOpenCost {
				reason = "OpenCost does not report the currency of its prices"
			}
			out = append(out, reason+", so the amounts are shown without one.")
		}
		out = append(out, "Savings are the price of the requested resources. The bill only drops when the freed capacity is removed from the cluster.")
	}
	if n := r.Totals.SignalsUnknown; n > 0 {
		out = append(out, fmt.Sprintf("For %s the metrics do not tell whether containers were OOM-killed or throttled. "+
			"They are marked unknown: check them before you lower their requests.", count(n, "workload")))
	}
	if r.ComparisonWindow == "" && r.Totals.Analyzed > 0 {
		out = append(out, "The usage was not compared with earlier weeks, so the confidence does not tell whether the last "+r.Window+
			" were unusually quiet.")
	}
	for _, warning := range r.Warnings {
		out = append(out, "Warning: "+warning)
	}
	return out
}

func (r *Report) columns(s section) []string {
	out := []string{"Workload", "Replicas", "CPU per pod", "Memory per pod", "Status", "OOM / throttling", "Confidence"}
	if r.Pricing.Priced() {
		out = append(out, s.cost)
	}
	return out
}

func (r *Report) row(s section, w *Workload) []string {
	cpu := func(v autoscalingv1alpha1.ResourceValues) *resource.Quantity { return v.CPU }
	memory := func(v autoscalingv1alpha1.ResourceValues) *resource.Quantity { return v.Memory }
	out := []string{
		w.id(),
		w.pods(),
		podRequests(w.Containers, cpu, func(v float64) string { return strconv.FormatFloat(math.Ceil(v*1000), 'f', 0, 64) + "m" }),
		podRequests(w.Containers, memory, func(v float64) string { return strconv.FormatFloat(math.Ceil(v/(1<<20)), 'f', 0, 64) + "Mi" }),
		statuses[w.Provisioning],
		w.signals(),
		w.confidence(),
	}
	if r.Pricing.Priced() {
		cost := "-"
		if w.Cost != nil {
			cost = r.money(s.sign * w.Cost.NetPerMonth)
		}
		out = append(out, cost)
	}
	return out
}

// pods is the replica count, or the average number of running pods if they run
// to completion.
func (w *Workload) pods() string {
	switch {
	case w.PodSecondsPerDay == nil && w.Replicas == 0:
		return unknownText
	case w.PodSecondsPerDay == nil:
		return strconv.Itoa(int(w.Replicas))
	}
	average := *savings.Pods(nil, w.PodSecondsPerDay)
	if average > 0 && average < 0.01 {
		return "<0.01 on average"
	}
	return number(average) + " on average"
}

// statuses describes the values of Workload.Provisioning.
var statuses = map[autoscalingv1alpha1.ProvisioningState]string{
	autoscalingv1alpha1.ProvisioningOK:      "ok",
	autoscalingv1alpha1.ProvisioningOver:    "over-provisioned",
	autoscalingv1alpha1.ProvisioningUnder:   "under-provisioned",
	autoscalingv1alpha1.ProvisioningUnknown: unknownText,
}

// podRequests is the current and the recommended request of a pod, as in
// "500m -> 120m". Unset requests are left out of the sums.
func podRequests(
	containers []autoscalingv1alpha1.ContainerRecommendation,
	get func(autoscalingv1alpha1.ResourceValues) *resource.Quantity, format func(float64) string,
) string {
	sum := func(of func(autoscalingv1alpha1.ContainerRecommendation) autoscalingv1alpha1.ResourceRequirements) string {
		total, set := 0.0, false
		for _, c := range containers {
			if q := get(requests(of(c))); q != nil {
				total, set = total+q.AsApproximateFloat64(), true
			}
		}
		if !set {
			return noneText
		}
		return format(total)
	}
	return sum(func(c autoscalingv1alpha1.ContainerRecommendation) autoscalingv1alpha1.ResourceRequirements {
		return c.Current
	}) +
		" -> " +
		sum(func(c autoscalingv1alpha1.ContainerRecommendation) autoscalingv1alpha1.ResourceRequirements {
			return c.Recommended
		})
}

// change describes a total before and after the recommendations.
func change(requested, reclaimed float64, unit string) string {
	out := fmt.Sprintf("%s -> %s %s", number(requested), number(requested-reclaimed), unit)
	if requested > 0 {
		out += fmt.Sprintf(" (%+.0f%%)", -reclaimed/requested*100)
	}
	return out
}

func (r *Report) money(v float64) string { return moneyIn(v, r.Pricing.Currency) }

func (r *Report) symbol(amount string) string { return symbolIn(amount, r.Pricing.Currency) }

func moneyIn(v float64, currency string) string {
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	amount := number(v)
	if amount == "0" {
		sign = ""
	}
	return sign + symbolIn(amount, currency)
}

// symbolIn adds the currency, if known.
func symbolIn(amount, currency string) string {
	switch currency {
	case "":
		return amount
	case "USD":
		return "$" + amount
	default:
		return amount + " " + currency
	}
}

// number formats v with thousands separators, and with decimals only when it
// is small.
func number(v float64) string {
	if math.Abs(v) < 100 {
		s := strconv.FormatFloat(v, 'f', 2, 64)
		s = strings.TrimSuffix(s, ".00")
		if s == "-0" {
			return "0"
		}
		return s
	}
	digits := strconv.FormatFloat(math.Abs(v), 'f', 0, 64)
	var groups []string
	for len(digits) > 3 {
		groups = append(groups, digits[len(digits)-3:])
		digits = digits[:len(digits)-3]
	}
	groups = append(groups, digits)
	slices.Reverse(groups)
	out := strings.Join(groups, ",")
	if v < 0 {
		out = "-" + out
	}
	return out
}

func count(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// plain removes control characters, which could change the terminal; names
// and error messages come from the cluster and the metrics backend.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t' || r == '\r':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, s)
}

var markdownEscaper = strings.NewReplacer(`\`, `\\`, "|", `\|`, "<", "&lt;", ">", "&gt;", "`", "\\`", "*", `\*`, "_", `\_`, "[", `\[`, "]", `\]`)

// escape makes s safe inside a Markdown table cell.
func escape(s string) string { return markdownEscaper.Replace(plain(s)) }
