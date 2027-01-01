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

package engine

import (
	"context"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writeback"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

const (
	// ConditionTypeHigherInGit is only there while Sartor leaves values alone because Git has
	// higher ones than what is running.
	ConditionTypeHigherInGit = "HigherInGit"
	// ReasonNotRunningYet is its reason.
	ReasonNotRunningYet = "NotRunningYet"
)

// KeptText continues a message with the values that stay as they are in Git.
func KeptText(kept []string) string {
	if len(kept) == 0 {
		return ""
	}
	return ". " + strings.Join(kept, ". ")
}

// SmallText continues a message when what is left next to such values isn't worth a pull request.
const SmallText = ". What is left to change is less than minChangePercent, so nothing is written"

// setKept records which values stay as they are in Git.
func (e *Engine) setKept(t *autoscalingv1alpha1.Tailoring, kept []string) {
	if len(kept) == 0 {
		meta.RemoveStatusCondition(&t.Status.Conditions, ConditionTypeHigherInGit)
		return
	}
	e.setCondition(t, ConditionTypeHigherInGit, metav1.ConditionTrue, ReasonNotRunningYet, strings.TrimPrefix(KeptText(kept), ". "))
}

// KeptInGit returns what the last comparison with Git said about such values, or "".
func KeptInGit(t *autoscalingv1alpha1.Tailoring) string {
	if c := meta.FindStatusCondition(t.Status.Conditions, ConditionTypeHigherInGit); c != nil {
		return c.Message
	}
	return ""
}

// behindGit is what an open pull request has to do with values that are higher in Git than what is
// running.
type behindGit struct {
	req  writeback.Request
	kept []string
	// lowers is true when the pull request lowers one of them, and req sets that back.
	lowers bool
}

// compareWithGit compares the recommendation with Git when nothing new is written, if there is an
// open pull request or values stayed before. It returns nil otherwise, and when Git can't be read.
func (e *Engine) compareWithGit(
	ctx context.Context, t *autoscalingv1alpha1.Tailoring, atelier *autoscalingv1alpha1.Atelier,
	live map[string]autoscalingv1alpha1.ResourceRequirements, logger logr.Logger,
) *behindGit {
	s := &t.Status
	if !e.EnableGitWriteBack || e.agent() != nil || s.Ignored || s.LastAnalysis == nil || !KeepHigherGitValues(atelier) {
		return nil
	}
	if open := openChange(s); (open == nil || len(open.Written) == 0) && KeptInGit(t) == "" {
		return nil
	}
	req, _, err := e.PrepareWriteBack(ctx, t, atelier, live, logger)
	if err != nil {
		return nil // Whoever writes reports it.
	}
	out := &behindGit{req: req}
	read := func() error {
		p, err := e.GitProvider(ctx, atelier)
		if err != nil {
			return err
		}
		out.kept, out.lowers, err = writeback.Kept(ctx, p, req)
		return err
	}
	if e.GitLog != nil {
		err = e.GitLog.Read(ctx, read)
	} else {
		err = read()
	}
	if err != nil {
		logger.Info("The recommendation can't be compared with Git now", "error", err.Error())
		return nil
	}
	return out
}

// notesOf returns those of notes that aren't about a value that plan doesn't have.
func notesOf(notes map[string][]string, plan writeback.Plan) map[string][]string {
	out := map[string][]string{}
	for _, u := range plan.Updates {
		requests, limits := copyValues(u.Requests), copyValues(u.Limits)
		if requests == nil {
			requests = &writer.ResourceValues{}
		}
		if limits == nil {
			limits = &writer.ResourceValues{}
		}
		out[u.ContainerName] = slices.DeleteFunc(slices.Clone(notes[u.ContainerName]), func(note string) bool {
			what, _, _ := strings.Cut(note, ":")
			return what == "cpu request" && requests.CPU == nil || what == "memory request" && requests.Memory == nil ||
				what == "cpu limit" && limits.CPU == nil || what == "memory limit" && limits.Memory == nil
		})
	}
	return out
}

// emptyText says that an open pull request has nothing left.
func emptyText(result *writeback.Result, wording provider.Wording) string {
	if result.CommitSHA == "" || !result.Shortfall.Empty {
		return ""
	}
	return ". The " + wording.Name + " changes nothing any more, so it can be closed"
}
