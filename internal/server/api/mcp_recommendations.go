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
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
)

// Tool names of the recommendation tools.
const (
	toolListRecommendations  = "list_recommendations"
	toolApplyRecommendations = "apply_recommendations"
)

const (
	defaultRecommendationsLimit = 50
	maxRecommendationsLimit     = 200
	// allNamespaces is the namespace that lets apply_recommendations select
	// every workload, so that applying everything is always explicit.
	allNamespaces          = "*"
	maxLabelSelectorLength = 1024
	// mcpApplyTimeout bounds one apply_recommendations call. Workloads not
	// written when it expires are reported as failed.
	mcpApplyTimeout = 3 * time.Minute
)

const filterHelp = "Filters are combined with AND and match across all clusters known to this server: " +
	"cluster matches spec.target.cluster, namespace the target workload's namespace, workload the target " +
	"workload's name and labelSelector the labels of the Tailoring object (not of the workload). " +
	"cluster, namespace and workload accept glob patterns (*, ?, [a-z])."

// recommendationFilterInput holds the filter arguments shared by
// list_recommendations and apply_recommendations.
type recommendationFilterInput struct {
	Cluster       string `json:"cluster,omitempty" jsonschema:"Cluster name or glob pattern (*, ?, [a-z]) matched against spec.target.cluster. Omit for all clusters."`
	Namespace     string `json:"namespace,omitempty" jsonschema:"Namespace name or glob pattern (*, ?, [a-z]) of the target workload (spec.target.namespace, else the Tailoring's namespace). Omit for all namespaces."`
	Workload      string `json:"workload,omitempty" jsonschema:"Target workload name or glob pattern (*, ?, [a-z]), matched in every cluster."`
	LabelSelector string `json:"labelSelector,omitempty" jsonschema:"Kubernetes label selector, such as team=example or tier in (web,api), matched against the labels of the Tailoring objects, not of the workloads."`
}

type listRecommendationsInput struct {
	recommendationFilterInput
	Limit  int `json:"limit,omitempty" jsonschema:"Page size, 1 to 200. Default 50."`
	Offset int `json:"offset,omitempty" jsonschema:"Number of matching workloads to skip, from nextOffset of the previous page."`
}

type applyRecommendationsInput struct {
	recommendationFilterInput
	DryRun  *bool `json:"dryRun,omitempty" jsonschema:"Default true: return the plan and change nothing. Set false together with confirm=true to write."`
	Confirm bool  `json:"confirm,omitempty" jsonschema:"Must be true, together with dryRun=false, to write to Git."`
	Offset  int   `json:"offset,omitempty" jsonschema:"Number of matching workloads to skip, from nextOffset of the previous call."`
}

var (
	workloadPatternChars  = regexp.MustCompile(`^[a-z0-9.*?\[\]^-]+$`)
	namespacePatternChars = regexp.MustCompile(`^[a-z0-9*?\[\]^-]+$`)
)

func validatePattern(name, pattern string) error {
	if _, err := path.Match(pattern, ""); err != nil {
		return fmt.Errorf("invalid %s pattern %q: %v", name, pattern, err)
	}
	return nil
}

func parseRecommendationFilter(in recommendationFilterInput) (service.RecommendationFilter, error) {
	if err := checkLengths(map[string]string{paramCluster: in.Cluster, paramNamespace: in.Namespace, paramWorkload: in.Workload}); err != nil {
		return service.RecommendationFilter{}, err
	}
	if len(in.LabelSelector) > maxLabelSelectorLength {
		return service.RecommendationFilter{}, fmt.Errorf("labelSelector is longer than %d characters", maxLabelSelectorLength)
	}
	f := service.RecommendationFilter{Cluster: in.Cluster, Namespace: in.Namespace, Workload: in.Workload}
	if f.Cluster != "" {
		if strings.ContainsFunc(f.Cluster, func(r rune) bool { return !unicode.IsPrint(r) || unicode.IsSpace(r) }) {
			return service.RecommendationFilter{}, fmt.Errorf("invalid cluster %q: must not contain spaces or control characters", f.Cluster)
		}
		if err := validatePattern(paramCluster, f.Cluster); err != nil {
			return service.RecommendationFilter{}, err
		}
	}
	if f.Namespace != "" {
		if !namespacePatternChars.MatchString(f.Namespace) {
			return service.RecommendationFilter{}, fmt.Errorf("invalid namespace %q: must be a namespace name or a glob pattern of one", f.Namespace)
		}
		if err := validatePattern(paramNamespace, f.Namespace); err != nil {
			return service.RecommendationFilter{}, err
		}
	}
	if f.Workload != "" {
		if !workloadPatternChars.MatchString(f.Workload) {
			return service.RecommendationFilter{}, fmt.Errorf("invalid workload %q: must be a Kubernetes object name or a glob pattern of one", f.Workload)
		}
		if err := validatePattern(paramWorkload, f.Workload); err != nil {
			return service.RecommendationFilter{}, err
		}
	}
	if strings.TrimSpace(in.LabelSelector) != "" {
		sel, err := labels.Parse(in.LabelSelector)
		if err != nil {
			return service.RecommendationFilter{}, fmt.Errorf("invalid labelSelector: %v", err)
		}
		f.Selector = sel
	}
	return f, nil
}

func (h *Handler) mcpListRecommendations(applyEnabled bool) mcp.ToolHandlerFor[listRecommendationsInput, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in listRecommendationsInput) (*mcp.CallToolResult, any, error) {
		f, err := parseRecommendationFilter(in.recommendationFilterInput)
		if err != nil {
			return nil, nil, err
		}
		limit := cmp.Or(in.Limit, defaultRecommendationsLimit)
		if limit < 1 || limit > maxRecommendationsLimit {
			return nil, nil, fmt.Errorf("limit must be from 1 to %d", maxRecommendationsLimit)
		}
		if in.Offset < 0 {
			return nil, nil, errors.New("offset must not be negative")
		}
		ctx, cancel := context.WithTimeout(ctx, mcpReadTimeout)
		defer cancel()
		out, err := h.serviceFor(access.Read).Recommendations(ctx, f, in.Offset, limit)
		if err != nil {
			return nil, nil, err
		}
		out.ApplyEnabled = out.ApplyEnabled && applyEnabled
		return nil, out, nil
	}
}

func (h *Handler) mcpApplyRecommendations(writes *service.ApplyOptions) mcp.ToolHandlerFor[applyRecommendationsInput, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in applyRecommendationsInput) (*mcp.CallToolResult, any, error) {
		f, err := parseRecommendationFilter(in.recommendationFilterInput)
		if err != nil {
			return nil, nil, err
		}
		if !f.Selective() && in.Namespace != allNamespaces {
			return nil, nil, errors.New("refusing to apply without a filter: set cluster, namespace, workload or labelSelector " +
				"(a pattern of only * matches everything and does not count), or set namespace to exactly \"*\" to apply " +
				"in every namespace")
		}
		if in.Offset < 0 {
			return nil, nil, errors.New("offset must not be negative")
		}
		dryRun := in.DryRun == nil || *in.DryRun
		write := !dryRun && in.Confirm

		ctx, cancel := context.WithTimeout(ctx, mcpApplyTimeout)
		defer cancel()
		logger := log.FromContext(ctx).WithName("mcp").WithValues("tool", toolApplyRecommendations)
		own := *writes
		own.Allowed = func(cluster, namespace string) error {
			switch caller, err := auth.Again(ctx); {
			case err != nil:
				return err
			case !caller.May(access.Write, auth.Object{Cluster: cluster, Namespace: namespace}):
				return errors.New("you don't have the right for it any more")
			}
			return nil
		}
		out, err := h.serviceFor(access.Write).Apply(ctx, &own, f, in.Offset, write, logger)
		if err != nil {
			return nil, nil, err
		}

		if !write {
			switch {
			case out.Planned == 0:
				out.Message = "Dry run: no matching workload has a recommendation to apply. Nothing was changed."
			case dryRun:
				out.Message = "Dry run: nothing was changed. To write these changes to Git, call again with the same filters, offset, dryRun=false and confirm=true."
			default:
				out.Message = "confirm is not true: nothing was changed. To write these changes to Git, call again with the same filters, offset, dryRun=false and confirm=true."
			}
			out.Message += moreWorkloadsMessage(out.NextOffset)
			return nil, out, nil
		}
		if out.Planned == 0 {
			out.Message = "No matching workload has a recommendation to apply. Nothing was changed." + moreWorkloadsMessage(out.NextOffset)
			return nil, out, nil
		}
		out.Message = fmt.Sprintf("Applied %d, failed %d, skipped %d.", out.Applied, out.Failed, out.Skipped) +
			moreWorkloadsMessage(out.NextOffset)
		return nil, out, nil
	}
}

func moreWorkloadsMessage(nextOffset *int) string {
	if nextOffset == nil {
		return ""
	}
	return fmt.Sprintf(" One call changes at most %d workloads and more matching workloads were not examined: "+
		"call again with offset=%d.", service.MaxApplyWorkloads, *nextOffset)
}
