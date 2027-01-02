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

package writer

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	// notAvailable is the placeholder for unavailable values.
	notAvailable = "N/A"

	// resourcesKey is the YAML key holding container resource settings.
	resourcesKey = "resources"

	nameKey           = "name"
	containersKey     = "containers"
	initContainersKey = "initContainers"
)

// ResourceUpdate contains the updated resource values for a container.
type ResourceUpdate struct {
	ContainerName string
	// Init is true for an init container, including a native sidecar. Without
	// it, a container is only looked for among the others.
	Init     bool
	Requests *ResourceValues
	Limits   *ResourceValues
	// Unreadable says why values that a file has aren't among these, by field such as limits.cpu.
	Unreadable map[string]error `json:"-"`
}

// ResourceValues holds CPU and Memory values.
type ResourceValues struct {
	CPU    *resource.Quantity
	Memory *resource.Quantity
}

// RawWriter updates raw Kubernetes manifest YAML files.
type RawWriter struct{}

// NewRawWriter creates a new RawWriter.
func NewRawWriter() *RawWriter {
	return &RawWriter{}
}

// ManifestTarget selects the workload document to edit in a (multi-document) manifest.
// Empty fields match any value.
type ManifestTarget struct {
	Kind string
	Name string
	// Definition says where the resource has the values of its containers; nil
	// for a workload with a pod template in spec.template. The other fields are
	// only used with a definition.
	Definition *targetkind.Definition
	// Namespace is compared with documents that name one.
	Namespace string
	// Component is the part of the resource to change, for kinds that run
	// several.
	Component string
}

// UpdateManifest updates the resource requests/limits in a Kubernetes manifest.
// If the file contains several documents, the first one with pod template containers is edited.
func (w *RawWriter) UpdateManifest(content []byte, updates []ResourceUpdate) ([]byte, error) {
	return w.UpdateManifestFor(content, ManifestTarget{}, updates)
}

// UpdateManifestFor updates the resource requests/limits of the workload matching target.
// Only the changed scalar values are rewritten; comments and formatting are preserved.
func (w *RawWriter) UpdateManifestFor(content []byte, target ManifestTarget, updates []ResourceUpdate) ([]byte, error) {
	res, err := w.Update(content, target, updates, RawOptions{})
	if err != nil {
		return nil, err
	}
	return res.Content, nil
}

// findTargetPodSpec returns the pod spec of the document matching target.
func findTargetPodSpec(f *yamlFile, target ManifestTarget) (*yaml.Node, error) {
	var firstErr error
	matched := false
	for i := range f.docs {
		doc, err := f.rootMapping(i)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !documentMatches(doc, target) {
			continue
		}
		matched = true
		spec, err := findPodSpec(f.docs[i])
		if err == nil {
			return spec, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if !matched && (target.Kind != "" || target.Name != "") {
		return nil, fmt.Errorf("%s %q not found in manifest", target.Kind, target.Name)
	}
	return nil, firstErr
}

func documentMatches(doc *yaml.Node, target ManifestTarget) bool {
	if target.Kind != "" {
		if kind := findKey(doc, "kind"); kind == nil || kind.Value != target.Kind {
			return false
		}
	}
	if target.Name != "" {
		metadata := findKey(doc, "metadata")
		if metadata == nil {
			return false
		}
		if name := findKey(metadata, "name"); name == nil || name.Value != target.Name {
			return false
		}
	}
	return true
}

// findPodSpec navigates the YAML tree to find the pod spec, which has a list of
// containers.
func findPodSpec(root *yaml.Node) (*yaml.Node, error) {
	// Root should be a document node containing a mapping
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return nil, fmt.Errorf("expected document node")
	}

	doc := root.Content[0]
	if doc.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected mapping node at document root")
	}

	// Navigate: spec -> template -> spec -> containers
	spec := findKey(doc, "spec")
	if spec == nil {
		return nil, fmt.Errorf("spec not found")
	}

	template := findKey(spec, "template")
	if template == nil {
		return nil, fmt.Errorf("spec.template not found")
	}

	templateSpec := findKey(template, "spec")
	if templateSpec == nil {
		return nil, fmt.Errorf("spec.template.spec not found")
	}

	containers := findKey(templateSpec, containersKey)
	if containers == nil {
		return nil, fmt.Errorf("spec.template.spec.containers not found")
	}

	if containers.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("containers is not a sequence")
	}

	return templateSpec, nil
}

// findPodContainer returns the container of an update in a pod spec, or nil.
func findPodContainer(spec *yaml.Node, update ResourceUpdate) *yaml.Node {
	list := findKey(spec, containersKey)
	if update.Init {
		list = findKey(spec, initContainersKey)
	}
	if list == nil || list.Kind != yaml.SequenceNode {
		return nil
	}
	for _, c := range list.Content {
		if n := findKey(c, "name"); n != nil && n.Value == update.ContainerName {
			return c
		}
	}
	return nil
}

// findKey finds a key in a mapping node and returns its value node.
func findKey(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}

	for i := 0; i < len(mapping.Content)-1; i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}

	return nil
}

// findKeyIndex finds a key in a mapping node and returns its index.
func findKeyIndex(mapping *yaml.Node, key string) int {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return -1
	}

	for i := 0; i < len(mapping.Content)-1; i += 2 {
		if mapping.Content[i].Value == key {
			return i
		}
	}

	return -1
}

// updatePodContainer updates the resources of a single container or init
// container of a pod spec.
func updatePodContainer(f *yamlFile, spec *yaml.Node, update ResourceUpdate) error {
	container := findPodContainer(spec, update)
	if container == nil {
		return fmt.Errorf("container %s not found", update.ContainerName)
	}
	resources, err := f.ensureMapping(container, resourcesKey)
	if err != nil {
		return err
	}
	return updateResources(f, resources, update)
}

// updateResources writes the requests and limits of update into a resources mapping.
func updateResources(f *yamlFile, resources *yaml.Node, update ResourceUpdate) error {
	if update.Requests != nil {
		if err := updateResourceSection(f, resources, "requests", update.Requests); err != nil {
			return err
		}
	}
	if update.Limits != nil {
		if err := updateResourceSection(f, resources, "limits", update.Limits); err != nil {
			return err
		}
	}
	return nil
}

// updateResourceSection updates the requests or limits section.
func updateResourceSection(f *yamlFile, resources *yaml.Node, sectionName string, values *ResourceValues) error {
	if values.CPU == nil && values.Memory == nil {
		return nil
	}
	section, err := f.ensureMapping(resources, sectionName)
	if err != nil {
		return err
	}
	if values.CPU != nil {
		f.setScalar(section, "cpu", values.CPU.String())
	}
	if values.Memory != nil {
		f.setScalar(section, "memory", values.Memory.String())
	}
	return nil
}

// PRDescriptionOptions holds options for generating PR descriptions.
type PRDescriptionOptions struct {
	// Provider is the Git provider type; empty means GitHub. It decides whether
	// the texts say pull request or merge request.
	Provider string
	// AnalysisWindow is the time window used for analysis.
	AnalysisWindow string
	// Confidence is the confidence in the recommendation, followed by what
	// lowered it; empty when unknown.
	Confidence []string
	// Intent is the optimization intent (Eco, Balanced, Critical).
	Intent string
	// TargetName is the name of the target workload.
	TargetName string
	// TargetKind is the kind of the target workload.
	TargetKind string
	// TargetGroup is the API group of a kind with a definition.
	TargetGroup string
	// Component is the part of the workload the changes are for, if any.
	Component string
	// Cluster is TargetName.Cluster.
	Cluster string
	// Namespace is the workload namespace.
	Namespace string
	// CurrentResources and CurrentLimits map container names to their current
	// requests and limits. A nil value in an entry means that it is not set; a
	// container without an entry has unknown values.
	CurrentResources map[string]*ResourceValues
	CurrentLimits    map[string]*ResourceValues
	// Metrics contains the observed metrics.
	Metrics map[string]*MetricsInfo
	// Policy describes the recommendation policy that was applied; empty
	// keeps the generic calculation note.
	Policy []string
	// Notes holds per container the guards that changed a value and the
	// warnings to act on.
	Notes map[string][]string
	// Skipped holds, by container, why its recommendation is not written.
	Skipped map[string]string
	// Undetected holds the containers of the pull request that have a cpu limit
	// and whose throttling is unknown.
	Undetected []string
	// Untried says why no pod could try the values, when the agent should have let one.
	Untried string
	// GitOps has the reasons why a merge may not reach the workload.
	GitOps []string
}

// MetricsInfo holds metrics information for a container.
type MetricsInfo struct {
	P95CPU    string
	P99CPU    string
	P95Memory string
	P99Memory string
	// Runs is true when all values are the highest usage of the last runs.
	Runs bool
}

const targetPrefix = "- **Target:** "

// TargetName is what identifies the workload in a PR description.
type TargetName struct {
	// Group is empty for a Deployment, StatefulSet or DaemonSet, whose text must
	// stay as in the pull requests of earlier versions.
	Group                            string
	Kind, Name, Namespace, Component string
	// Cluster is empty when a pull request doesn't say in which cluster it is.
	Cluster string
}

// TargetText is how a PR description names the workload.
func TargetText(t TargetName) string {
	kind := t.Kind
	if t.Group != "" {
		kind += "." + t.Group
	}
	text := fmt.Sprintf("`%s/%s` in namespace `%s`", kind, t.Name, t.Namespace)
	if t.Component != "" {
		text += fmt.Sprintf(", component `%s`", t.Component)
	}
	if t.Cluster != "" {
		text += fmt.Sprintf(", cluster `%s`", t.Cluster)
	}
	return text
}

// TargetLine returns the line of a description that names the target.
func TargetLine(t TargetName) string {
	return targetPrefix + TargetText(t)
}

// DescribedTarget returns the TargetText in a PR description, or "" when it has
// none.
func DescribedTarget(body string) string {
	for line := range strings.Lines(body) {
		if text, ok := strings.CutPrefix(strings.TrimSpace(line), targetPrefix); ok {
			return text
		}
	}
	return ""
}

// SameTarget tells whether described, a DescribedTarget, can be t. One without a
// cluster is from before pull requests named it.
func SameTarget(described string, t TargetName) bool {
	if described == "" || described == TargetText(t) {
		return true
	}
	t.Cluster = ""
	return described == TargetText(t)
}

// GeneratePRDescription generates a PR description for the changes.
func GeneratePRDescription(updates []ResourceUpdate, analysisWindow string) string {
	return GeneratePRDescriptionDetailed(updates, PRDescriptionOptions{
		AnalysisWindow: analysisWindow,
	})
}

// GeneratePRDescriptionDetailed generates a detailed PR description with metrics reasoning.
func GeneratePRDescriptionDetailed(updates []ResourceUpdate, opts PRDescriptionOptions) string {
	var buf bytes.Buffer
	wording := provider.WordingFor(opts.Provider)

	buf.WriteString("## 🎯 Sartor Resource Recommendations\n\n")

	// Summary section
	buf.WriteString("### Summary\n\n")
	if opts.TargetName != "" {
		buf.WriteString(targetPrefix + TargetText(TargetName{opts.TargetGroup, opts.TargetKind, opts.TargetName, opts.Namespace, opts.Component, opts.Cluster}) + "\n")
	}
	fmt.Fprintf(&buf, "- **Analysis window:** %s\n", opts.AnalysisWindow)
	if len(opts.Confidence) > 0 {
		fmt.Fprintf(&buf, "- **Confidence:** %s\n", opts.Confidence[0])
		for _, reason := range opts.Confidence[1:] {
			fmt.Fprintf(&buf, "  - %s\n", reason)
		}
	}
	if opts.Intent != "" {
		fmt.Fprintf(&buf, "- **Optimization intent:** %s\n", opts.Intent)
	}
	fmt.Fprintf(&buf, "- **Containers modified:** %d\n\n", len(updates))

	if opts.Untried != "" {
		fmt.Fprintf(&buf, "> [!WARNING]\n> **No pod has tried these values.** The agent was to try them in a running pod first, but the resize wasn't possible: %s\n>\n> After a merge, new pods start with values that nothing has tested.\n\n", opts.Untried)
	}
	buf.WriteString(throttlingWarning(opts.Undetected, wording))

	writeSkipped(&buf, opts.Skipped)

	buf.WriteString(GitOpsWarnings(opts.GitOps))

	// Changes section
	buf.WriteString(changesHeading + "\n\n")

	for _, update := range updates {
		fmt.Fprintf(&buf, "#### Container: `%s`\n\n", update.ContainerName)

		// Get metrics if available
		var metrics *MetricsInfo
		if opts.Metrics != nil {
			metrics = opts.Metrics[update.ContainerName]
		}

		// Write resource tables
		writeResourceTable(&buf, "Requests", update.Requests, opts.CurrentResources[update.ContainerName])
		writeResourceTable(&buf, "Limits", update.Limits, opts.CurrentLimits[update.ContainerName])

		writeNotes(&buf, opts.Notes[update.ContainerName])

		// Metrics explanation
		writeMetricsAnalysis(&buf, metrics, opts.Policy)
	}

	// Intent explanation
	writeIntentProfile(&buf, opts.Intent, wording.Short)

	// How to reject
	buf.WriteString("### Actions\n\n")
	buf.WriteString("- **Approve & Merge:** The changes will be applied on next GitOps sync\n")
	fmt.Fprintf(&buf, "- **Close with `sartor-ignore` label:** Sartor will stop opening %ss for this workload, but keep analyzing it\n", wording.Short)
	fmt.Fprintf(&buf, "- **Close without label:** Sartor will create a new %s on next analysis\n\n", wording.Short)

	buf.WriteString("---\n")
	buf.WriteString("*Generated by [Sartor](https://sartorproj.io) - The Kubernetes Resource Tailor*\n")

	return buf.String()
}

// GitOpsWarnings tells those who review a change why a merge may not reach the workload.
func GitOpsWarnings(warnings []string) string {
	if len(warnings) == 0 {
		return ""
	}
	var buf strings.Builder
	buf.WriteString("> [!WARNING]\n> **A merge may not change the workload:**\n")
	for _, w := range warnings {
		fmt.Fprintf(&buf, "> - %s\n", w)
	}
	buf.WriteString("\n")
	return buf.String()
}

// calculateChangePercent calculates the percentage change between two quantities.
func calculateChangePercent(current, recommended *resource.Quantity) string {
	if current == nil || recommended == nil {
		return ""
	}

	currentVal := current.AsApproximateFloat64()
	recommendedVal := recommended.AsApproximateFloat64()

	if currentVal == 0 {
		return notAvailable
	}

	change := ((recommendedVal - currentVal) / currentVal) * 100

	if change > 0 {
		return fmt.Sprintf("+%.1f%%", change)
	}
	return fmt.Sprintf("%.1f%%", change)
}

// writeResourceTable writes a resource table (Requests or Limits) to the
// buffer; current is nil when the current values are unknown.
func writeResourceTable(buf *bytes.Buffer, label string, update *ResourceValues, current *ResourceValues) {
	if update == nil || (update.CPU == nil && update.Memory == nil) {
		return
	}

	known := current != nil
	fmt.Fprintf(buf, "**%s:**\n\n", label)
	buf.WriteString("| Resource | Current | Recommended | Change |\n")
	buf.WriteString("|----------|---------|-------------|--------|\n")

	row := func(name string, updated, current *resource.Quantity) {
		if updated == nil {
			return
		}
		was, change := notAvailable, ""
		switch {
		case current != nil:
			was, change = current.String(), calculateChangePercent(current, updated)
		case known:
			was, change = "not set", "new"
		}
		fmt.Fprintf(buf, "| %s | %s | %s | %s |\n", name, was, updated.String(), change)
	}
	if current == nil {
		current = &ResourceValues{}
	}
	row("CPU", update.CPU, current.CPU)
	row("Memory", update.Memory, current.Memory)
	buf.WriteString("\n")
}

// writeNotes lists the guards and warnings of a container.
func writeSkipped(buf *bytes.Buffer, skipped map[string]string) {
	if len(skipped) == 0 {
		return
	}
	buf.WriteString("**Not changed:**\n\n")
	for _, name := range slices.Sorted(maps.Keys(skipped)) {
		fmt.Fprintf(buf, "- `%s`: %s\n", name, skipped[name])
	}
	buf.WriteString("\n")
}

func writeNotes(buf *bytes.Buffer, notes []string) {
	if len(notes) == 0 {
		return
	}
	buf.WriteString("**Guards and warnings:**\n\n")
	for _, n := range notes {
		fmt.Fprintf(buf, "- %s\n", n)
	}
	buf.WriteString("\n")
}

// writeMetricsAnalysis writes the metrics analysis section to the buffer.
func writeMetricsAnalysis(buf *bytes.Buffer, metrics *MetricsInfo, policy []string) {
	if metrics == nil {
		return
	}

	rows := [][2]string{
		{"P95 CPU", metrics.P95CPU}, {"P99 CPU", metrics.P99CPU},
		{"P95 Memory", metrics.P95Memory}, {"P99 Memory", metrics.P99Memory},
	}
	observed, requests, limits := "during analysis window", "P95 usage + buffer", "P99 usage + buffer"
	if metrics.Runs {
		rows = [][2]string{{"Highest CPU", metrics.P99CPU}, {"Highest Memory", metrics.P99Memory}}
		observed, requests, limits = "in the last runs", "highest usage + buffer", "highest usage + buffer"
	}
	buf.WriteString("<details>\n<summary>📊 Metrics Analysis</summary>\n\n")
	fmt.Fprintf(buf, "Observed usage %s:\n\n", observed)
	buf.WriteString("| Metric | Value |\n")
	buf.WriteString("|--------|-------|\n")
	for _, r := range rows {
		if r[1] != "" {
			fmt.Fprintf(buf, "| %s | %s |\n", r[0], r[1])
		}
	}
	buf.WriteString("\n")

	buf.WriteString("**Calculation method:**\n")
	if len(policy) == 0 {
		fmt.Fprintf(buf, "- Requests are based on %s (varies by intent)\n", requests)
		fmt.Fprintf(buf, "- Limits are based on %s (varies by intent)\n\n", limits)
	} else {
		fmt.Fprintf(buf, "- Requests are based on the strategy (%s by default)\n", requests)
		for _, l := range policy {
			fmt.Fprintf(buf, "- %s\n", l)
		}
		buf.WriteString("\n")
	}
	buf.WriteString("</details>\n\n")
}

// writeIntentProfile writes the intent profile explanation to the buffer.
func writeIntentProfile(buf *bytes.Buffer, intent, pr string) {
	if intent == "" {
		return
	}

	buf.WriteString("### Intent Profile\n\n")
	switch intent {
	case "Eco":
		buf.WriteString("**Eco** - Aggressive optimization for cost savings\n")
		buf.WriteString("- Requests: P95 + 10% buffer\n")
		buf.WriteString("- Limits: P99 + 20% buffer\n")
		buf.WriteString("- Max change per " + pr + ": Unlimited\n\n")
	case "Balanced":
		buf.WriteString("**Balanced** - Balance between savings and headroom\n")
		buf.WriteString("- Requests: P95 + 20% buffer\n")
		buf.WriteString("- Limits: P99 + 30% buffer\n")
		buf.WriteString("- Max change per " + pr + ": 50%\n\n")
	case "Critical":
		buf.WriteString("**Critical** - Conservative with extra headroom\n")
		buf.WriteString("- Requests: P95 + 40% buffer\n")
		buf.WriteString("- Limits: P99 + 50% buffer\n")
		buf.WriteString("- Max change per " + pr + ": 30%\n\n")
	}
}
