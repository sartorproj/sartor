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
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
)

const aheadPath = "a.yaml"

// four are a cpu request, memory request, cpu limit and memory limit, "-" for none.
func four(s string) (requests, limits *writer.ResourceValues) {
	f := strings.Fields(s)
	for i := range f {
		f[i] = strings.TrimPrefix(f[i], "-")
	}
	return both(f[0], f[1]), both(f[2], f[3])
}

func updateOf(name, s string) writer.ResourceUpdate {
	requests, limits := four(s)
	return withoutEmpty(writer.ResourceUpdate{ContainerName: name, Requests: requests, Limits: limits})
}

func liveOf(s string) autoscalingv1alpha1.ResourceRequirements {
	requests, limits := four(s)
	return recordFor("", requests, limits).ResourceRequirements
}

// flow writes them as YAML.
func flow(s string) string {
	u := updateOf("", s)
	values := func(v *writer.ResourceValues) string {
		var out []string
		if v != nil && v.CPU != nil {
			out = append(out, "cpu: "+v.CPU.String())
		}
		if v != nil && v.Memory != nil {
			out = append(out, "memory: "+v.Memory.String())
		}
		return "{" + strings.Join(out, ", ") + "}"
	}
	return "{requests: " + values(u.Requests) + ", limits: " + values(u.Limits) + "}"
}

// has returns what container has in the file, in the order of four.
func (r Request) has(t *testing.T, content, container string) string {
	t.Helper()
	read, err := r.inFile([]byte(content))
	require.NoError(t, err)
	u, err := read(container)
	require.NoError(t, err)
	out := make([]string, 0, 4)
	for _, p := range []place{{res: "cpu"}, {res: "memory"}, {res: "cpu", limit: true}, {res: "memory", limit: true}} {
		out = append(out, cmp.Or(str(p.in(u)), "-"))
	}
	return strings.Join(out, " ")
}

type layout struct {
	typ        autoscalingv1alpha1.WriteBackType
	path, text string
}

// One container in each of the ways that Git can have it.
var aheadLayouts = map[string]layout{
	"raw": {autoscalingv1alpha1.WriteBackTypeRaw, "",
		"apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: api}\nspec:\n  template:\n    spec:\n      containers:\n        - name: api\n          resources: %s\n"},
	"kustomize": {autoscalingv1alpha1.WriteBackTypeKustomize, "",
		"apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: api}\nspec:\n  template:\n    spec:\n      containers:\n        - name: api\n          resources: %s\n"},
	"helm": {autoscalingv1alpha1.WriteBackTypeHelm, "api.resources", "api:\n  resources: %s\n"},
	"flux": {autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, "api.resources",
		"apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {name: api}\nspec:\n  values:\n    api:\n      resources: %s\n"},
}

func (l layout) request(live string) Request {
	req := baseRequest(l.typ, aheadPath, l.path)
	if l.typ == autoscalingv1alpha1.WriteBackTypeFluxHelmRelease {
		req.Flux = &autoscalingv1alpha1.FluxWriteBack{Name: "api"}
	}
	req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": liveOf(live)}
	req.KeepHigher, req.Describe = true, describeAll
	return req
}

func TestKeepHigher(t *testing.T) {
	for name, tt := range map[string]struct {
		git, live, wanted string
		want              string
		kept              []string
	}{
		"memory limit": {"500m 32Mi - 1Gi", "500m 32Mi - 32Mi", "250m 64Mi - 93Mi", "250m 64Mi - 1Gi",
			[]string{"The memory limit of container api stays at 1Gi in Git and isn't lowered to 93Mi, because Git is ahead of the 32Mi that is running"}},
		"memory request": {"500m 1Gi - 2Gi", "500m 512Mi - 2Gi", "500m 600Mi - 2Gi", "500m 1Gi - 2Gi",
			[]string{"The memory request of container api stays at 1Gi in Git and isn't lowered to 600Mi, because Git is ahead of the 512Mi that is running"}},
		"cpu request": {"1 512Mi - 512Mi", "500m 512Mi - 512Mi", "250m 256Mi - 256Mi", "1 256Mi - 256Mi",
			[]string{"The cpu request of container api stays at 1 in Git and isn't lowered to 250m, because Git is ahead of the 500m that is running"}},
		"cpu limit": {"500m 512Mi 2 512Mi", "500m 512Mi 1 512Mi", "250m 512Mi 500m 512Mi", "250m 512Mi 2 512Mi",
			[]string{"The cpu limit of container api stays at 2 in Git and isn't lowered to 500m, because Git is ahead of the 1 that is running"}},
		"everything": {"1 1Gi 2 2Gi", "500m 512Mi 1 1Gi", "250m 256Mi 500m 512Mi", "1 1Gi 2 2Gi", []string{"cpu request", "cpu limit", "memory request", "memory limit"}},
		"a limit where none runs": {"500m 512Mi - 1Gi", "500m 512Mi - -", "500m 512Mi - 600Mi", "500m 512Mi - 1Gi",
			[]string{"The memory limit of container api stays at 1Gi in Git and isn't lowered to 600Mi, because none is running"}},

		// The results have to be valid.
		"the limit follows the request that stays": {"500m 1Gi - 2Gi", "500m 512Mi - 2Gi", "500m 600Mi - 800Mi", "500m 1Gi - 2Gi",
			[]string{"The memory limit of container api stays at 2Gi in Git and isn't lowered to 800Mi, because the request stays at 1Gi", "memory request"}},
		"the limit has room":                    {"500m 1Gi - 4Gi", "500m 512Mi - 4Gi", "500m 600Mi - 2Gi", "500m 1Gi - 2Gi", []string{"memory request"}},
		"the limit in Git is below the request": {"500m 1Gi - 800Mi", "500m 512Mi - 800Mi", "500m 600Mi - 700Mi", "500m 1Gi - 1Gi", []string{"memory request"}},
		"Git has no limit":                      {"500m 1Gi - -", "500m 512Mi - 800Mi", "500m 600Mi - 700Mi", "500m 1Gi - -", []string{"memory request"}},
		"a request above the limit it has":      {"500m 32Mi - 512Mi", "500m 32Mi - 512Mi", "250m 900Mi - -", "250m 900Mi - 900Mi", nil},
		"a request above the limit that stays":  {"500m 32Mi - 1Gi", "500m 32Mi - 32Mi", "500m 900Mi - 1000Mi", "500m 900Mi - 1Gi", []string{"memory limit"}},

		// Nothing is ahead.
		"Git is live":            {"500m 1Gi - 1Gi", "500m 1Gi - 1Gi", "250m 512Mi - 512Mi", "250m 512Mi - 512Mi", nil},
		"Git is behind":          {"500m 256Mi - 256Mi", "500m 1Gi - 1Gi", "500m 300Mi - 300Mi", "500m 300Mi - 300Mi", nil},
		"more than Git is asked": {"500m 512Mi - 1Gi", "500m 512Mi - 512Mi", "500m 2Gi - 2Gi", "500m 2Gi - 2Gi", nil},
		"Git has it already":     {"500m 512Mi - 1Gi", "500m 512Mi - 512Mi", "250m 512Mi - 1Gi", "250m 512Mi - 1Gi", nil},
	} {
		for kind, l := range aheadLayouts {
			t.Run(name+" "+kind, func(t *testing.T) {
				file := fmt.Sprintf(l.text, flow(tt.git))
				run := func(change func(*Request)) (string, *Result, *fake.Provider, Request) {
					p := fake.New("main", map[string]string{aheadPath: file})
					req := l.request(tt.live)
					req.Updates = []writer.ResourceUpdate{updateOf("api", tt.wanted)}
					change(&req)
					result, err := Apply(t.Context(), p, req)
					require.NoError(t, err)
					content, ok := p.File(req.Branch, aheadPath)
					if !ok {
						content = file
					}
					return req.has(t, content, "api"), result, p, req
				}
				got, result, p, req := run(func(*Request) {})
				assert.Equal(t, tt.want, got)
				require.Len(t, result.Kept, len(tt.kept), "%v", result.Kept)
				for _, kept := range tt.kept {
					assert.Contains(t, strings.Join(result.Kept, "\n"), kept)
				}
				if tt.want == tt.git {
					assert.Nil(t, result.PR, "there is nothing to write")
					assert.Empty(t, p.PullRequests())
				} else if len(tt.kept) > 0 {
					assert.Contains(t, p.Body(1), "### Values that stay in Git\n\n- "+result.Kept[0])
				} else {
					assert.NotContains(t, p.Body(1), "stay in Git")
				}

				req.Change = nil
				kept, lowers, err := Kept(t.Context(), p, req)
				require.NoError(t, err)
				assert.Equal(t, result.Kept, kept)
				assert.False(t, lowers)
				if seen, err := Preview(t.Context(), p, req, true); assert.NoError(t, err) {
					assert.Equal(t, result.Kept, seen.Kept)
				}

				if got, result, _, _ = run(func(r *Request) { r.KeepHigher = false }); len(tt.kept) > 0 {
					assert.Equal(t, tt.wanted, got, "the setting is off")
				}
				assert.Empty(t, result.Kept)
			})
		}
	}
}

// Values that come from an anchor or a merge key are found, and the file keeps them.
func TestKeepHigher_Anchors(t *testing.T) {
	const annotations = "{size: &size 1Gi, limits: &limits {memory: 1Gi}, twice: &twice {<<: *limits}, all: &all {limits: {memory: 1Gi}}}"
	for name, resources := range map[string]string{
		"alias":        "{requests: {memory: 32Mi}, limits: {memory: *size}}",
		"merge key":    "{requests: {memory: 32Mi}, limits: {<<: *limits}}",
		"list":         "{requests: {memory: 32Mi}, limits: {<<: [{cpu: 1}, *limits]}}",
		"twice":        "{requests: {memory: 32Mi}, limits: {<<: *twice}}",
		"mapping":      "{requests: {memory: 32Mi}, limits: *limits}",
		"one higher":   "{<<: *all, requests: {memory: 32Mi}}",
		"another unit": "{requests: {memory: 32Mi}, limits: {memory: 1073741824}}",
	} {
		for kind, l := range aheadLayouts {
			t.Run(name+" "+kind, func(t *testing.T) {
				file := fmt.Sprintf(l.text, resources)
				if strings.Contains(file, "metadata: {name: api}") {
					file = strings.Replace(file, "metadata: {name: api}", "metadata:\n  name: api\n  annotations: "+annotations, 1)
				} else {
					file = "x: " + annotations + "\n" + file
				}
				p := fake.New("main", map[string]string{aheadPath: file})
				req := l.request("- 32Mi - 32Mi")

				req.Updates = []writer.ResourceUpdate{updateOf("api", "- 64Mi - 93Mi")}
				want := strings.Replace(file, "requests: {memory: 32Mi}", "requests: {memory: 64Mi}", 1)
				result, err := Apply(t.Context(), p, req)
				require.NoError(t, err)
				assert.Len(t, result.Kept, 1)
				content, _ := p.File(req.Branch, aheadPath)
				assert.Equal(t, want, content)

				// Another was written without the rule. Some of these can't be written at all.
				p = fake.New("main", map[string]string{aheadPath: file})
				req.KeepHigher = false
				if result, err = Apply(t.Context(), p, req); err != nil {
					require.True(t, kind == "flux" || name == "mapping", err)
					return
				}
				content, _ = p.File(req.Branch, aheadPath)
				require.Contains(t, content, "93Mi")
				req.Change, req.KeepHigher = changeOf(result, req), true
				result, err = Apply(t.Context(), p, req)
				require.NoError(t, err)
				assert.Len(t, result.Kept, 1)
				content, _ = p.File(req.Branch, aheadPath)
				assert.Equal(t, want, content, "the limit follows the anchor again")
			})
		}
	}
}

// Setting one value back never leaves a request above its limit.
func TestKeepHigher_SetsBackBoth(t *testing.T) {
	for kind, l := range aheadLayouts {
		for name, next := range map[string][]writer.ResourceUpdate{"nothing new": nil, "the same": {updateOf("api", "250m 300Mi - 400Mi")}} {
			t.Run(kind+" "+name, func(t *testing.T) {
				p := fake.New("main", map[string]string{aheadPath: fmt.Sprintf(l.text, flow("500m 512Mi - 512Mi"))})
				req := l.request("500m 256Mi - 512Mi")
				req.Updates, req.KeepHigher = []writer.ResourceUpdate{updateOf("api", "250m 300Mi - 400Mi")}, false
				result, err := Apply(t.Context(), p, req)
				require.NoError(t, err)
				content, _ := p.File(req.Branch, aheadPath)
				require.Equal(t, "250m 300Mi - 400Mi", req.has(t, content, "api"))

				req.Change, req.KeepHigher, req.Updates = changeOf(result, req), true, next
				if next == nil {
					_, err = CorrectOpen(t.Context(), p, req, func(Plan) string { return "" })
				} else {
					_, err = Apply(t.Context(), p, req)
				}
				require.NoError(t, err)
				content, _ = p.File(req.Branch, aheadPath)
				assert.Equal(t, "250m 512Mi - 512Mi", req.has(t, content, "api"))
			})
		}
	}
}

func changeOf(result *Result, req Request) *autoscalingv1alpha1.ChangeRecord {
	out := &autoscalingv1alpha1.ChangeRecord{PRNumber: result.PR.Number, PRUrl: result.PR.URL, State: provider.StateOpen}
	for _, u := range req.Updates {
		out.Written = append(out.Written, recordFor(u.ContainerName, u.Requests, u.Limits))
		live := req.Live[u.ContainerName]
		out.Before = append(out.Before, autoscalingv1alpha1.ContainerResourcesRecord{Name: u.ContainerName, ResourceRequirements: live})
	}
	return out
}

const twoContainers = "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: api}\nspec:\n  template:\n    spec:\n      containers:\n" +
	"        - name: api\n          resources: %s\n        - name: proxy\n          resources: %s\n"

func TestKeepHigher_Containers(t *testing.T) {
	raw := aheadLayouts["raw"]
	for name, tt := range map[string]struct {
		api, proxy           string
		liveAPI, liveProxy   string
		wantAPI, wantProxy   string
		gitAPI, gitProxy     string
		updateAPI, updateTwo string
		kept                 string
	}{
		"each by itself": {
			api: flow("500m 512Mi - 1Gi"), proxy: flow("500m 512Mi - 1Gi"), liveAPI: "500m 512Mi - 512Mi", liveProxy: "500m 512Mi - 1Gi",
			updateAPI: "250m 600Mi - 600Mi", updateTwo: "250m 600Mi - 600Mi", wantAPI: "250m 600Mi - 1Gi", wantProxy: "250m 600Mi - 600Mi",
			kept: "The memory limit of container api stays at 1Gi",
		},
		"an anchor that another needs": {
			api: "{requests: {memory: 512Mi}, limits: {memory: &m 1Gi}}", proxy: "{requests: {memory: 512Mi}, limits: {memory: *m}}",
			liveAPI: "- 512Mi - 1Gi", liveProxy: "- 512Mi - 512Mi", updateAPI: "- 600Mi - 600Mi", wantAPI: "- 600Mi - 1Gi", wantProxy: "- 512Mi - 1Gi",
			kept: "The memory limit of container api stays at 1Gi in Git and isn't lowered to 600Mi, because container proxy has the same value in Git, which is ahead of the 512Mi that is running there",
		},
		"an anchor where nothing runs": {
			api: "{requests: {memory: 512Mi}, limits: {memory: &m 1Gi}}", proxy: "{requests: {memory: 512Mi}, limits: {memory: *m}}",
			liveAPI: "- 512Mi - 1Gi", liveProxy: "- 512Mi - -", updateAPI: "- 600Mi - 600Mi", wantAPI: "- 600Mi - 1Gi", wantProxy: "- 512Mi - 1Gi",
			kept: "because container proxy has the same value in Git, and none is running there",
		},
		"an anchor that both use live": {
			api: "{requests: {memory: 512Mi}, limits: {memory: &m 1Gi}}", proxy: "{requests: {memory: 512Mi}, limits: {memory: *m}}",
			liveAPI: "- 512Mi - 1Gi", liveProxy: "- 512Mi - 1Gi", updateAPI: "- 600Mi - 600Mi", wantAPI: "- 600Mi - 600Mi", wantProxy: "- 512Mi - 600Mi",
		},
	} {
		t.Run(name, func(t *testing.T) {
			file := fmt.Sprintf(twoContainers, tt.api, tt.proxy)
			p := fake.New("main", map[string]string{aheadPath: file})
			req := raw.request(tt.liveAPI)
			req.Containers, req.Live["proxy"] = []string{"api", "proxy"}, liveOf(tt.liveProxy)
			req.Updates = []writer.ResourceUpdate{updateOf("api", tt.updateAPI)}
			if tt.updateTwo != "" {
				req.Updates = append(req.Updates, updateOf("proxy", tt.updateTwo))
			}
			result, err := Apply(t.Context(), p, req)
			require.NoError(t, err)
			content, _ := p.File(req.Branch, aheadPath)
			assert.Equal(t, tt.wantAPI, req.has(t, content, "api"))
			assert.Equal(t, tt.wantProxy, req.has(t, content, "proxy"))
			if tt.kept == "" {
				assert.Empty(t, result.Kept)
				return
			}
			require.Len(t, result.Kept, 1)
			assert.Contains(t, result.Kept[0], tt.kept)
		})
	}
}

// A chart with values for each container, which share one of them.
func TestKeepHigher_HelmContainers(t *testing.T) {
	const file = "api:\n  resources: {requests: {cpu: 500m, memory: 512Mi}, limits: {memory: &m 1Gi}}\nproxy:\n  resources: {requests: {cpu: 500m, memory: 512Mi}, limits: {memory: *m}}\n"
	p := fake.New("main", map[string]string{aheadPath: file})
	req := aheadLayouts["helm"].request("500m 512Mi - 512Mi")
	req.HelmValuePath, req.ContainerPaths = "", map[string]string{"api": "api.resources", "proxy": "proxy.resources"}
	req.Containers, req.Live["proxy"] = []string{"api", "proxy"}, liveOf("500m 512Mi - 512Mi")
	req.Updates = []writer.ResourceUpdate{updateOf("api", "250m 600Mi - 600Mi"), updateOf("proxy", "300m 600Mi - 600Mi")}
	result, err := Apply(t.Context(), p, req)
	require.NoError(t, err)
	content, _ := p.File(req.Branch, aheadPath)
	assert.Equal(t, strings.NewReplacer("{cpu: 500m, memory: 512Mi}, limits: {memory: &m", "{cpu: 250m, memory: 600Mi}, limits: {memory: &m",
		"{cpu: 500m, memory: 512Mi}, limits: {memory: *m", "{cpu: 300m, memory: 600Mi}, limits: {memory: *m").Replace(file), content)
	require.Len(t, result.Kept, 2)
	for _, kept := range result.Kept {
		assert.Contains(t, kept, "because Git is ahead of the 512Mi that is running")
	}
}

// An open pull request that lowers such a value sets it back once, also when nothing new is written,
// and nothing changes after that.
func TestKeepHigher_Open(t *testing.T) {
	for name, tt := range map[string]struct {
		git, wrote, wanted, want string
		empty                    bool
	}{
		"one value":  {"500m 512Mi - 1Gi", "250m 512Mi - 600Mi", "250m 512Mi - 600Mi", "250m 512Mi - 1Gi", false},
		"every one":  {"500m 512Mi - 1Gi", "500m 512Mi - 600Mi", "500m 512Mi - 600Mi", "500m 512Mi - 1Gi", true},
		"a request":  {"500m 1Gi - 2Gi", "250m 600Mi - 700Mi", "250m 600Mi - 700Mi", "250m 1Gi - 2Gi", false},
		"other ones": {"500m 512Mi - 1Gi", "250m 512Mi - 600Mi", "300m 512Mi - 700Mi", "300m 512Mi - 1Gi", false},
	} {
		for kind, l := range aheadLayouts {
			for _, correct := range []bool{false, true} {
				t.Run(fmt.Sprint(name, " ", kind, " correct=", correct), func(t *testing.T) {
					file := fmt.Sprintf(l.text, flow(tt.git))
					p := fake.New("main", map[string]string{aheadPath: file})
					req := l.request("500m 512Mi - 512Mi")
					req.KeepHigher = false
					req.Updates = []writer.ResourceUpdate{updateOf("api", tt.wrote)}
					result, err := Apply(t.Context(), p, req)
					require.NoError(t, err)
					req.Change = changeOf(result, req)
					req.KeepHigher = true
					req.Updates = []writer.ResourceUpdate{updateOf("api", tt.wanted)}

					_, lowers, err := Kept(t.Context(), p, req)
					require.NoError(t, err)
					assert.True(t, lowers)

					write := func() *Result {
						var result *Result
						if correct {
							result, err = CorrectOpen(t.Context(), p, req, describeAll)
						} else {
							result, err = Apply(t.Context(), p, req)
						}
						require.NoError(t, err)
						return result
					}
					commits := p.Commits()
					result = write()
					content, _ := p.File(req.Branch, aheadPath)
					want := tt.want
					if correct {
						want = strings.Replace(want, "300m", "250m", 1) // It writes nothing new.
					}
					assert.Equal(t, want, req.has(t, content, "api"))
					assert.Equal(t, commits+1, p.Commits())
					require.NotNil(t, result.Shortfall)
					assert.NotEmpty(t, result.Shortfall.Restored)
					assert.Equal(t, tt.empty, result.Shortfall.Empty)
					assert.Equal(t, tt.empty, strings.Contains(p.Body(1), "no longer changes any request or limit"))
					assert.Contains(t, p.Body(1), "isn't running yet")

					Restore(req.Change, result.Shortfall.Restored)
					_, lowers, err = Kept(t.Context(), p, req)
					require.NoError(t, err)
					assert.False(t, lowers)
					for range 3 {
						write()
					}
					assert.Equal(t, commits+1, p.Commits(), "it has settled")

					// Once it is running, it is a value like the others.
					req.Live["api"] = liveOf(tt.git)
					req.Updates = []writer.ResourceUpdate{updateOf("api", tt.wanted)}
					result, err = Apply(t.Context(), p, req)
					require.NoError(t, err)
					assert.Empty(t, result.Kept)
					content, _ = p.File(req.Branch, aheadPath)
					assert.Equal(t, tt.wanted, req.has(t, content, "api"))
				})
			}
		}
	}
}

// A value that somebody else wrote to the pull request isn't touched.
func TestKeepHigher_NotOurs(t *testing.T) {
	l := aheadLayouts["raw"]
	p := fake.New("main", map[string]string{aheadPath: fmt.Sprintf(l.text, flow("500m 512Mi - 1Gi"))})
	req := l.request("500m 512Mi - 512Mi")
	req.Updates = []writer.ResourceUpdate{updateOf("api", "250m 512Mi - -")}
	result, err := Apply(t.Context(), p, req)
	require.NoError(t, err)
	req.Change = changeOf(result, req)
	p.SetFile(req.Branch, aheadPath, fmt.Sprintf(l.text, flow("250m 512Mi - 700Mi")))
	result, err = CorrectOpen(t.Context(), p, req, describeAll)
	require.NoError(t, err)
	assert.Empty(t, result.CommitSHA)
}

// baseDown can't read the base branch.
type baseDown struct {
	*fake.Provider
	err error
}

func (p *baseDown) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	if ref == "main" {
		return nil, p.err
	}
	return p.Provider.GetFileContent(ctx, repository, path, ref)
}

// When Git can't be read, nothing is lowered.
func TestKeepHigher_ReadErrors(t *testing.T) {
	l := aheadLayouts["helm"]
	start := func(t *testing.T, limit string) (*fake.Provider, Request) {
		t.Helper()
		p := fake.New("main", map[string]string{aheadPath: "api:\n  resources:\n    requests: {cpu: 500m, memory: 512Mi}\n    limits: {memory: '" + limit + "'}\n"})
		req := l.request("500m 512Mi - 512Mi")
		req.Updates = []writer.ResourceUpdate{updateOf("api", "250m 512Mi - 400Mi")}
		req.Updates[0].Requests.Memory = q("300Mi")
		return p, req
	}
	t.Run("the value is a variable", func(t *testing.T) {
		p, req := start(t, "${LIMIT}")
		result, err := Apply(t.Context(), p, req)
		require.NoError(t, err)
		content, _ := p.File(req.Branch, aheadPath)
		assert.Contains(t, content, "${LIMIT}")
		assert.Contains(t, content, "250m")
		require.Len(t, result.Kept, 1)
		assert.Contains(t, result.Kept[0], "The memory limit of container api stays as it is in Git and isn't lowered to 400Mi, because its value in Git can't be read")
	})
	t.Run("the base branch", func(t *testing.T) {
		p, req := start(t, "1Gi")
		req.KeepHigher = false
		result, err := Apply(t.Context(), p, req)
		require.NoError(t, err)
		req.Change, req.KeepHigher = changeOf(result, req), true
		commits, down := p.Commits(), errors.New("502 Bad Gateway")
		failing := &baseDown{Provider: p, err: down}
		req.Updates = []writer.ResourceUpdate{updateOf("api", "200m 300Mi - 300Mi")}
		_, err = Apply(t.Context(), failing, req)
		require.ErrorIs(t, err, down)
		_, err = CorrectOpen(t.Context(), failing, req, describeAll)
		require.ErrorIs(t, err, down)
		_, _, err = Kept(t.Context(), failing, req)
		require.ErrorIs(t, err, down)
		assert.Equal(t, commits, p.Commits())
	})
}

// A fix lowers nothing anyway, and raises what it has to.
func TestKeepHigher_Fix(t *testing.T) {
	l := aheadLayouts["raw"]
	p := fake.New("main", map[string]string{aheadPath: fmt.Sprintf(l.text, flow("500m 512Mi - 1Gi"))})
	req := l.request("500m 512Mi - 512Mi")
	req.Updates = []writer.ResourceUpdate{updateOf("api", "- 600Mi - 2Gi")}
	req.Raise = &Raise{Why: "An alert", Describe: describeAll}
	result, err := Apply(t.Context(), p, req)
	require.NoError(t, err)
	assert.Empty(t, result.Kept)
	content, _ := p.File(req.Branch, aheadPath)
	assert.Equal(t, "500m 600Mi - 2Gi", req.has(t, content, "api"))
	kept, lowers, err := Kept(t.Context(), p, req)
	require.NoError(t, err)
	assert.Empty(t, kept)
	assert.False(t, lowers)
}

// What follows from a request that stays isn't written either.
func TestKeepHigher_Following(t *testing.T) {
	updates := []writer.ResourceUpdate{updateOf("api", "250m 600Mi - -")}
	target := func(res string) TargetEdit {
		return TargetEdit{To: writer.ScalingTarget{Resource: res}}
	}
	req := Request{
		Updates:          updates,
		AlignedResources: []string{"cpu", "memory"},
		VPABounds: map[string]map[string]writer.VPABounds{
			"vpa": {"api": {MinAllowed: both("100m", "100Mi"), MaxAllowed: both("1", "1Gi")}}, "other": {"api": {MinAllowed: both("100m", "")}},
		},
		Autoscaler: &AutoscalerEdit{
			Edits:     []TargetEdit{target("cpu"), target("memory")},
			Converted: &autoscalingv1alpha1.ChangeAutoscaling{Targets: []autoscalingv1alpha1.ConversionTarget{{Resource: "cpu"}, {Resource: "memory"}}},
		},
	}
	got := req.withoutFollowing([]writer.ResourceUpdate{updateOf("api", "- 600Mi - -")})
	assert.Equal(t, []string{"memory"}, got.AlignedResources)
	require.Len(t, got.VPABounds, 1)
	assert.Nil(t, got.VPABounds["vpa"]["api"].MinAllowed.CPU)
	assert.Equal(t, "1Gi", str(got.VPABounds["vpa"]["api"].MaxAllowed.Memory))
	assert.Equal(t, []TargetEdit{target("memory")}, got.Autoscaler.Edits)
	assert.Len(t, got.Autoscaler.Converted.Targets, 1)
	assert.Len(t, req.Autoscaler.Converted.Targets, 2, "the request itself doesn't change")

	assert.Nil(t, req.withoutFollowing(nil).Autoscaler)

	// The open pull request has changed the target already.
	req.Change = &autoscalingv1alpha1.ChangeRecord{State: provider.StateOpen, Autoscaling: req.Autoscaler.Converted}
	assert.Len(t, req.withoutFollowing(nil).Autoscaler.Edits, 2)
}

// A change that somebody asked for is written however small it is, and so is one without such a value.
func TestKeepHigher_Small(t *testing.T) {
	for name, tt := range map[string]struct {
		git, wanted string
		percent     int32
		written     bool
	}{
		"next to a value that stays":    {"250m 2Gi - -", "252m 512Mi - -", 10, false},
		"enough next to it":             {"250m 2Gi - -", "300m 512Mi - -", 10, true},
		"somebody asked for it":         {"250m 2Gi - -", "252m 512Mi - -", 0, true},
		"together with one that counts": {"250m 1Gi - -", "252m 512Mi - -", 10, true},
	} {
		t.Run(name, func(t *testing.T) {
			l := aheadLayouts["raw"]
			git := fake.New("main", map[string]string{aheadPath: fmt.Sprintf(l.text, flow(tt.git))})
			req := l.request("250m 1Gi - -")
			req.Updates, req.MinChangePercent = []writer.ResourceUpdate{updateOf("api", tt.wanted)}, tt.percent
			preview, err := Preview(t.Context(), git, req, false)
			require.NoError(t, err)
			assert.Equal(t, !tt.written, preview.Small)
			assert.Equal(t, tt.written, len(preview.Updates) > 0)
			result, err := Apply(t.Context(), git, req)
			require.NoError(t, err)
			assert.Equal(t, !tt.written, result.Small)
			assert.Equal(t, tt.written, result.PR != nil)
			assert.Equal(t, tt.git != "250m 1Gi - -", len(result.Kept) > 0)
		})
	}
}

// The request in Git is raised after the pull request lowered it and converted the target.
func TestKeepHigher_TargetGoesBack(t *testing.T) {
	for name, tt := range map[string]struct {
		correct bool
		edit    string // somebody sets another target in the pull request
		percent bool
	}{
		"with new values": {false, "", true}, "during the cooldown": {true, "", true}, "somebody set another one": {true, "averageValue: 90m", false},
	} {
		t.Run(name, func(t *testing.T) {
			p, req := inOwnFile()
			req.KeepHigher, req.Describe = true, describeAll
			req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": liveOf("100m - - -")}
			res, err := Apply(t.Context(), p, req)
			require.NoError(t, err)
			req.Change = changeOf(res, req)
			req.Change.Autoscaling = req.Autoscaler.Converted
			if tt.edit != "" {
				hpa, _ := p.File(req.Branch, hpaFile)
				p.SetFile(req.Branch, hpaFile, strings.Replace(hpa, "averageValue: 70m", tt.edit, 1))
			}
			p.SetFile("main", workloadFile, strings.Replace(deployment, "cpu: 100m", "cpu: 400m", 1))

			if tt.correct {
				res, err = CorrectOpen(t.Context(), p, req, describeAll)
			} else {
				res, err = Apply(t.Context(), p, req)
			}
			require.NoError(t, err)
			assert.Equal(t, OutcomeUpdated, res.Outcome)
			workload, _ := p.File(req.Branch, workloadFile)
			assert.Contains(t, workload, "cpu: 400m")
			hpa, _ := p.File(req.Branch, hpaFile)
			if tt.percent {
				assert.Equal(t, hpaForAPI, hpa)
				require.NotNil(t, res.Autoscaler)
				assert.Nil(t, res.Autoscaler.Converted)
			} else {
				assert.Contains(t, hpa, tt.edit)
			}
			assert.Equal(t, !tt.percent, strings.Contains(p.Body(res.PR.Number), "### Scaling targets"))
		})
	}
}

// withoutFile is a provider whose branches other than the base branch don't have the file.
type withoutFile struct {
	provider.Provider
	path string
}

func (p withoutFile) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	if path == p.path && ref != "main" {
		return nil, provider.ErrNotFound
	}
	return p.Provider.GetFileContent(ctx, repository, path, ref)
}

// The target of cpu can't be taken back in the pull request, which also converts that of memory. The
// request goes back all the same.
func TestKeepHigher_TargetNotInPullRequest(t *testing.T) {
	const memory = `    - type: Resource
      resource:
        name: memory
        target:
          type: Utilization
          averageUtilization: 80
`
	cpuPart := hpaForAPI[strings.Index(hpaForAPI, "    - type: Resource"):]
	for name, change := range map[string]func(hpa string) string{
		"the target is deleted": func(hpa string) string {
			return strings.Replace(hpa, strings.Replace(cpuPart, "type: Utilization\n          averageUtilization: 70", "type: AverageValue\n          averageValue: 70m", 1), "", 1)
		},
		"the list is deleted": func(hpa string) string { return hpa[:strings.Index(hpa, "  metrics:")] },
		"another autoscaler": func(hpa string) string {
			return strings.NewReplacer("{name: api}", "{name: other}", "name: api}", "name: other}").Replace(hpa)
		},
		"the file is deleted":      nil,
		"the file can't be parsed": func(hpa string) string { return hpa + "\n  - : [" },
		"the file is empty":        func(string) string { return "" },
	} {
		for _, how := range []string{"during the cooldown", "with new values", "with new values that replace those in Git"} {
			correct, keep := how == "during the cooldown", how != "with new values that replace those in Git"
			t.Run(name+", "+how, func(t *testing.T) {
				_, req := inOwnFile()
				p := fake.New("main", map[string]string{workloadFile: deployment, hpaFile: hpaForAPI + memory})
				target := autoscalingv1alpha1.ConversionTarget{
					Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "api", Resource: "memory", State: autoscalingv1alpha1.TargetConverted,
					Before: autoscalingv1alpha1.TargetValue{AverageUtilization: new(int32(80))}, After: &autoscalingv1alpha1.TargetValue{AverageValue: q("100Mi")},
				}
				req.Autoscaler.Edits = append(req.Autoscaler.Edits, TargetEdit{From: []writer.ScalingTarget{TargetOf(&target, &target.Before)}, To: TargetOf(&target, target.After)})
				req.Autoscaler.Converted.Targets = append(req.Autoscaler.Converted.Targets, target)
				req.Updates[0].Requests.Memory = q("100Mi")
				req.KeepHigher, req.Describe = true, describeAll
				req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": liveOf("100m 128Mi - -")}
				res, err := Apply(t.Context(), p, req)
				require.NoError(t, err)
				req.Change = changeOf(res, req)
				req.Change.Autoscaling = req.Autoscaler.Converted
				was, _ := p.File(req.Branch, hpaFile)
				edited, git := was, provider.Provider(p)
				if change == nil {
					git = withoutFile{p, hpaFile}
				} else {
					edited = change(was)
					require.NotEqual(t, was, edited)
				}
				p.SetFile(req.Branch, hpaFile, edited)
				p.SetFile("main", workloadFile, strings.Replace(deployment, "cpu: 100m", "cpu: 400m", 1))

				if req.KeepHigher = keep; !keep {
					req.Updates[0].Requests.CPU = q("60m")
				}
				if correct {
					res, err = CorrectOpen(t.Context(), git, req, describeAll)
				} else {
					res, err = Apply(t.Context(), git, req)
				}
				if correct || name == "the target is deleted" {
					require.NoError(t, err)
					assert.Equal(t, OutcomeUpdated, res.Outcome)
					workload, _ := p.File(req.Branch, workloadFile)
					assert.Equal(t, keep, strings.Contains(workload, "cpu: 400m"), workload)
					hpa, _ := p.File(req.Branch, hpaFile)
					assert.Equal(t, edited, hpa, "nobody's edit is undone")
					if name == "the target is deleted" {
						require.NotNil(t, res.Autoscaler)
						require.NotNil(t, res.Autoscaler.Converted)
						assert.Equal(t, []autoscalingv1alpha1.ConversionTarget{target}, res.Autoscaler.Converted.Targets)
						body := p.PullRequests()[0].Body
						assert.Contains(t, body, "| memory |")
						assert.NotContains(t, body, "| cpu |")
					}
				} else {
					assert.Error(t, err, "the target can't be converted there")
				}
			})
		}
	}
}
