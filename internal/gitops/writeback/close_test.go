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
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

var errRefused = errors.New("403 forbidden")

// failing is a Git provider that answers with err instead of doing one of its calls, or each of
// those in never.
type failing struct {
	*fake.Provider
	left  int
	err   error
	never []string
	// warning is that of a closed pull request.
	warning string
}

func (f *failing) next(call string) error {
	if slices.Contains(f.never, call) {
		return errRefused
	}
	if f.left--; f.left == 0 {
		return f.err
	}
	return nil
}

func (f *failing) FindOpenPullRequest(ctx context.Context, repo, head, base string) (*provider.PullRequest, error) {
	if err := f.next("find"); err != nil {
		return nil, err
	}
	return f.Provider.FindOpenPullRequest(ctx, repo, head, base)
}

func (f *failing) GetBranchSHA(ctx context.Context, repo, branch string) (string, error) {
	if err := f.next("branch"); err != nil {
		return "", err
	}
	return f.Provider.GetBranchSHA(ctx, repo, branch)
}

func (f *failing) GetFileContent(ctx context.Context, repo, path, ref string) ([]byte, error) {
	if err := f.next("read"); err != nil {
		return nil, err
	}
	return f.Provider.GetFileContent(ctx, repo, path, ref)
}

func (f *failing) UpdatePullRequest(ctx context.Context, repo string, number int, title, body string) (*provider.PullRequest, error) {
	if err := f.next("update"); err != nil {
		return nil, err
	}
	return f.Provider.UpdatePullRequest(ctx, repo, number, title, body)
}

func (f *failing) ClosePullRequest(ctx context.Context, repo string, number int, comment string) (*provider.PullRequest, error) {
	if err := f.next("close"); err != nil {
		return nil, err
	}
	pr, err := f.Provider.ClosePullRequest(ctx, repo, number, comment)
	if err == nil {
		pr.Warning = f.warning
	}
	return pr, err
}

// opened returns a provider with an open pull request that sets 300m, and a request for 400m.
func opened(t *testing.T) (*failing, Request) {
	t.Helper()
	p := &failing{Provider: fake.New("main", map[string]string{"a.yaml": deployment})}
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
	req.Updates = cpuUpdate("300m")
	res, err := Apply(context.Background(), p, req)
	require.NoError(t, err)
	req.Change = &autoscalingv1alpha1.ChangeRecord{
		PRNumber: res.PR.Number, PRUrl: res.PR.URL, State: provider.StateOpen, Written: []autoscalingv1alpha1.ContainerResourcesRecord{record("300m", "")},
	}
	req.Updates = cpuUpdate("400m")
	return p, req
}

// record returns what was written for the container api: its cpu request and limit.
func record(request, limit string) autoscalingv1alpha1.ContainerResourcesRecord {
	r := autoscalingv1alpha1.ContainerResourcesRecord{Name: "api"}
	if request != "" {
		r.Requests = &autoscalingv1alpha1.ResourceValues{CPU: q(request)}
	}
	if limit != "" {
		r.Limits = &autoscalingv1alpha1.ResourceValues{CPU: q(limit)}
	}
	return r
}

func TestCloseLow(t *testing.T) {
	ctx := context.Background()
	state := func(p *failing) string { return p.PullRequests()[0].State }

	t.Run("closes it", func(t *testing.T) {
		p, req := opened(t)
		pr, err := CloseLow(ctx, p, req, 10)
		require.NoError(t, err)
		assert.Equal(t, provider.StateClosed, pr.State)
		assert.Equal(t, provider.StateClosed, state(p))
		require.Len(t, p.Comments(1), 1)
		assert.Contains(t, p.Comments(1)[0], "- the cpu request of container api is 300m and should be 400m")
		assert.Equal(t, 1, p.Commits())
	})
	t.Run("Git fails at every call", func(t *testing.T) {
		for n := 1; ; n++ {
			p, req := opened(t)
			body := p.Body(1)
			p.left, p.err = n, errRefused
			pr, err := CloseLow(ctx, p, req, 10)
			if err == nil {
				require.Greater(t, n, 3)
				return
			}
			require.ErrorIs(t, err, errRefused)
			assert.Equal(t, provider.StateOpen, state(p))
			assert.Empty(t, p.Comments(1))
			if pr == nil {
				assert.Equal(t, body, p.Body(1), "call %d", n)
			} else {
				assert.Contains(t, p.Body(1), "Don't merge")
			}
		}
	})
	t.Run("it can't be closed", func(t *testing.T) {
		p, req := opened(t)
		p.never = []string{"close"}
		for range 2 {
			pr, err := CloseLow(ctx, p, req, 10)
			require.ErrorIs(t, err, errRefused)
			assert.Equal(t, provider.StateOpen, pr.State)
			assert.Equal(t, 1, strings.Count(p.Body(1), "Don't merge"), "it is only warned once")
			assert.Contains(t, p.Body(1), "is 300m and should be 400m")
		}
	})
	t.Run("nor changed", func(t *testing.T) {
		p, req := opened(t)
		p.never = []string{"close", "update"}
		pr, err := CloseLow(ctx, p, req, 10)
		require.ErrorIs(t, err, errRefused)
		assert.Equal(t, 2, strings.Count(err.Error(), errRefused.Error()), "both are said")
		assert.NotContains(t, pr.Body, "Don't merge")
	})
	t.Run("the comment is missing", func(t *testing.T) {
		p, req := opened(t)
		p.warning = "could not comment on it"
		pr, err := CloseLow(ctx, p, req, 10)
		require.NoError(t, err)
		assert.Equal(t, provider.StateClosed, pr.State)
		assert.Equal(t, p.warning, pr.Warning)
		assert.Contains(t, p.Body(1), "is 300m and should be 400m", "the description says why instead")

		p, req = opened(t)
		p.warning, p.never = "could not comment on it", []string{"update"}
		pr, err = CloseLow(ctx, p, req, 10)
		require.NoError(t, err)
		assert.Equal(t, provider.StateClosed, pr.State)
		assert.Equal(t, p.warning, pr.Warning)
	})
	for name, change := range map[string]func(*failing, *Request){
		"it is only a little too low": func(_ *failing, req *Request) { req.Updates = cpuUpdate("310m") },
		"it is closed already":        func(p *failing, _ *Request) { p.SetPRState(1, provider.StateClosed, false) },
		"somebody has raised it": func(p *failing, req *Request) {
			content, _ := p.File(req.Branch, "a.yaml")
			p.SetFile(req.Branch, "a.yaml", strings.Replace(content, "cpu: 300m", "cpu: 1", 1))
		},
		"another container": func(_ *failing, req *Request) { req.Updates[0].ContainerName = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			p, req := opened(t)
			change(p, &req)
			before := p.PullRequests()[0]
			pr, err := CloseLow(ctx, p, req, 10)
			require.NoError(t, err)
			assert.Nil(t, pr)
			assert.Equal(t, before, p.PullRequests()[0])
		})
	}
	t.Run("the file can't be understood", func(t *testing.T) {
		p, req := opened(t)
		p.SetFile(req.Branch, "a.yaml", "a: [")
		_, err := CloseLow(ctx, p, req, 10)
		require.ErrorContains(t, err, "a.yaml")
		assert.Equal(t, provider.StateOpen, state(p))
	})
}

// TestCloseLow_Values has Helm values with a request and a limit that are too low, also for a
// container that ran short.
func TestCloseLow_Values(t *testing.T) {
	const low = "api:\n  resources:\n    requests: {cpu: 300m}\n    limits: {cpu: 500m}\n"
	setup := func(t *testing.T) (*fake.Provider, Request) {
		p := fake.New("main", map[string]string{"v.yaml": helmValues})
		req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "v.yaml", "api.resources")
		req.Updates = cpuUpdate("300m")
		res, err := Apply(context.Background(), p, req)
		require.NoError(t, err)
		p.SetFile(req.Branch, "v.yaml", low)
		req.Change = &autoscalingv1alpha1.ChangeRecord{
			PRNumber: res.PR.Number, PRUrl: res.PR.URL, State: provider.StateOpen, Written: []autoscalingv1alpha1.ContainerResourcesRecord{record("300m", "500m")},
		}
		return p, req
	}
	t.Run("raised", func(t *testing.T) {
		p, req := setup(t)
		req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Requests: &writer.ResourceValues{CPU: q("300m")}, Limits: &writer.ResourceValues{CPU: q("1")}}}
		pr, err := CloseLow(context.Background(), p, req, 10)
		require.NoError(t, err)
		require.NotNil(t, pr)
		assert.Contains(t, p.Comments(1)[0], "- the cpu limit of container api is 500m and should be 1")
		assert.NotContains(t, p.Comments(1)[0], "cpu request")
	})
	t.Run("ran short", func(t *testing.T) {
		p, req := setup(t)
		req.Updates = nil
		req.NoShrink = map[string]NoShrink{"api": {CPU: "it was throttled"}}
		live := record("450m", "2")
		req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": live.ResourceRequirements}
		pr, err := CloseLow(context.Background(), p, req, 10)
		require.NoError(t, err)
		require.NotNil(t, pr)
		assert.Contains(t, p.Comments(1)[0], "- the cpu request of container api is 300m and should be 450m")
		assert.Contains(t, p.Comments(1)[0], "- the cpu limit of container api is 500m and should be 2")
	})
	t.Run("beside a fix", func(t *testing.T) {
		p, req := setup(t)
		req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Requests: &writer.ResourceValues{CPU: q("400m")}, Limits: &writer.ResourceValues{CPU: q("1")}}}
		req.Change.Fix = &autoscalingv1alpha1.ChangeFix{Values: []autoscalingv1alpha1.ContainerResourcesRecord{record("300m", "500m")}}
		assert.False(t, OpenTooLow(req, 10), "both are of the fix")
		req.Change.Fix.Values[0].Name = "other"
		assert.False(t, OpenTooLow(req, 10), "the containers share their values")
		req.Change.Fix.Values[0] = record("", "500m")
		require.True(t, OpenTooLow(req, 10))
		pr, err := CloseLow(context.Background(), p, req, 10)
		require.NoError(t, err)
		require.NotNil(t, pr)
		assert.Contains(t, p.Comments(1)[0], "- the cpu request of container api is 300m and should be 400m")
		assert.NotContains(t, p.Comments(1)[0], "cpu limit")
	})
	t.Run("a fix below the live values", func(t *testing.T) {
		_, req := setup(t)
		req.Updates = nil
		req.Change.Fix = &autoscalingv1alpha1.ChangeFix{Values: []autoscalingv1alpha1.ContainerResourcesRecord{record("300m", "500m")}}
		req.NoShrink = map[string]NoShrink{"api": {CPU: "it was throttled"}}
		live := record("300m", "500m")
		req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": live.ResourceRequirements}
		assert.False(t, OpenTooLow(req, 10))
		live = record("300m", "600m")
		req.Live["api"] = live.ResourceRequirements
		assert.True(t, OpenTooLow(req, 10))
	})
	t.Run("the values are gone", func(t *testing.T) {
		p, req := setup(t)
		req.Updates = cpuUpdate("400m")
		p.SetFile(req.Branch, "v.yaml", "api: [")
		_, err := CloseLow(context.Background(), p, req, 10)
		require.ErrorContains(t, err, "v.yaml")
		assert.Equal(t, provider.StateOpen, p.PullRequests()[0].State)
	})
}

func TestWithdrawWarning(t *testing.T) {
	ctx := context.Background()
	warned := func(t *testing.T) (p *failing, req Request, before string) {
		p, req = opened(t)
		before = p.Body(1)
		p.never = []string{"close"}
		_, err := CloseLow(ctx, p, req, 10)
		require.Error(t, err)
		require.NotEqual(t, before, p.Body(1))
		return p, req, before
	}
	t.Run("removes it", func(t *testing.T) {
		p, req, before := warned(t)
		for range 2 {
			require.NoError(t, WithdrawWarning(ctx, p, req))
			assert.Equal(t, before, p.Body(1))
		}
	})
	t.Run("Git fails", func(t *testing.T) {
		p, req, _ := warned(t)
		body := p.Body(1)
		for _, call := range []string{"find", "update"} {
			p.never = []string{call}
			require.ErrorIs(t, WithdrawWarning(ctx, p, req), errRefused)
			assert.Equal(t, body, p.Body(1))
		}
	})
	t.Run("somebody has edited it", func(t *testing.T) {
		p, req, _ := warned(t)
		body := strings.Replace(p.Body(1), notClosedEnd, "", 1)
		_, err := p.Provider.UpdatePullRequest(ctx, req.Repository, 1, "", body)
		require.NoError(t, err)
		require.NoError(t, WithdrawWarning(ctx, p, req))
		assert.Equal(t, body, p.Body(1))
	})
	t.Run("nothing is open", func(t *testing.T) {
		p, req, _ := warned(t)
		p.SetPRState(1, provider.StateClosed, false)
		body := p.Body(1)
		require.NoError(t, WithdrawWarning(ctx, p, req))
		assert.Equal(t, body, p.Body(1))
	})
}

func TestInOpen(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*Request)
		want   bool
	}{
		"the same":              {func(*Request) {}, true},
		"about the same":        {func(r *Request) { r.Updates = cpuUpdate("310m") }, true},
		"lower by the minimum":  {func(r *Request) { r.Updates = cpuUpdate("270m") }, false},
		"higher by the minimum": {func(r *Request) { r.Updates = cpuUpdate("330m") }, false},
		"higher":                {func(r *Request) { r.Updates = cpuUpdate("400m") }, false},
		"lower":                 {func(r *Request) { r.Updates = cpuUpdate("200m") }, false},
		"a limit too":           {func(r *Request) { r.Updates[0].Limits = &writer.ResourceValues{CPU: q("1")} }, false},
		"memory too":            {func(r *Request) { r.Updates[0].Requests.Memory = q("1Gi") }, false},
		"another container too": {func(r *Request) { r.Updates = append(r.Updates, writer.ResourceUpdate{ContainerName: "other"}) }, false},
		"scaling targets too": {func(r *Request) {
			r.Autoscaler = &AutoscalerEdit{Converted: &autoscalingv1alpha1.ChangeAutoscaling{}}
		}, false},
		"closed":         {func(r *Request) { r.Change.State = provider.StateClosed }, false},
		"without record": {func(r *Request) { r.Change = nil }, false},
	} {
		t.Run(name, func(t *testing.T) {
			req := Request{Updates: cpuUpdate("300m"), Change: &autoscalingv1alpha1.ChangeRecord{
				State: provider.StateOpen, Written: []autoscalingv1alpha1.ContainerResourcesRecord{record("300m", "")},
			}}
			tt.change(&req)
			assert.Equal(t, tt.want, req.InOpen(10))
		})
	}
}

// TestPreview_GitFails has a Git that fails at every call. Nobody is shown a part of the edits then.
func TestPreview_GitFails(t *testing.T) {
	ctx := context.Background()
	for _, closing := range []bool{false, true} {
		for _, err := range []error{errRefused, context.DeadlineExceeded, &provider.RateLimitError{}} {
			for n := 1; ; n++ {
				p, req := opened(t)
				p.left, p.err = n, err
				edits, got := previewEdits(ctx, p, req, closing)
				if got == nil && p.left > 0 {
					break
				}
				if got == nil {
					// The pull request can't be read, but it is about to be closed.
					require.True(t, closing && errors.Is(err, errRefused), "call %d: %v", n, err)
					assert.Equal(t, []string{"spec.template.spec.containers[name=api].resources.requests.cpu of Deployment api in a.yaml from 100m to 400m"}, editLines(edits))
					continue
				}
				require.ErrorIs(t, got, err)
				assert.Nil(t, edits)
			}
		}
	}
}

// TestPreview_Refuses has requests that can't be written, or whose edits nobody can tell.
func TestPreview_Refuses(t *testing.T) {
	ctx := context.Background()
	for name, change := range map[string]func(*fake.Provider, *Request){
		"no path":              func(_ *fake.Provider, req *Request) { req.Path = "" },
		"an unknown container": func(_ *fake.Provider, req *Request) { req.Type, req.HelmValuePath, req.Containers = "helm", "api", nil },
		"no such workload": func(p *fake.Provider, _ *Request) {
			p.SetFile("main", "a.yaml", strings.Replace(deployment, "name: api", "name: other", 1))
		},
		"a key twice": func(p *fake.Provider, _ *Request) { p.SetFile("main", "a.yaml", deployment+"x: 1\nx: 2\n") },
	} {
		t.Run(name, func(t *testing.T) {
			p := fake.New("main", map[string]string{"a.yaml": deployment})
			req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
			req.Updates, req.Approved = cpuUpdate("300m"), []FileEdit{}
			change(p, &req)
			_, err := previewEdits(ctx, p, req, false)
			require.Error(t, err)
			_, err = Apply(ctx, p, req)
			require.Error(t, err)
			assert.Zero(t, p.Commits())
		})
	}
	t.Run("in the open pull request", func(t *testing.T) {
		p, req := opened(t)
		p.SetFile(req.Branch, "a.yaml", "kind: Other\n")
		_, err := previewEdits(ctx, p, req, false)
		require.Error(t, err)
	})
}

func TestEdited(t *testing.T) {
	ctx := context.Background()
	branch := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "").Branch
	edit := func(p *failing, old, now string) {
		t.Helper()
		file, ok := p.File(branch, "a.yaml")
		require.True(t, ok)
		require.Contains(t, file, old)
		p.SetFile(branch, "a.yaml", strings.Replace(file, old, now, 1))
	}
	for name, tt := range map[string]struct {
		edit func(*failing)
		want bool
		err  string
	}{
		"as written":             {edit: func(*failing) {}},
		"the value written else": {edit: func(p *failing) { edit(p, "300m", "0.3") }},
		"another value":          {edit: func(p *failing) { edit(p, "300m", "350m") }, want: true},
		"the value gone":         {edit: func(p *failing) { edit(p, "cpu: 300m", "memory: 1Gi") }, want: true},
		"not YAML":               {edit: func(p *failing) { p.SetFile(branch, "a.yaml", "a: [") }, err: "a.yaml"},
		"unreadable":             {edit: func(p *failing) { p.never = []string{"read"} }, err: errRefused.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			p, req := opened(t)
			tt.edit(p)
			open, err := p.FindOpenPullRequest(ctx, req.Repository, branch, "main")
			require.NoError(t, err)
			got, err := Edited(ctx, p, req, open, req.Change.Written)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestEdited_Gone has a branch whose file somebody has removed or moved.
func TestEdited_Gone(t *testing.T) {
	p, req := opened(t)
	open, err := p.FindOpenPullRequest(t.Context(), req.Repository, req.Branch, "main")
	require.NoError(t, err)
	edited, err := Edited(t.Context(), &gone{p}, req, open, req.Change.Written)
	require.NoError(t, err)
	assert.True(t, edited, "nobody closes it")
}

type gone struct{ *failing }

func (g *gone) GetFileContent(context.Context, string, string, string) ([]byte, error) {
	return nil, provider.ErrNotFound
}

// TestEdited_Shared has containers that share one place in Helm values, which has the request and
// the limit of one of them.
func TestEdited_Shared(t *testing.T) {
	values := func(request, limit string) string {
		return "api:\n  resources:\n    requests: {cpu: " + request + "}\n    limits: {cpu: " + limit + "}\n"
	}
	p := fake.New("main", map[string]string{"v.yaml": helmValues})
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "v.yaml", "api.resources")
	req.Updates = cpuUpdate("300m")
	_, err := Apply(t.Context(), p, req)
	require.NoError(t, err)
	other := record("200m", "400m")
	other.Name = "other"
	written := []autoscalingv1alpha1.ContainerResourcesRecord{record("300m", "500m"), other}
	require.True(t, req.SharedValues())
	for name, tt := range map[string]struct {
		request, limit string
		want           bool
	}{
		"of the first": {"300m", "500m", false}, "of the other": {"200m", "400m", false},
		"another limit": {"300m", "600m", true}, "another request": {"250m", "500m", true},
	} {
		t.Run(name, func(t *testing.T) {
			p.SetFile(req.Branch, "v.yaml", values(tt.request, tt.limit))
			open, err := p.FindOpenPullRequest(t.Context(), req.Repository, req.Branch, "main")
			require.NoError(t, err)
			edited, err := Edited(t.Context(), p, req, open, written)
			require.NoError(t, err)
			assert.Equal(t, tt.want, edited)
		})
	}
}
