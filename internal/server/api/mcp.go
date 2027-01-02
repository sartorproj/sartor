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

package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/forecast"
	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/pricing"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	mcpServerName = "sartor"

	// mcpWriteTimeout replaces the server's WriteTimeout for MCP responses. It
	// must exceed the slowest tool call (mcpMetricsTimeout).
	mcpWriteTimeout   = 60 * time.Second
	mcpReadTimeout    = 10 * time.Second
	mcpMetricsTimeout = 30 * time.Second
)

// includePodCount is the value of include that adds the number of pods.
const includePodCount = "podCount"

// Tool names of the MCP server.
const (
	toolListTailorings     = "list_tailorings"
	toolGetTailoring       = "get_tailoring"
	toolGetWorkloadMetrics = "get_workload_metrics"
	toolGetSavingsSummary  = "get_savings_summary"
	toolGetGPUReport       = "get_gpu_report"
	toolGetConsolidation   = "get_consolidation_blockers"
	toolListAlerts         = "list_alerts"
	toolGetAlert           = "get_alert"
	toolListClusterChanges = "list_cluster_changes"
)

const mcpInstructions = `Sartor right-sizes the CPU and memory requests and limits of Kubernetes workloads.
A Tailoring targets one workload (Deployment, StatefulSet or DaemonSet); its last analysis records the
current and recommended requests/limits of each container and how they were calculated.
Start with list_tailorings or list_recommendations (filter by cluster, namespace, workload or label selector),
use get_tailoring for the full status and explanation of one Tailoring, get_workload_metrics for the measured
usage of a container, and get_savings_summary for the cluster-wide request changes. get_gpu_report tells how GPUs are used, and
get_consolidation_blockers what keeps Karpenter or the Cluster Autoscaler from removing nodes. When something is wrong, use list_alerts and get_alert for
what probably caused an alert, and list_cluster_changes for what changed in a cluster.`

const mcpReadOnlyInstructions = `
All tools are read-only.`

const mcpWriteInstructions = `
apply_recommendations writes recommendations to Git as pull requests. Always call it first with dryRun=true
(the default), show the plan to the user, and only call it with dryRun=false and confirm=true once the user
has approved that exact plan.`

// MCPHandler returns the handler of the MCP server, served with the stateless
// Streamable HTTP transport so that any replica can answer any request.
// version is reported to clients on initialize. The server is read-only
// unless writes is set, which adds apply_recommendations for callers that
// auth.Middleware found to have the role operator.
func (h *Handler) MCPHandler(version string, writes *service.ApplyOptions) http.Handler {
	reader := h.newMCPServer(version, nil)
	writer := reader
	if writes != nil {
		writer = h.newMCPServer(version, writes)
	}
	reader.AddReceivingMiddleware(h.recordRefused(writes != nil))
	reader.AddReceivingMiddleware(nameClient)
	if writer != reader {
		writer.AddReceivingMiddleware(nameClient)
	}
	streamable := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		if c := auth.CallerOf(r.Context()); c.Authenticated && (c.Scope(access.Write).All() || h.fleet != nil && !c.Scope(access.Write).Nowhere()) {
			return writer
		}
		return reader
	},
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	timeout := mcpWriteTimeout
	if writes != nil {
		timeout = max(timeout, mcpApplyTimeout+mcpWriteTimeout)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout))
		streamable.ServeHTTP(w, r)
	})
}

const maxClientName = 200

// nameClient adds to the actor what the client calls itself. Only new clients say that
// with each request, and all others at least have a user agent.
func nameClient(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, r mcp.Request) (mcp.Result, error) {
		by := actor.From(ctx)
		if named, ok := r.(interface{ ClientInfo() *mcp.Implementation }); ok {
			if info := named.ClientInfo(); info != nil {
				by.Client = strings.TrimSpace(info.Name + " " + info.Version)
			}
		}
		if extra := r.GetExtra(); by.Client == "" && extra != nil {
			by.Client = extra.Header.Get("User-Agent")
		}
		by.Client = strings.ToValidUTF8(by.Client[:min(len(by.Client), maxClientName)], "")
		return next(actor.Into(ctx, by), method, r)
	}
}

// recordRefused records calls of the tool that writes by those who don't have it, if others
// do.
func (h *Handler) recordRefused(writes bool) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, r mcp.Request) (mcp.Result, error) {
			if call, ok := r.(*mcp.CallToolRequest); ok && writes && call.Params.Name == toolApplyRecommendations && auth.CallerOf(ctx).Authenticated {
				h.audit.Refused(ctx, toolApplyRecommendations)
			}
			return next(ctx, method, r)
		}
	}
}

func (h *Handler) newMCPServer(version string, writes *service.ApplyOptions) *mcp.Server {
	instructions := mcpInstructions + mcpReadOnlyInstructions
	if writes != nil {
		instructions = mcpInstructions + mcpWriteInstructions
	}
	server := mcp.NewServer(&mcp.Implementation{Name: mcpServerName, Title: "Sartor", Version: version},
		&mcp.ServerOptions{Instructions: instructions})

	addTool(server, &mcp.Tool{
		Name:  toolListTailorings,
		Title: "List Tailorings",
		Description: "List the Tailorings (one per right-sized workload), optionally in one namespace. " +
			"Each entry has the Tailoring name and namespace, the target workload (kind, name, namespace, cluster), " +
			"its state (mode active/paused, Ready and Analyzed conditions, pull request state) and, per container, " +
			"the current and the recommended CPU/memory requests and limits of the last analysis. " +
			"Use get_tailoring for the full status and the explanation of one Tailoring.",
		InputSchema: mustInputSchema[listTailoringsInput](h.withoutCluster),
		Annotations: readOnlyAnnotations("List Tailorings"),
	}, h.mcpListTailorings)

	addTool(server, &mcp.Tool{
		Name:  toolGetTailoring,
		Title: "Get Tailoring",
		Description: "Get one Tailoring by namespace and name: its spec, its full status (conditions, detected " +
			"autoscalers, scaling summary, last analysis with the current and recommended values per container, " +
			"pull request state) and the step-by-step explanation of how each recommended value was calculated, " +
			"plus autoscalingFit, advice on which autoscaler (HPA or VPA) suits each resource, and scalingForecast, " +
			"whether the cpu load of a workload that KEDA scales can be forecast (only when that is turned on). " +
			"status.lastAnalysis.explanation is returned in explanation instead of in status, and " +
			"status.recommendationHistory is left out.",
		InputSchema: mustInputSchema[getTailoringInput](h.withoutCluster),
		Annotations: readOnlyAnnotations("Get Tailoring"),
	}, h.mcpGetTailoring)

	addTool(server, &mcp.Tool{
		Name:  toolGetWorkloadMetrics,
		Title: "Get workload usage metrics",
		Description: "Query the metrics source for the measured CPU (cores) or memory (MiB) usage of one container of a " +
			"workload over a time window, aggregated across all pods of the workload at each of about 200 steps: " +
			"max (busiest pod, the default), avg or sum. include [\"podCount\"] adds the number of pods with " +
			"samples at each step. Points with gap: true have no value because no pod had samples for more than 15 " +
			"minutes (or one step, when that is longer), or, for CronJobs, Jobs and other kinds with runs, because no " +
			"run was going on. This is live usage, not a recommendation; use get_tailoring for recommendations.",
		InputSchema: mustInputSchema[workloadMetricsInput](func(s *jsonschema.Schema) {
			if h.fleet != nil {
				s.Properties[paramCluster].Description = "Cluster of the workload. Omit it for the cluster this server runs in."
			}
			s.Properties["resource"].Enum = []any{metrics.ResourceTypeCPU, metrics.ResourceTypeMemory}
			s.Properties["aggregation"].Enum = []any{
				metrics.AggregationMax, metrics.AggregationAvg, metrics.AggregationSum,
			}
			s.Properties["include"].Items.Enum = []any{includePodCount}
		}),
		Annotations: readOnlyAnnotations("Get workload usage metrics"),
	}, h.mcpGetWorkloadMetrics)

	addTool(server, &mcp.Tool{
		Name:  toolGetSavingsSummary,
		Title: "Get savings summary",
		Description: "Summarize the request changes recommended by the last analysis of every Tailoring, " +
			"multiplied by the replica count: reclaimable, increased and net CPU cores and memory GiB, in total, " +
			"per cluster and per workload namespace, plus how many Tailorings were included or skipped and why. " +
			"Optional hourly prices add cost figures; the Atelier's spec.pricing is the default.",
		InputSchema: mustInputSchema[savingsSummaryInput](nil),
		Annotations: readOnlyAnnotations("Get savings summary"),
	}, h.mcpGetSavingsSummary)

	addTool(server, &mcp.Tool{
		Name:  toolListRecommendations,
		Title: "List recommendations",
		Description: "List the recommendations of the last analysis per workload, filtered by cluster, namespace, " +
			"workload and labelSelector (all optional). " + filterHelp + " Each entry has the cluster, the Tailoring, " +
			"the target workload, the current and recommended requests/limits per container, the estimated saving " +
			"((current - recommended requests) x replicas, in cores and GiB), a short reason from the explanation, " +
			"the applied recommendation policy (memory and cpu limit policy, memory request percentile, runtime memory " +
			"cap guard, and where it was configured), the namespace's LimitRange constraints, per container the guards " +
			"(peak-pod memory, observed peak, runtime memory cap, autoscaler, LimitRange, node size) with whether each " +
			"changed a value, and warnings to act on, " +
			"and whether the recommendation can be applied, with the reason when it cannot (noRecommendation, paused, " +
			"ignored, targetNotFound, podsDisagree, signalsUnavailable, targetChanged, targetUnknown, otherTargetPullRequest, ownerTargeted, " +
			"targetImmutable, resourcesOverridden, recommendOnly" + h.fleetReasons() + "). Results are sorted by cluster, namespace and workload and paginated: " +
			"at most limit entries (default 50, at most 200) from offset; nextOffset is set when more remain.",
		InputSchema: mustInputSchema[listRecommendationsInput](nil),
		Annotations: readOnlyAnnotations("List recommendations"),
	}, h.mcpListRecommendations(writes != nil))

	h.addGPUReportTool(server)
	h.addConsolidationTool(server)
	h.addAlertTools(server)

	if writes != nil {
		addTool(server, &mcp.Tool{
			Name:  toolApplyRecommendations,
			Title: "Apply recommendations",
			Description: "Write the recommendations of the workloads matching the filters to Git, through the same " +
				"write-back as the controller: one pull request (merge request on GitLab) per Tailoring on its own branch, an open one " +
				"is updated instead of duplicated, and values are bounded by the safety rails and " +
				"maxChangePercent; the written values satisfy the namespace's LimitRange and keep each memory limit at " +
				"or above its runtime memory cap floor (notes lists what that and a default maxChangePercent changed). " + filterHelp + " At least one filter that can exclude workloads is required, unless " +
				"namespace is exactly \"*\", which applies in every namespace. " +
				"A policy can require that somebody approves a change first, or let the agent of the cluster apply changes without Git " +
				"(applyWith is agent), which always needs an approval when somebody asks for it. Then the workload is skipped with the reason waitingForApproval: " +
				"a request for the change was made, which only a person who is signed in to the web UI can approve. " +
				"By default (dryRun=true), or without confirm=true, it returns the plan (each workload and every value " +
				"from -> to) and changes nothing. With dryRun=false and confirm=true it writes and returns per workload " +
				"applied (with the pull request and commit), skipped (with the reason) or failed (with the error). " +
				"Paused and ignored Tailorings, Tailorings without a recommendation and unchanged values are skipped. " +
				"Matching workloads are handled in order; one call stops after 20 workloads that change and returns " +
				"nextOffset: call again with the same arguments and offset=nextOffset for the next ones.",
			InputSchema: mustInputSchema[applyRecommendationsInput](nil),
			Annotations: writeAnnotations("Apply recommendations"),
		}, h.mcpApplyRecommendations(writes))
	}

	return server
}

// addTool adds a tool that only those can use who may, as access.Tools has it. The handler
// decides about each workload.
func addTool[In any](server *mcp.Server, tool *mcp.Tool, handler mcp.ToolHandlerFor[In, any]) {
	needed, known := access.Tools[tool.Name]
	if !known {
		panic("access.Tools doesn't have the tool " + tool.Name)
	}
	mcp.AddTool(server, tool, func(ctx context.Context, r *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		switch can := auth.CallerOf(ctx).Scope(needed.Action); {
		case can.Nowhere():
			return nil, nil, errors.New("this needs the role " + string(access.For(needed.Action)))
		case needed.Reach == access.WholeCluster && needed.Within(can).Nowhere():
			return nil, nil, errors.New("this needs an API key for whole clusters")
		case needed.Within(can).Nowhere():
			return nil, nil, errors.New("this needs rights for all clusters")
		}
		return handler(ctx, r, in)
	})
}

func readOnlyAnnotations(title string) *mcp.ToolAnnotations {
	notDestructive := false
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: &notDestructive}
}

func writeAnnotations(title string) *mcp.ToolAnnotations {
	destructive, openWorld := true, true
	return &mcp.ToolAnnotations{Title: title, DestructiveHint: &destructive, OpenWorldHint: &openWorld}
}

// mustInputSchema infers the input schema of T and lets adjust refine it.
func mustInputSchema[T any](adjust func(*jsonschema.Schema)) *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	if adjust != nil {
		adjust(s)
	}
	return s
}

// Names shared by tool arguments and REST query parameters.
const (
	paramNamespace = "namespace"
	paramName      = "name"
	paramCluster   = "cluster"
	paramWorkload  = "workload"
)

// maxMCPStringArg bounds string arguments before they are validated, so that
// error messages, which quote the value, stay short.
const maxMCPStringArg = validation.DNS1123SubdomainMaxLength

func checkLengths(args map[string]string) error {
	for name, value := range args {
		if len(value) > maxMCPStringArg {
			return fmt.Errorf("%s is longer than %d characters", name, maxMCPStringArg)
		}
	}
	return nil
}

func validateNamespace(namespace string) error {
	if err := checkLengths(map[string]string{paramNamespace: namespace}); err != nil {
		return err
	}
	if errs := validation.IsDNS1123Label(namespace); len(errs) > 0 {
		return fmt.Errorf("invalid namespace %q: %s", namespace, strings.Join(errs, "; "))
	}
	return nil
}

type listTailoringsInput struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"Only list the Tailorings in this namespace. Omit to list all namespaces."`
	Cluster   string `json:"cluster,omitempty" jsonschema:"Only list the Tailorings whose workload is in this cluster. Omit to list all clusters."`
}

// MCPTailoringItem is one entry of the list_tailorings result.
type MCPTailoringItem struct {
	service.TailoringSummary
	TargetNamespace string `json:"targetNamespace"`
	TargetCluster   string `json:"targetCluster,omitempty"`
	// Cluster is where the Tailoring is, for servers that know several clusters.
	Cluster string `json:"cluster,omitempty"`
	// Mode is "paused" when spec.paused is set, "active" otherwise.
	Mode          string `json:"mode"`
	WriteBackType string `json:"writeBackType,omitempty"`
	// Replicas is the replica count seen by the last analysis.
	Replicas *int32 `json:"replicas,omitempty"`
	// PodSecondsPerDay is set instead for pods that run to completion.
	PodSecondsPerDay *int64                       `json:"podSecondsPerDay,omitempty"`
	Containers       []service.ContainerResources `json:"containers"`
}

// MCPTailoringList is the list_tailorings result.
type MCPTailoringList struct {
	Count      int                `json:"count"`
	Tailorings []MCPTailoringItem `json:"tailorings"`
}

func (h *Handler) mcpListTailorings(ctx context.Context, _ *mcp.CallToolRequest, in listTailoringsInput) (*mcp.CallToolResult, any, error) {
	if in.Namespace != "" {
		if err := validateNamespace(in.Namespace); err != nil {
			return nil, nil, err
		}
	}
	if err := checkLengths(map[string]string{paramCluster: in.Cluster}); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, mcpReadTimeout)
	defer cancel()
	items, err := h.serviceFor(access.Read).Tailorings(ctx, in.Namespace)
	if err != nil {
		return nil, nil, fmt.Errorf("listing Tailorings: %w", err)
	}
	if in.Cluster != "" {
		items = slices.DeleteFunc(items, func(t autoscalingv1alpha1.Tailoring) bool { return t.Spec.Target.Cluster != in.Cluster })
	}
	out := MCPTailoringList{Count: len(items), Tailorings: make([]MCPTailoringItem, 0, len(items))}
	for i := range items {
		t := &items[i]
		item := MCPTailoringItem{
			TailoringSummary: service.SummaryOf(t),
			TargetNamespace:  t.TargetNamespace(),
			TargetCluster:    t.Spec.Target.Cluster,
			Cluster:          store.ClusterOf(t),
			Mode:             "active",
			WriteBackType:    string(t.Spec.WriteBack.Type),
			Containers:       []service.ContainerResources{},
		}
		if t.Spec.Paused {
			item.Mode = "paused"
		}
		if a := t.Status.LastAnalysis; a != nil {
			item.Replicas, item.PodSecondsPerDay = a.Replicas, a.PodSecondsPerDay
			for _, c := range a.Containers {
				item.Containers = append(item.Containers, service.ContainerResources{
					Name: c.Name, Role: c.Role, Current: c.Current, Recommended: c.Recommended,
				})
			}
		}
		out.Tailorings = append(out.Tailorings, item)
	}
	return nil, out, nil
}

type getTailoringInput struct {
	Namespace string `json:"namespace" jsonschema:"Namespace of the Tailoring (not necessarily of the workload)."`
	Name      string `json:"name" jsonschema:"Name of the Tailoring, as returned by list_tailorings."`
	Cluster   string `json:"cluster,omitempty" jsonschema:"Cluster the Tailoring is in, as returned by list_tailorings. Only needed when several clusters have a Tailoring of this name."`
}

// MCPTailoringDetail is the get_tailoring result.
type MCPTailoringDetail struct {
	Cluster   string                              `json:"cluster,omitempty"`
	Name      string                              `json:"name"`
	Namespace string                              `json:"namespace"`
	Spec      autoscalingv1alpha1.TailoringSpec   `json:"spec"`
	Status    autoscalingv1alpha1.TailoringStatus `json:"status"`
	// Explanation is how each recommended value was calculated.
	Explanation    service.ExplanationResponse         `json:"explanation"`
	AutoscalingFit *autoscalingv1alpha1.AutoscalingFit `json:"autoscalingFit,omitempty"`
	// ScalingForecast is absent while the setting autoscaling.forecast is off.
	ScalingForecast *forecast.Report `json:"scalingForecast,omitempty"`
}

func (h *Handler) mcpGetTailoring(ctx context.Context, _ *mcp.CallToolRequest, in getTailoringInput) (*mcp.CallToolResult, any, error) {
	if in.Namespace == "" || in.Name == "" {
		return nil, nil, errors.New("namespace and name are required")
	}
	if err := validateNamespace(in.Namespace); err != nil {
		return nil, nil, err
	}
	if err := checkLengths(map[string]string{paramName: in.Name, paramCluster: in.Cluster}); err != nil {
		return nil, nil, err
	}
	if errs := validation.IsDNS1123Subdomain(in.Name); len(errs) > 0 {
		return nil, nil, fmt.Errorf("invalid name %q: %s", in.Name, strings.Join(errs, "; "))
	}
	ctx, cancel := context.WithTimeout(ctx, mcpReadTimeout)
	defer cancel()
	t, err := h.tailoring(ctx, in)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, fmt.Errorf("no Tailoring %s/%s found; use %s to see the existing Tailorings",
				in.Namespace, in.Name, toolListTailorings)
		}
		return nil, nil, fmt.Errorf("reading Tailoring %s/%s: %w", in.Namespace, in.Name, err)
	}
	explanation := service.ExplanationOf(t)
	status := *t.Status.DeepCopy()
	if status.LastAnalysis != nil {
		status.LastAnalysis.Explanation = nil
	}
	// Chart data: up to 35 points an assistant would only pay tokens for.
	status.RecommendationHistory = nil
	scalingForecast, err := h.scalingForecast(ctx, t)
	if err != nil {
		return nil, nil, err
	}
	return nil, MCPTailoringDetail{
		Cluster:        store.ClusterOf(t),
		Name:           t.Name,
		Namespace:      t.Namespace,
		Spec:           t.Spec,
		Status:         status,
		Explanation:    explanation,
		AutoscalingFit: explanation.AutoscalingFit, ScalingForecast: scalingForecast,
	}, nil
}

type workloadMetricsInput struct {
	Namespace   string   `json:"namespace" jsonschema:"Namespace of the workload."`
	Workload    string   `json:"workload" jsonschema:"Name of the workload, such as a Deployment, not of a pod."`
	Kind        string   `json:"kind,omitempty" jsonschema:"Kind of the workload: Deployment (default), StatefulSet, DaemonSet, or another kind that an analyzed Tailoring targets."`
	Component   string   `json:"component,omitempty" jsonschema:"Component of the workload, as in the target of the Tailoring. Only needed when several of its components have a container of this name."`
	Container   string   `json:"container" jsonschema:"Name of the container in the workload's pods."`
	Resource    string   `json:"resource" jsonschema:"cpu (in cores) or memory (in MiB)."`
	Window      string   `json:"window,omitempty" jsonschema:"How far back to query, as a Go duration such as 30m, 6h or 168h. Default 1h, at most 744h (31 days)."`
	Aggregation string   `json:"aggregation,omitempty" jsonschema:"How to combine the pods at each step: max (busiest pod, default), avg or sum."`
	Include     []string `json:"include,omitempty" jsonschema:"Extra series: podCount adds the number of pods with samples at each step."`
	Cluster     string   `json:"cluster,omitempty" jsonschema:"Cluster of the workload; required when the Atelier sets prometheus.clusterLabel or metricsSource.clickhouse.clusterAttribute, otherwise must be omitted."`
}

// MCPWorkloadMetrics is the get_workload_metrics result.
type MCPWorkloadMetrics struct {
	Namespace string `json:"namespace"`
	Workload  string `json:"workload"`
	Kind      string `json:"kind"`
	Container string `json:"container"`
	Cluster   string `json:"cluster,omitempty"`
	Window    string `json:"window"`
	service.UsageSeriesResponse
}

func (h *Handler) mcpGetWorkloadMetrics(ctx context.Context, _ *mcp.CallToolRequest, in workloadMetricsInput) (*mcp.CallToolResult, any, error) {
	if in.Namespace == "" || in.Workload == "" || in.Container == "" || in.Resource == "" {
		return nil, nil, errors.New("namespace, workload, container and resource are required")
	}
	if err := checkLengths(map[string]string{
		paramNamespace: in.Namespace, "workload": in.Workload, "container": in.Container,
		"window": in.Window, "cluster": in.Cluster, "kind": in.Kind, "component": in.Component,
	}); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, mcpMetricsTimeout)
	defer cancel()
	q, err := h.containerQuery(ctx, service.ContainerRequest{
		Namespace: in.Namespace, Kind: in.Kind, Name: in.Workload, Component: in.Component, Cluster: in.Cluster,
		ContainerName: in.Container, ResourceType: in.Resource, Window: in.Window,
	})
	if err != nil {
		return nil, nil, err
	}
	// The schema of the tool allows only valid values for these two.
	series, err := h.service.UsageSeries(ctx, q, service.UsageSeriesOptions{
		Aggregation: cmp.Or(in.Aggregation, metrics.AggregationMax), PodCount: slices.Contains(in.Include, includePodCount),
	})
	if err != nil {
		return nil, nil, noMetricsSource(err)
	}
	cluster := q.Workload.Cluster
	if h.fleet != nil {
		cluster = cmp.Or(in.Cluster, h.fleet.Cluster) // the metrics can have another name for it
	}
	return nil, MCPWorkloadMetrics{
		Namespace:           q.Namespace,
		Workload:            q.Workload.Name,
		Kind:                q.Workload.Kind,
		Container:           q.ContainerName,
		Cluster:             cluster,
		Window:              q.Window.String(),
		UsageSeriesResponse: series,
	}, nil
}

type savingsSummaryInput struct {
	CPUPricePerCoreHour *float64 `json:"cpuPricePerCoreHour,omitempty" jsonschema:"Optional price of one CPU core per hour, to add cost figures."`
	MemPricePerGiBHour  *float64 `json:"memPricePerGiBHour,omitempty" jsonschema:"Optional price of one GiB of memory per hour, to add cost figures."`
}

func (h *Handler) mcpGetSavingsSummary(ctx context.Context, _ *mcp.CallToolRequest, in savingsSummaryInput) (*mcp.CallToolResult, any, error) {
	prices := service.SavingsPricing{CPUPricePerCoreHour: in.CPUPricePerCoreHour, MemPricePerGiBHour: in.MemPricePerGiBHour}
	if err := cmp.Or(checkPrice("cpuPricePerCoreHour", in.CPUPricePerCoreHour), checkPrice("memPricePerGiBHour", in.MemPricePerGiBHour)); err != nil {
		return nil, nil, err
	}
	if prices.Priced() {
		prices.Source = pricing.SourceOverride
	}
	report, err := h.serviceFor(access.Read).Savings(ctx, prices)
	if err != nil {
		return nil, nil, fmt.Errorf("listing Tailorings: %w", err)
	}
	return nil, report, nil
}

// checkPrice refuses a price that isn't from 0 to pricing.MaxPrice. It can be nil.
func checkPrice(name string, price *float64) error {
	if price != nil && (*price < 0 || *price > pricing.MaxPrice) {
		return fmt.Errorf("invalid %s \"%g\": must be a non-negative number up to %g", name, *price, pricing.MaxPrice)
	}
	return nil
}
