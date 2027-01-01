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
	"slices"

	"k8s.io/utils/ptr"

	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

// FileEdit is one value that a commit changes.
type FileEdit struct {
	Path string `json:"path"`
	writer.Edit
	// OpenPullRequest means that only the open pull request has the value From. It is closed
	// before, but gets the change if that isn't possible.
	OpenPullRequest bool `json:"openPullRequest,omitempty"`
	// OtherObject is set when the value is for something else than the workload of the request,
	// for example because both use the same YAML anchor.
	OtherObject *OtherObject `json:"otherObject,omitempty"`
}

// OtherObject is a resource next to the workload. What the file doesn't say is empty.
type OtherObject struct {
	Kind string `json:"kind,omitempty"`
	Name string `json:"name,omitempty"`
	// Namespace is empty when nobody can tell where it is.
	Namespace string `json:"namespace,omitempty"`
}

func (e FileEdit) same(o FileEdit) bool {
	return e.Path == o.Path && ptr.Equal(e.Object, o.Object) && e.Document == o.Document && e.Field == o.Field &&
		ptr.Equal(e.From, o.From) && ptr.Equal(e.To, o.To) && ptr.Equal(e.OtherObject, o.OtherObject)
}

// String doesn't name other resources, because not everybody who reads it may know them.
func (e FileEdit) String() string {
	if e.OtherObject != nil {
		return "a value of something else than the workload in " + e.Path
	}
	value := func(v *string) string {
		if v == nil {
			return "nothing"
		}
		return *v
	}
	where := e.Field
	if o := e.Object; o != nil {
		where += " of " + o.Kind + " " + o.Name
	}
	return fmt.Sprintf("%s in %s from %s to %s", where, e.Path, value(e.From), value(e.To))
}

// NotApprovedError means that a commit would change more than Request.Approved, so nothing was
// written.
type NotApprovedError struct{ Edit FileEdit }

func (e *NotApprovedError) Error() string {
	return "the files in Git changed after the approval: the change would now also set " + e.Edit.String()
}

// NotCovered returns the first of edits that isn't in approved, or nil.
func NotCovered(approved, edits []FileEdit) *FileEdit {
	for _, e := range edits {
		if !slices.ContainsFunc(approved, e.same) {
			return &e
		}
	}
	return nil
}

// OtherFields tells whether edits change a field of the workload that isn't among shown, with any value.
func OtherFields(shown, edits []FileEdit) bool {
	return slices.ContainsFunc(edits, func(e FileEdit) bool {
		return e.OtherObject == nil && !slices.ContainsFunc(shown, func(o FileEdit) bool {
			return o.OtherObject == nil && e.Path == o.Path && e.Field == o.Field && ptr.Equal(e.Object, o.Object)
		})
	})
}

// editsOf returns every value that changes replace in files.
func (r Request) editsOf(files map[string][]byte, changes []provider.FileChange) ([]FileEdit, error) {
	out := []FileEdit{}
	for _, c := range changes {
		edits, err := writer.Compare(files[c.Path], c.Content)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", c.Path, err)
		}
		for _, e := range edits {
			out = append(out, FileEdit{Path: c.Path, Edit: e})
		}
	}
	r.markOthers(out)
	return out, nil
}

// commit writes changes of files, which were read at the commit that to names. Every commit is
// made here, and has nothing but what is approved when somebody has to approve it.
func commit(
	ctx context.Context, p provider.Provider, req Request, files map[string][]byte, changes []provider.FileChange, to provider.CommitRequest,
) (string, error) {
	if req.Approved != nil {
		edits, err := req.editsOf(files, changes)
		if err != nil {
			return "", err
		}
		if e := NotCovered(req.Approved, edits); e != nil {
			return "", &NotApprovedError{Edit: *e}
		}
	}
	to.Repository, to.Branch, to.Message, to.Changes = req.Repository, req.Branch, req.CommitMessage, changes
	return p.Commit(ctx, to)
}

// Raising returns the values of a request that only raises them which are higher than those in the
// base branch: what its pull request changes in the end, also when one is open already.
func Raising(ctx context.Context, p provider.Provider, req Request) ([]writer.ResourceUpdate, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	base, err := p.GetBranchSHA(ctx, req.Repository, req.BaseBranch)
	if err != nil {
		return nil, err
	}
	files, err := readFiles(ctx, p, req, base, req.BaseBranch)
	if err != nil {
		return nil, err
	}
	raising, _, err := req.onlyRaising(files[req.Path])
	return raising.Updates, err
}

// Previewed is what Apply would write now.
type Previewed struct {
	// Edits are all values that change in Git.
	Edits []FileEdit
	// Updates are the values of the request that are written, and Body describes them. A request
	// that only raises values has fewer than it asks for. What is set back is among them with SetsBack.
	Updates []writer.ResourceUpdate
	Body    string
	// SetsBack is true when it sets back what the open pull request lowers in Git, like in Check.
	SetsBack bool
	// Kept says which values stay as they are in Git, and why.
	Kept []string
	// Autoscaler is that of the request without what belongs to these values, and Small is that of Result.
	Autoscaler *AutoscalerEdit
	Small      bool
}

// Preview returns what Apply would change in Git now, and writes nothing. With closing, the open
// pull request is about to be closed, which can fail.
func Preview(ctx context.Context, p provider.Provider, req Request, closing bool) (*Previewed, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if err := req.CheckContainers(); err != nil {
		return nil, err
	}
	open, err := findOpen(ctx, p, req)
	if err != nil {
		return nil, err
	}
	out := &Previewed{Edits: []FileEdit{}}
	if open == nil || closing {
		base, err := p.GetBranchSHA(ctx, req.Repository, req.BaseBranch)
		if err != nil {
			return nil, err
		}
		files, err := readFiles(ctx, p, req, base, req.BaseBranch)
		if err != nil {
			return nil, err
		}
		raising, r, small, err := renderNew(files, req)
		if err != nil {
			return nil, err
		}
		if out.Edits, err = req.editsOf(files, r.changes); err != nil {
			return nil, err
		}
		out.Updates, out.Body, out.Kept = raising.Updates, raising.describe().Body+keptSection(raising), raising.kept
		out.Autoscaler, out.Small = raising.Autoscaler, small
	}
	if open == nil {
		return out, nil
	}
	inOpen, err := previewOpen(ctx, p, req, open)
	if limited := (*provider.RateLimitError)(nil); err != nil && (!closing || provider.Unavailable(err) || errors.As(err, &limited)) {
		return nil, err
	}
	if !closing {
		return inOpen, nil
	}
	if err != nil {
		// Nothing can be written to the pull request, which is about to be closed anyway.
		return out, nil
	}
	for _, e := range inOpen.Edits {
		if NotCovered(out.Edits, []FileEdit{e}) != nil {
			e.OpenPullRequest = true
			out.Edits = append(out.Edits, e)
		}
	}
	return out, nil
}

// renderNew returns what a new pull request would have. small is that of Result.
func renderNew(files map[string][]byte, req Request) (_ Request, _ *rendered, small bool, err error) {
	raising, _, err := req.onlyRaising(files[req.Path])
	if err != nil || raising.nothingToRaise() {
		return raising, &rendered{}, false, err
	}
	if raising.keeps(nil) {
		keeping, r, _, err := raising.renderKeeping(files, files[req.Path], nil, false)
		if err != nil || !keeping.small(r) {
			return keeping, r, false, err
		}
		keeping.Updates = nil
		return keeping, &rendered{}, true, nil
	}
	r, err := render(files, raising, raising.Updates)
	if err != nil {
		return raising, nil, false, err
	}
	return raising, r, false, raising.fitsAfter(files[req.Path], r)
}

func previewOpen(ctx context.Context, p provider.Provider, req Request, open *provider.PullRequest) (*Previewed, error) {
	files, err := readOpen(ctx, p, req, open)
	if err != nil {
		return nil, err
	}
	req, r, short, _, err := renderOpen(ctx, p, files, req, open, false)
	if err != nil {
		return nil, err
	}
	edits, err := req.editsOf(files, r.changes)
	low := short.Restored
	if !short.notLive {
		low = req.belowGit(low)
	}
	return &Previewed{
		Edits: edits, Updates: together(req.Updates, BackTo(low)), SetsBack: len(low) > 0, Kept: req.kept, Autoscaler: req.Autoscaler,
		Body: req.describeWhole(short.Corrections).Body + keptSection(req),
	}, err
}
