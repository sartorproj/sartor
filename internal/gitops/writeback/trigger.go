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

package writeback

import (
	"context"
	"errors"
	"fmt"
	"strings"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// TriggerEdit is what ApplyTrigger does to the triggers of a ScaledObject in
// its file: Change.URL is the address to read the forecast from, or empty to
// take Sartor's trigger out.
type TriggerEdit struct {
	Kind autoscalingv1alpha1.AutoscalerKind
	Name string
	// Trigger is the name of the trigger in the file.
	Trigger string
	Change  writer.TriggerChange
	// New is true when the base branch doesn't have the trigger yet.
	New           bool
	Title, Body   string
	CommitMessage string
	// Section is the part of the description between its markers, without
	// them. Empty takes it out.
	Section string
}

// The markers around the part of a description that tells about the trigger.
// A regenerated right-sizing description keeps it, because Apply doesn't know
// what the other step wrote.
const (
	forecastSectionStart = "<!-- sartor:forecast -->"
	forecastSectionEnd   = "<!-- /sartor:forecast -->"
)

// forecastSection returns the marked part of body, without the markers.
func forecastSection(body string) string {
	start := strings.Index(body, forecastSectionStart)
	if start < 0 {
		return ""
	}
	rest := body[start+len(forecastSectionStart):]
	end := strings.Index(rest, forecastSectionEnd)
	if end < 0 {
		return ""
	}
	return strings.Trim(rest[:end], "\n")
}

// withForecastSection puts section, marked, at the end of body, replacing the
// one body has. An empty section only takes the marked part out.
func withForecastSection(body, section string) string {
	if start := strings.Index(body, forecastSectionStart); start >= 0 {
		if end := strings.Index(body[start:], forecastSectionEnd); end >= 0 {
			body = body[:start] + body[start+end+len(forecastSectionEnd):]
		}
	}
	body = strings.TrimRight(body, "\n")
	if section == "" {
		if body == "" {
			return ""
		}
		return body + "\n"
	}
	return body + "\n\n" + forecastSectionStart + "\n" + strings.Trim(section, "\n") + "\n" + forecastSectionEnd + "\n"
}

// ReadTriggerAt returns what the trigger is at ref. An error is a
// *writer.TargetsError.
func ReadTriggerAt(
	ctx context.Context, p provider.Provider, req Request, ref string,
	kind autoscalingv1alpha1.AutoscalerKind, name, trigger string,
) (writer.TriggerState, error) {
	place, path := req.autoscalerPlace(kind, name), req.AutoscalerPath()
	content, err := p.GetFileContent(ctx, req.Repository, path, ref)
	if errors.Is(err, provider.ErrNotFound) {
		return writer.TriggerState{}, &writer.TargetsError{Reason: writer.ReasonAutoscalerNotInGit,
			Message: fmt.Sprintf("There is no file %s on the branch %s.", path, ref)}
	}
	if err != nil {
		return writer.TriggerState{}, err
	}
	if place.ValuePath == "" && req.helmValues() && path == req.Path {
		return writer.TriggerState{}, req.unknownPlace(content)
	}
	return writer.ReadTrigger(content, place, trigger)
}

// TriggerPlace returns where the file has the triggers of the autoscaler.
func (r Request) TriggerPlace(kind autoscalingv1alpha1.AutoscalerKind, name string) writer.AutoscalerPlace {
	return r.autoscalerPlace(kind, name)
}

// ApplyTrigger adds, changes or removes Sartor's trigger in its file, in the
// pull request of the request when there is one, and in a new one from the
// base branch otherwise. It writes no requests: Apply does that, and the
// engine calls both in one analysis when both have something to do.
func ApplyTrigger(ctx context.Context, p provider.Provider, req Request) (*Result, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.Trigger == nil {
		return nil, errors.New("no trigger in the request")
	}
	// Only the trigger file is read and written here.
	req.Updates, req.Autoscaler = nil, &AutoscalerEdit{Kind: req.Trigger.Kind, Name: req.Trigger.Name}
	return retryMoved(func() (*Result, error) { return applyTrigger(ctx, p, req) })
}

func applyTrigger(ctx context.Context, p provider.Provider, req Request) (*Result, error) {
	edit := req.Trigger
	open, err := findOpen(ctx, p, req)
	if err != nil {
		return nil, err
	}
	place := req.autoscalerPlace(edit.Kind, edit.Name)
	path := req.AutoscalerPath()
	bodyOf := func(current string) string {
		body := withForecastSection(current, edit.Section)
		return body
	}
	if open != nil {
		files, err := readOpen(ctx, p, req, open)
		if err != nil {
			return nil, err
		}
		res, err := writer.SetTrigger(files[path], place, edit.Trigger, edit.Change)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		body := bodyOf(open.Body)
		if len(res.Notes) > 0 {
			body += notesSection(&rendered{notes: res.Notes})
		}
		if string(res.Content) == string(files[path]) && body == open.Body {
			return &Result{Outcome: OutcomeUnchanged, PR: open}, nil
		}
		result := &Result{Outcome: OutcomeUpdated, PR: open}
		if string(res.Content) != string(files[path]) {
			sha, err := p.Commit(ctx, provider.CommitRequest{
				Repository: req.Repository, Branch: req.Branch, Message: edit.CommitMessage,
				Changes: []provider.FileChange{{Path: path, Content: res.Content}}, ParentSHA: open.HeadSHA,
			})
			if err != nil {
				return nil, err
			}
			result.CommitSHA = sha
		}
		updated, err := updatePullRequest(ctx, p, req, open, open.Title, body)
		if err != nil {
			return result, fmt.Errorf("%s was updated, but its description was not updated: %w", req.wording().Numbered(open.Number), err)
		}
		result.PR = updated
		return result, nil
	}

	base, err := p.GetBranchSHA(ctx, req.Repository, req.BaseBranch)
	if err != nil {
		return nil, err
	}
	files, err := readFiles(ctx, p, req, base, req.BaseBranch)
	if err != nil {
		return nil, err
	}
	res, err := writer.SetTrigger(files[path], place, edit.Trigger, edit.Change)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if string(res.Content) == string(files[path]) {
		return &Result{Outcome: OutcomeUnchanged}, nil
	}
	sha, err := p.Commit(ctx, provider.CommitRequest{
		Repository: req.Repository, Branch: req.Branch, Message: edit.CommitMessage,
		Changes: []provider.FileChange{{Path: path, Content: res.Content}}, StartSHA: base,
	})
	if err != nil {
		return nil, err
	}
	body := withForecastSection(edit.Body, edit.Section)
	if len(res.Notes) > 0 {
		body += notesSection(&rendered{notes: res.Notes})
	}
	result := &Result{Outcome: OutcomeCreated, CommitSHA: sha}
	pr, err := p.CreatePullRequest(ctx, provider.CreatePRRequest{
		Repository: req.Repository, Title: edit.Title, Body: body,
		HeadBranch: req.Branch, BaseBranch: req.BaseBranch, Labels: req.Labels,
	})
	if errors.Is(err, provider.ErrAlreadyExists) {
		existing, findErr := findOpen(ctx, p, req)
		if findErr != nil || existing == nil {
			return result, cmpErr(err, findErr)
		}
		result.Outcome = OutcomeUpdated
		result.PR, err = updatePullRequest(ctx, p, req, existing, existing.Title, bodyOf(existing.Body))
		return result, err
	}
	if err != nil {
		return nil, err
	}
	result.PR = pr
	return result, nil
}

func cmpErr(err, other error) error {
	if other != nil {
		return other
	}
	return err
}
