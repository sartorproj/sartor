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

const scaled = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
        - name: api
          resources:
            requests: {cpu: 400m, memory: 256Mi}
            limits: {cpu: 800m, memory: 512Mi}
        - name: proxy
          resources:
            requests: {cpu: 200m, memory: 128Mi}
            limits: {memory: 128Mi}
---
apiVersion: autoscaling.k8s.io/v1
kind: VerticalPodAutoscaler
metadata:
  name: api
spec:
  targetRef: {kind: Deployment, name: api}
  resourcePolicy:
    containerPolicies:
      - containerName: api
        minAllowed: {cpu: 300m, memory: 200Mi}
      - containerName: "*"
        minAllowed: {cpu: 150m}
---
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: api
spec:
  scaleTargetRef: {name: api}
  triggers:
    - type: cpu
      metricType: Utilization
      metadata: {value: "60"}
    - type: memory
      metricType: Utilization
      metadata: {value: "70", containerName: proxy}
    - type: cron
      metadata: {start: 0 8 * * *}
`

func both(cpu, memory string) *writer.ResourceValues {
	out := &writer.ResourceValues{}
	if cpu != "" {
		out.CPU = q(cpu)
	}
	if memory != "" {
		out.Memory = q(memory)
	}
	return out
}

func recorded(v *writer.ResourceValues) *autoscalingv1alpha1.ResourceValues {
	if v == nil {
		return nil
	}
	return &autoscalingv1alpha1.ResourceValues{CPU: v.CPU, Memory: v.Memory}
}

func recordFor(name string, requests, limits *writer.ResourceValues) autoscalingv1alpha1.ContainerResourcesRecord {
	return autoscalingv1alpha1.ContainerResourcesRecord{
		Name: name, ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Requests: recorded(requests), Limits: recorded(limits)},
	}
}

// openWith has an open pull request for content with updates.
func openWith(t *testing.T, content string, req Request, updates ...writer.ResourceUpdate) (*fake.Provider, Request) {
	t.Helper()
	p := fake.New("main", map[string]string{req.Path: content})
	req.Updates = updates
	result, err := Apply(t.Context(), p, req)
	require.NoError(t, err)
	require.NotNil(t, result.PR)
	req.Change = &autoscalingv1alpha1.ChangeRecord{PRNumber: result.PR.Number, State: provider.StateOpen}
	for _, u := range updates {
		req.Change.Written = append(req.Change.Written, recordFor(u.ContainerName, u.Requests, u.Limits))
		req.Change.Before = append(req.Change.Before, autoscalingv1alpha1.ContainerResourcesRecord{Name: u.ContainerName, ResourceRequirements: req.Live[u.ContainerName]})
	}
	return p, req
}

func describeAll(p Plan) string {
	lines := make([]string, 1, 1+len(p.Updates))
	lines[0] = "Changes:"
	value := func(v *writer.ResourceValues) string {
		text := "-"
		if v != nil && v.CPU != nil {
			text = v.CPU.String()
		}
		if v != nil && v.Memory != nil {
			return text + "/" + v.Memory.String()
		}
		return text + "/-"
	}
	for _, u := range p.Updates {
		lines = append(lines, fmt.Sprintf("%s %s %s", u.ContainerName, value(u.Requests), value(u.Limits)))
	}
	return strings.Join(lines, "\n")
}

// TestFix_LowersNothing adds a fix to a pull request that lowers values, and then has analyses that
// want other values there.
func TestFix_LowersNothing(t *testing.T) {
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
	req.Containers = []string{"api", "proxy"}
	req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{
		"api":   recordFor("", both("400m", "256Mi"), both("800m", "512Mi")).ResourceRequirements,
		"proxy": recordFor("", both("200m", "128Mi"), both("", "128Mi")).ResourceRequirements,
	}
	p, req := openWith(t, scaled, req,
		writer.ResourceUpdate{ContainerName: "api", Requests: both("100m", "100Mi"), Limits: both("200m", "200Mi")},
		writer.ResourceUpdate{ContainerName: "proxy", Requests: both("50m", "64Mi"), Limits: both("", "64Mi")})
	file := func() string {
		content, ok := p.File(req.Branch, "a.yaml")
		require.True(t, ok)
		return content
	}
	lowered := file()
	for _, want := range []string{"minAllowed: {cpu: 100m, memory: 100Mi}", "minAllowed: {cpu: 50m}", `value: "240"`, `value: "140"`} {
		require.Contains(t, lowered, want, lowered)
	}

	fix := req
	fix.Updates = []writer.ResourceUpdate{{ContainerName: "api", Limits: both("", "615Mi")}}
	fix.Raise = &Raise{Why: "An alert", Describe: describeAll}
	edits, err := previewEdits(t.Context(), p, fix, false)
	require.NoError(t, err)
	assert.Len(t, edits, 12, "whoever approves the fix sees all of it: %s", strings.Join(editLines(edits), "\n"))
	fix.Approved = edits
	result, err := Apply(t.Context(), p, fix)
	require.NoError(t, err)
	assert.Equal(t, strings.Replace(scaled, "memory: 512Mi", "memory: 615Mi", 1), file())
	assert.Contains(t, p.Body(1), "Changes:\napi -/- -/615Mi\n")
	assert.Contains(t, p.Body(1), "no longer lowers:**\n\n- the cpu limit of container api from 800m to 200m\n- the cpu request of container api from 400m to 100m\n")
	assert.Len(t, result.Shortfall.Restored, 7)

	Restore(req.Change, result.Shortfall.Restored)
	assert.Empty(t, req.Change.Written, "it changed nothing else")
	assert.Empty(t, req.Change.Before)
	req.Change.Written = []autoscalingv1alpha1.ContainerResourcesRecord{recordFor("api", nil, both("", "615Mi"))}
	req.Change.Before = []autoscalingv1alpha1.ContainerResourcesRecord{recordFor("api", both("400m", "256Mi"), both("800m", "512Mi"))}
	req.Change.Fix = &autoscalingv1alpha1.ChangeFix{Values: req.Change.Written}

	// An analysis wants less, with other bounds, and more for the other container.
	req.Describe = describeAll
	req.VPABounds = map[string]map[string]writer.VPABounds{"api": {"api": {MinAllowed: both("100m", "100Mi")}}}
	before, commits := file(), p.Commits()
	req.Updates = []writer.ResourceUpdate{
		{ContainerName: "api", Requests: both("100m", "100Mi"), Limits: both("200m", "200Mi")},
		{ContainerName: "proxy", Requests: both("50m", "128Mi"), Limits: both("", "128Mi")},
	}
	edits, err = previewEdits(t.Context(), p, req, false)
	require.NoError(t, err)
	assert.Empty(t, edits)
	result, err = Apply(t.Context(), p, req)
	require.NoError(t, err)
	assert.Equal(t, OutcomeUnchanged, result.Outcome)
	assert.True(t, result.OnlyRaised)
	assert.Empty(t, result.Raised)
	assert.Equal(t, commits, p.Commits())

	req.Updates[1].Requests, req.Updates[1].Limits = both("50m", "150Mi"), both("", "150Mi")
	result, err = Apply(t.Context(), p, req)
	require.NoError(t, err)
	before = strings.Replace(before, "{cpu: 200m, memory: 128Mi}", "{cpu: 200m, memory: 150Mi}", 1)
	assert.Equal(t, strings.Replace(before, "{memory: 128Mi}", "{memory: 150Mi}", 1), file())
	require.Len(t, result.Raised, 1)
	assert.Nil(t, result.Raised[0].Requests.CPU)
	assert.Contains(t, p.Body(1), "Changes:\napi -/- -/615Mi\nproxy -/150Mi -/150Mi")

	// Without the fix it is as ever.
	req.Change.Fix = nil
	result, err = Apply(t.Context(), p, req)
	require.NoError(t, err)
	assert.False(t, result.OnlyRaised)
	assert.Contains(t, file(), "cpu: 100m, memory: 100Mi")
}

// TestFix_Floor has other values in the base branch, live and in the open pull request with the fix.
func TestFix_Floor(t *testing.T) {
	const values = "api:\n  resources:\n    requests:\n      cpu: %s\n      memory: %s\n    limits:\n      cpu: %s\n      memory: %s\n"
	type four = [4]string // The cpu and memory request, and the cpu and memory limit.
	for name, tt := range map[string]struct {
		base, live, open, written, update, want four
		dropped                                 []string
	}{
		"less than in Git": {
			base: four{"100m", "32Mi", "1", "256Mi"}, live: four{"100m", "32Mi", "100m", "32Mi"}, open: four{"100m", "39Mi", "1", "256Mi"},
			written: four{"", "39Mi"}, update: four{"50m", "39Mi", "120m", "39Mi"}, want: four{"100m", "39Mi", "1", "256Mi"},
		},
		"less than live": {
			base: four{"100m", "32Mi", "100m", "32Mi"}, live: four{"2", "1Gi", "2", "1Gi"}, open: four{"100m", "32Mi", "100m", "32Mi"},
			update: four{"1", "512Mi", "1", "512Mi"}, want: four{"100m", "32Mi", "100m", "32Mi"},
		},
		"more than both": {
			base: four{"100m", "32Mi", "100m", "32Mi"}, live: four{"200m", "64Mi", "200m", "64Mi"}, open: four{"100m", "32Mi", "100m", "32Mi"},
			update: four{"300m", "128Mi", "300m", "128Mi"}, want: four{"300m", "128Mi", "300m", "128Mi"},
		},
		"a request above the limit in Git": {
			base: four{"100m", "32Mi", "100m", "32Mi"}, live: four{"100m", "32Mi", "400m", "512Mi"}, open: four{"100m", "32Mi", "100m", "32Mi"},
			update: four{"300m", "128Mi"}, want: four{"300m", "128Mi", "400m", "512Mi"},
		},
		"written lower before": {
			base: four{"100m", "32Mi", "1", "256Mi"}, live: four{"100m", "32Mi", "100m", "32Mi"}, open: four{"50m", "39Mi", "500m", "39Mi"},
			written: four{"50m", "39Mi", "500m", "39Mi"}, want: four{"100m", "39Mi", "1", "256Mi"},
		},
		"written lower than live": {
			base: four{"100m", "32Mi", "100m", "32Mi"}, live: four{"400m", "512Mi", "400m", "512Mi"}, open: four{"50m", "20Mi", "100m", "32Mi"},
			written: four{"50m", "20Mi"}, want: four{"400m", "512Mi", "400m", "512Mi"},
		},
		"lowered by somebody else": {
			base: four{"100m", "128Mi", "1", "256Mi"}, live: four{"100m", "128Mi", "1", "256Mi"}, open: four{"100m", "128Mi", "1", "200Mi"},
			written: four{"", "", "", "180Mi"}, want: four{"100m", "128Mi", "1", "200Mi"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			of := func(v four) (requests, limits *writer.ResourceValues) { return both(v[0], v[1]), both(v[2], v[3]) }
			text := func(v four) string { return fmt.Sprintf(values, v[0], v[1], v[2], v[3]) }
			req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
			requests, limits := of(tt.live)
			req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": recordFor("", requests, limits).ResourceRequirements}
			p, req := openWith(t, "api: {}\n", req, writer.ResourceUpdate{ContainerName: "api", Requests: both("1", "1Mi")})
			p.SetFile("main", "values.yaml", text(tt.base))
			p.SetFile(req.Branch, "values.yaml", text(tt.open))
			requests, limits = of(tt.written)
			req.Change.Written = []autoscalingv1alpha1.ContainerResourcesRecord{recordFor("api", requests, limits)}
			req.Change.Before = []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "api", ResourceRequirements: req.Live["api"]}}
			req.Change.Fix = &autoscalingv1alpha1.ChangeFix{}
			requests, limits = of(tt.update)
			req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Requests: requests, Limits: limits}}
			if tt.update == (four{}) {
				// Nothing is written but what is too low.
				result, err := CorrectOpen(t.Context(), p, req, describeAll)
				require.NoError(t, err)
				assert.Equal(t, tt.open != tt.want, result.CommitSHA != "")
			} else {
				edits, err := previewEdits(t.Context(), p, req, false)
				require.NoError(t, err)
				req.Approved = append([]FileEdit{}, edits...)
				_, err = Apply(t.Context(), p, req)
				require.NoError(t, err)
			}
			content, _ := p.File(req.Branch, "values.yaml")
			assert.Equal(t, text(tt.want), content)
		})
	}
}

// withoutBase has no files in the base branch.
type withoutBase struct{ *fake.Provider }

func (p withoutBase) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	if ref == "main" {
		return nil, provider.ErrNotFound
	}
	return p.Provider.GetFileContent(ctx, repository, path, ref)
}

// TestFix_BaseBranch has a base branch that can't be compared with.
func TestFix_BaseBranch(t *testing.T) {
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
	p, req := openWith(t, deployment+vpaForAPI, req, cpuUpdate("80m")...)
	req.Change.Fix = &autoscalingv1alpha1.ChangeFix{}
	req.Updates = cpuUpdate("90m")
	p.SetFile("main", "a.yaml", "a: [")
	_, err := Apply(t.Context(), p, req)
	require.ErrorContains(t, err, "a.yaml@main")
	_, err = CorrectOpen(t.Context(), p, req, describeAll)
	require.ErrorContains(t, err, "a.yaml@main")

	// The pull request adds the file, so only what is live counts.
	away := withoutBase{p}
	req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": recordFor("", both("85m", ""), nil).ResourceRequirements}
	_, err = Apply(t.Context(), away, req)
	require.NoError(t, err)
	content, _ := p.File(req.Branch, "a.yaml")
	assert.Contains(t, content, "cpu: 90m")
}

// TestFix_SharedValues has two containers with the same values in Git, which run with different ones.
func TestFix_SharedValues(t *testing.T) {
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
	req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{
		"api": recordFor("", both("300m", ""), nil).ResourceRequirements, "proxy": recordFor("", both("200m", ""), nil).ResourceRequirements,
	}
	p, req := openWith(t, "api:\n  resources:\n    requests:\n      cpu: 100m\n", req, cpuUpdate("50m")...)
	req.Updates = nil
	req.Change.Written = append(req.Change.Written, recordFor("proxy", both("50m", ""), nil))
	req.Change.Before = append(req.Change.Before, autoscalingv1alpha1.ContainerResourcesRecord{Name: "proxy", ResourceRequirements: req.Live["proxy"]})
	req.Change.Fix = &autoscalingv1alpha1.ChangeFix{}
	_, err := CorrectOpen(t.Context(), p, req, describeAll)
	require.NoError(t, err)
	content, _ := p.File(req.Branch, "values.yaml")
	assert.Contains(t, content, "cpu: 300m", "the highest of both")
}

// TestFix_LimitOfVPA has a request that somebody else lowered, and a limit that Sartor did.
func TestFix_LimitOfVPA(t *testing.T) {
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
	p, req := openWith(t, scaled, req, writer.ResourceUpdate{ContainerName: "api", Limits: both("", "300Mi")})
	content, _ := p.File(req.Branch, "a.yaml")
	edited := strings.Replace(content, "memory: 200Mi", "memory: 90Mi", 1)
	require.NotEqual(t, content, edited)
	p.SetFile(req.Branch, "a.yaml", edited)
	req.Updates, req.Change.Fix = nil, &autoscalingv1alpha1.ChangeFix{}
	_, err := CorrectOpen(t.Context(), p, req, describeAll)
	require.NoError(t, err)
	content, _ = p.File(req.Branch, "a.yaml")
	assert.Contains(t, content, "memory: 512Mi")
	assert.Contains(t, content, "memory: 90Mi", "a limit has nothing to do with it")
}

// TestFix_OfAnotherPullRequest has a record with a fix that isn't about the open pull request.
func TestFix_OfAnotherPullRequest(t *testing.T) {
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
	p, req := openWith(t, deployment, req, cpuUpdate("90m")...)
	req.Change.Fix, req.Change.PRNumber = &autoscalingv1alpha1.ChangeFix{}, 99
	req.Updates = cpuUpdate("80m")
	result, err := Apply(t.Context(), p, req)
	require.NoError(t, err)
	assert.False(t, result.OnlyRaised)
	content, _ := p.File(req.Branch, "a.yaml")
	assert.Contains(t, content, "cpu: 80m")
}

// TestFix_WithForecastTrigger has a trigger for the forecast that came into the pull request of a fix.
func TestFix_WithForecastTrigger(t *testing.T) {
	content := strings.Replace(scaled, `    - type: memory
      metricType: Utilization
      metadata: {value: "70", containerName: proxy}
`, "", 1)
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
	p, req := openWith(t, content, req, writer.ResourceUpdate{ContainerName: "api", Requests: both("100m", "")})
	trigger := req
	trigger.Trigger = &TriggerEdit{
		Kind: autoscalingv1alpha1.AutoscalerKindScaledObject, Name: "api", Trigger: "sartor-forecast",
		Change: writer.TriggerChange{URL: "http://sartor/forecast"}, New: true, CommitMessage: "trigger", Section: "The forecast.",
	}
	_, err := ApplyTrigger(t.Context(), p, trigger)
	require.NoError(t, err)

	req.Updates, req.Raise = []writer.ResourceUpdate{{ContainerName: "api", Limits: both("", "615Mi")}}, &Raise{Why: "An alert", Describe: describeAll}
	_, err = Apply(t.Context(), p, req)
	require.NoError(t, err)
	file, _ := p.File(req.Branch, "a.yaml")
	assert.Contains(t, file, "cpu: 400m")
	assert.Contains(t, file, "memory: 615Mi")
	assert.Contains(t, file, `value: "60"`, "as in Git, like the request")
	assert.Contains(t, file, "http://sartor/forecast")
	assert.Equal(t, "The forecast.", forecastSection(p.Body(1)))
}

func previewEdits(ctx context.Context, p provider.Provider, req Request, closing bool) ([]FileEdit, error) {
	out, err := Preview(ctx, p, req, closing)
	if err != nil {
		return nil, err
	}
	return out.Edits, nil
}

// TestFix_ReadsAnchors has a limit of 2Gi in Git that is written in different ways, and 512Mi live.
func TestFix_ReadsAnchors(t *testing.T) {
	const (
		raw = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  annotations: {size: &size 2Gi, limits: &limits {memory: 2Gi}, twice: &twice {<<: *limits}, all: &all {limits: {memory: 2Gi}}}
spec:
  template:
    spec:
      containers:
        - name: api
          resources: %s
`
		helm = `size: &size 2Gi
limits: &limits {memory: 2Gi}
twice: &twice {<<: *limits}
all: &all {limits: {memory: 2Gi}}
api:
  resources: %s
`
		flux = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: api
  annotations: {size: &size 2Gi, limits: &limits {memory: 2Gi}, twice: &twice {<<: *limits}, all: &all {limits: {memory: 2Gi}}}
spec:
  values:
    api:
      resources: %s
`
	)
	for name, resources := range map[string]string{
		"scalar":     "{requests: {memory: 100Mi}, limits: {memory: *size}}",
		"merge key":  "{requests: {memory: 100Mi}, limits: {<<: *limits}}",
		"list":       "{requests: {memory: 100Mi}, limits: {<<: [{cpu: 1}, *limits]}}",
		"twice":      "{requests: {memory: 100Mi}, limits: {<<: *twice}}",
		"mapping":    "{requests: {memory: 100Mi}, limits: *limits}",
		"one higher": "{<<: *all, requests: {memory: 100Mi}}",
	} {
		for kind, layout := range map[autoscalingv1alpha1.WriteBackType]string{
			autoscalingv1alpha1.WriteBackTypeRaw: raw, autoscalingv1alpha1.WriteBackTypeHelm: helm, autoscalingv1alpha1.WriteBackTypeFluxHelmRelease: flux,
		} {
			t.Run(name+" "+string(kind), func(t *testing.T) {
				path := ""
				if kind != autoscalingv1alpha1.WriteBackTypeRaw {
					path = "api.resources"
				}
				req := baseRequest(kind, "a.yaml", path)
				if kind == autoscalingv1alpha1.WriteBackTypeFluxHelmRelease {
					req.Flux = &autoscalingv1alpha1.FluxWriteBack{Name: "api"}
				}
				req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": recordFor("", both("", "100Mi"), both("", "512Mi")).ResourceRequirements}
				req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Requests: both("", "200Mi"), Limits: both("", "615Mi")}}
				req.Raise = &Raise{Why: "An alert", Describe: describeAll}
				p := fake.New("main", map[string]string{"a.yaml": fmt.Sprintf(layout, resources)})
				_, err := Apply(t.Context(), p, req)
				require.NoError(t, err)
				content, _ := p.File(req.Branch, "a.yaml")
				assert.Contains(t, content, "200Mi")
				assert.NotContains(t, content, "615Mi", content)
				assert.Contains(t, p.Body(1), "Changes:\napi -/200Mi -/-")
			})
		}
	}
}

// TestFix_Unreadable has values in Git that nobody can compare with.
func TestFix_Unreadable(t *testing.T) {
	const values = "api:\n  resources:\n    requests:\n      memory: 100Mi\n    limits:\n      memory: %s\n"
	fix := func(content string) error {
		req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
		req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Limits: both("", "615Mi")}}
		req.Raise = &Raise{Why: "An alert", Describe: describeAll}
		_, err := Apply(t.Context(), fake.New("main", map[string]string{"values.yaml": content}), req)
		return err
	}
	require.ErrorContains(t, fix(fmt.Sprintf(values, "2 GiB")), `values.yaml: the value of limits.memory is "2 GiB", which isn't a quantity`)
	require.ErrorContains(t, fix(fmt.Sprintf(values, "${MEMORY}")), "${MEMORY}")
	require.NoError(t, fix(fmt.Sprintf(values, "null")))

	// The value in the base branch is the one that can't be read.
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
	p, req := openWith(t, fmt.Sprintf(values, "512Mi"), req, writer.ResourceUpdate{ContainerName: "api", Limits: both("", "300Mi")})
	p.SetFile("main", "values.yaml", fmt.Sprintf(values, "2 GiB"))
	req.Change.Fix, req.Updates = &autoscalingv1alpha1.ChangeFix{}, nil
	_, err := CorrectOpen(t.Context(), p, req, describeAll)
	require.ErrorContains(t, err, "values.yaml@main: the value of limits.memory")
}

// TestFix_LimitOfRestoredRequest has a live request above the limit in Git, which Sartor left alone.
func TestFix_LimitOfRestoredRequest(t *testing.T) {
	const values = "api:\n  resources:\n    requests:\n      memory: %s\n    limits:\n      memory: %s\n"
	for name, tt := range map[string]struct {
		base, want string
		kept       bool
	}{
		"live is higher": {base: "800Mi", want: "950Mi", kept: true},
		"Git is higher":  {base: "1Gi", want: "1Gi"},
	} {
		t.Run(name, func(t *testing.T) {
			req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
			req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": recordFor("", both("", "850Mi"), both("", "950Mi")).ResourceRequirements}
			p, req := openWith(t, fmt.Sprintf(values, "450Mi", "800Mi"), req, writer.ResourceUpdate{ContainerName: "api", Requests: both("", "400Mi")})
			p.SetFile("main", "values.yaml", fmt.Sprintf(values, "450Mi", tt.base))
			req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Requests: both("100m", "")}}
			req.Raise = &Raise{Why: "An alert", Describe: describeAll}
			result, err := Apply(t.Context(), p, req)
			require.NoError(t, err)
			content, _ := p.File(req.Branch, "values.yaml")
			assert.Contains(t, content, "memory: 850Mi")
			assert.Contains(t, content, "memory: "+tt.want)
			limits := 0
			for _, v := range result.Shortfall.Restored {
				if v.low.limit {
					limits++
					assert.Equal(t, !tt.kept, v.inBase())
				}
			}
			assert.Equal(t, 1, limits)
		})
	}
}

// TestFix_CapsOfVPA has a VPA that an analysis gave a cap before the alert.
func TestFix_CapsOfVPA(t *testing.T) {
	own := "      - containerName: api\n        minAllowed: {cpu: 300m, memory: 200Mi}\n"
	for name, base := range map[string]string{"own policy": scaled, "policy for all": strings.Replace(scaled, own, "", 1)} {
		for kind, lowered := range map[string]writer.ResourceUpdate{
			"lowered request": {ContainerName: "api", Requests: both("100m", "100Mi")},
			"raised request":  {ContainerName: "api", Requests: both("", "300Mi")},
		} {
			t.Run(name+", "+kind, func(t *testing.T) {
				req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
				req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": recordFor("", both("400m", "256Mi"), both("800m", "512Mi")).ResourceRequirements}
				req.VPABounds = map[string]map[string]writer.VPABounds{"api": {"api": {MaxAllowed: both("", "200Mi")}}}
				p, req := openWith(t, base, req, lowered)
				content, _ := p.File(req.Branch, "a.yaml")
				require.Contains(t, content, "maxAllowed")
				req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Limits: both("", "615Mi")}}
				req.Raise = &Raise{Why: "An alert", Describe: describeAll}
				_, err := Apply(t.Context(), p, req)
				require.NoError(t, err)
				content, _ = p.File(req.Branch, "a.yaml")
				assert.NotContains(t, content, "maxAllowed", content)
				assert.Equal(t, strings.Count(base, "containerName: api\n"), strings.Count(content, "containerName: api\n"))

				// Somebody adds a cap after the fix, which stays.
				capped := strings.Replace(content, `containerName: "*"`, "containerName: proxy\n        maxAllowed: {memory: 1Gi}\n      - containerName: \"*\"", 1)
				p.SetFile(req.Branch, "a.yaml", capped)
				req.Change.Fix = &autoscalingv1alpha1.ChangeFix{}
				req.Change.Written = nil
				req.Updates = []writer.ResourceUpdate{{ContainerName: "proxy", Limits: both("", "200Mi")}}
				_, err = Apply(t.Context(), p, req)
				require.NoError(t, err)
				content, _ = p.File(req.Branch, "a.yaml")
				assert.Contains(t, content, "maxAllowed: {memory: 1Gi}")
			})
		}
	}
}

// TestFix_CapsWithFixBefore sets a request back in a pull request that had a fix already.
func TestFix_CapsWithFixBefore(t *testing.T) {
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
	req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": recordFor("", both("400m", "256Mi"), both("800m", "512Mi")).ResourceRequirements}
	req.VPABounds = map[string]map[string]writer.VPABounds{"api": {"api": {MaxAllowed: both("200m", "200Mi")}}}
	p, req := openWith(t, scaled, req, writer.ResourceUpdate{ContainerName: "api", Requests: both("100m", "100Mi")})
	content, _ := p.File(req.Branch, "a.yaml")
	require.Contains(t, content, "maxAllowed")
	p.SetFile(req.Branch, "a.yaml", strings.Replace(content, `containerName: "*"`, "containerName: proxy\n        maxAllowed: {memory: 1Gi}\n      - containerName: \"*\"", 1))
	req.Change.Fix = &autoscalingv1alpha1.ChangeFix{}
	req.Updates = []writer.ResourceUpdate{{ContainerName: "proxy", Limits: both("", "200Mi")}}
	req.Raise = &Raise{Why: "An alert", Describe: describeAll}
	_, err := Apply(t.Context(), p, req)
	require.NoError(t, err)
	content, _ = p.File(req.Branch, "a.yaml")
	assert.Equal(t, 1, strings.Count(content, "maxAllowed"), content)
	assert.Contains(t, content, "maxAllowed: {memory: 1Gi}", "somebody set that after the fix")
}

// TestFix_LimitOnlyLive adds a limit to Git that only the workload has.
func TestFix_LimitOnlyLive(t *testing.T) {
	const note = "Git has no memory limit for container `api`, but it runs with one of 512Mi. This pull request adds the limit to Git."
	for name, open := range map[string]bool{"new pull request": false, "open pull request": true} {
		t.Run(name, func(t *testing.T) {
			req := baseRequest(autoscalingv1alpha1.WriteBackTypeHelm, "values.yaml", "api.resources")
			req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": recordFor("", both("", "100Mi"), both("", "512Mi")).ResourceRequirements}
			const values = "api:\n  resources:\n    requests:\n      cpu: 100m\n      memory: 100Mi\n"
			p := fake.New("main", map[string]string{"values.yaml": values})
			if open {
				p, req = openWith(t, values, req, cpuUpdate("200m")...)
			}
			req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Limits: both("", "615Mi")}}
			req.Raise = &Raise{Why: "An alert", Describe: describeAll}
			_, err := Apply(t.Context(), p, req)
			require.NoError(t, err)
			assert.Contains(t, p.Body(1), note)
		})
	}
}

// TestFix_SharedAnchorElsewhere raises a value that something else in the file uses, which isn't a
// container of the request.
func TestFix_SharedAnchorElsewhere(t *testing.T) {
	const workload = "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: %s}\nspec: {template: {spec: {containers: [{name: %s, resources: %s}]%s}}}\n"
	const own, other = "{requests: {memory: &m 128Mi}, limits: {memory: 512Mi}}", "{requests: {memory: *m }, limits: {memory: LIMIT}}"
	for name, c := range map[string]struct {
		typ           autoscalingv1alpha1.WriteBackType
		content, path string
	}{
		"Helm values":    {autoscalingv1alpha1.WriteBackTypeHelm, "api: {resources: " + own + "}\nworker: {resources: " + other + "}\n", "api.resources"},
		"init container": {autoscalingv1alpha1.WriteBackTypeRaw, fmt.Sprintf(workload, "api", "api", own, ", initContainers: [{name: setup, resources: "+other+"}]"), ""},
		"a whole mapping": {autoscalingv1alpha1.WriteBackTypeHelm, "api: {resources: {requests: &r {memory: 128Mi}, limits: {memory: 512Mi}}}\n" +
			"worker: {resources: {requests: *r , limits: {memory: LIMIT}}}\n", "api.resources"},
	} {
		for what, tt := range map[string]struct {
			limit        string
			fix, stopped bool
		}{
			"too low":                      {"150Mi", true, true},
			"high enough":                  {"300Mi", true, false},
			"too low before":               {"100Mi", true, false},
			"too low for a normal request": {"150Mi", false, false},
		} {
			for _, open := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, open=%t", name, what, open), func(t *testing.T) {
					req := baseRequest(c.typ, "a.yaml", c.path)
					req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"api": recordFor("", both("", "128Mi"), both("", "512Mi")).ResourceRequirements}
					req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Requests: both("", "200Mi")}}
					if tt.fix {
						req.Raise = &Raise{Why: "An alert", Describe: describeAll}
					}
					p := fake.New("main", map[string]string{"a.yaml": strings.ReplaceAll(c.content, "LIMIT", tt.limit)})
					if open {
						first := req
						first.Raise, first.Updates = nil, []writer.ResourceUpdate{{ContainerName: "api", Requests: both("", "130Mi")}}
						_, err := Apply(t.Context(), p, first)
						require.NoError(t, err)
					}
					_, previewed := Preview(t.Context(), p, req, false)
					_, checked := Check(t.Context(), p, req)
					_, err := Apply(t.Context(), p, req)
					for _, err := range []error{previewed, checked, err} {
						if !tt.stopped {
							require.NoError(t, err)
							continue
						}
						require.ErrorContains(t, err, "a.yaml: the memory request of something else in the file would be above its limit")
						assert.NotContains(t, err.Error(), "worker", "not everybody may know it")
					}
				})
			}
		}
	}
}

// TestFix_SharedAnchor raises a value that another container uses, whose limit is lower than that.
func TestFix_SharedAnchor(t *testing.T) {
	const manifest = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  template:
    spec:
      containers:
        - name: api
          resources:
            requests: {cpu: 100m, memory: &memory 100Mi}
        - name: proxy
          resources:
            requests: {memory: *memory}
            limits: {memory: %s}
`
	for name, open := range map[string]bool{"new pull request": false, "open pull request": true} {
		t.Run(name, func(t *testing.T) {
			for limit, fits := range map[string]bool{"150Mi": false, "300Mi": true} {
				content := fmt.Sprintf(manifest, limit)
				req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "a.yaml", "")
				req.Containers = []string{"api", "proxy", "injected"}
				p := fake.New("main", map[string]string{"a.yaml": content})
				if open {
					p, req = openWith(t, content, req, cpuUpdate("200m")...)
				}
				req.Updates = []writer.ResourceUpdate{{ContainerName: "api", Requests: both("", "200Mi")}}
				req.Raise = &Raise{Why: "An alert", Describe: describeAll}
				_, previewed := Preview(t.Context(), p, req, false)
				_, err := Apply(t.Context(), p, req)
				if fits {
					require.NoError(t, previewed)
					require.NoError(t, err)
					continue
				}
				const want = "a.yaml: the memory request of container proxy would be 200Mi and above its limit of 150Mi"
				require.ErrorContains(t, previewed, want)
				require.ErrorContains(t, err, want)
			}
		})
	}
}
