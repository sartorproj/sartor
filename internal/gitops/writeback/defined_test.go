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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime/schema"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
	"github.com/sartorproj/sartor/internal/gitops/writer"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	definedPath = "db/cluster.yaml"

	elasticsearch = `apiVersion: elasticsearch.k8s.elastic.co/v1
kind: Elasticsearch
metadata:
  name: search
spec:
  nodeSets:
  - name: hot # fast disks
    count: 3
  - name: warm
    count: 2
`
	elasticsearchValues = `nodeSets:
- name: hot
  count: 3
- name: warm
  resources: {}
`
)

// definedRequest is a request for node set hot of an Elasticsearch, whose
// containers run with the operator's default memory.
func definedRequest(t *testing.T, typ autoscalingv1alpha1.WriteBackType, helmPath string) Request {
	t.Helper()
	r, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	req := baseRequest(typ, definedPath, helmPath)
	req.Target = Target{Kind: "Elasticsearch", Name: "search", Namespace: "default"}
	req.Workload = autoscalingv1alpha1.TargetIdentity{
		Group: "elasticsearch.k8s.elastic.co", Kind: "Elasticsearch", Namespace: "default", Name: "search", Component: "hot",
	}
	req.Definition = r.Lookup(schema.GroupKind{Group: req.Workload.Group, Kind: req.Workload.Kind})
	require.NotNil(t, req.Definition)
	req.Containers = []string{"elasticsearch"}
	req.Updates = []writer.ResourceUpdate{{ContainerName: "elasticsearch", Requests: &writer.ResourceValues{CPU: q("500m")}}}
	req.Live = map[string]autoscalingv1alpha1.ResourceRequirements{"elasticsearch": {
		Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("2Gi")}, Limits: &autoscalingv1alpha1.ResourceValues{Memory: q("2Gi")},
	}}
	req.Body = writer.GeneratePRDescriptionDetailed(nil, writer.PRDescriptionOptions{
		TargetGroup: req.Workload.Group, TargetKind: "Elasticsearch", TargetName: "search", Namespace: "default", Component: req.Workload.Component,
	})
	return req
}

func TestApplyDefined(t *testing.T) {
	const added = "resources:\n%s  requests:\n%s    cpu: 500m\n%s    memory: 2Gi\n%s  limits:\n%s    memory: 2Gi\n"
	resources := func(indent string) string { return strings.ReplaceAll(added, "%s", indent) }
	inPodTemplate := "    podTemplate:\n      spec:\n        containers:\n        - name: elasticsearch\n          " + resources("          ")
	for name, tt := range map[string]struct {
		typ      autoscalingv1alpha1.WriteBackType
		helmPath string
		file     string
		want     string
	}{
		"raw":       {autoscalingv1alpha1.WriteBackTypeRaw, "", elasticsearch, strings.Replace(elasticsearch, "    count: 3\n", "    count: 3\n"+inPodTemplate, 1)},
		"kustomize": {autoscalingv1alpha1.WriteBackTypeKustomize, "", elasticsearch, strings.Replace(elasticsearch, "    count: 3\n", "    count: 3\n"+inPodTemplate, 1)},
		"helm": {autoscalingv1alpha1.WriteBackTypeHelm, "nodeSets[name=hot].resources", elasticsearchValues,
			strings.Replace(elasticsearchValues, "  count: 3\n", "  count: 3\n  "+resources("  "), 1)},
		"helm, empty value": {autoscalingv1alpha1.WriteBackTypeHelm, "nodeSets[name=warm].resources", elasticsearchValues,
			strings.Replace(elasticsearchValues, "  resources: {}\n", "  "+resources("  "), 1)},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			p := fake.New("main", map[string]string{definedPath: tt.file})
			req := definedRequest(t, tt.typ, tt.helmPath)

			res, err := Apply(ctx, p, req)
			require.NoError(t, err)
			assert.Equal(t, OutcomeCreated, res.Outcome)
			content, _ := p.File(req.Branch, definedPath)
			assert.Equal(t, tt.want, content)
			assert.Contains(t, res.PR.Body, "keeps `requests.memory: 2Gi`, `limits.memory: 2Gi`, which it runs with now")
			assert.Contains(t, res.PR.Body, "`Elasticsearch.elasticsearch.k8s.elastic.co/search` in namespace `default`, component `hot`")

			again, err := Apply(ctx, p, req)
			require.NoError(t, err)
			assert.Equal(t, OutcomeUnchanged, again.Outcome)

			req.Updates[0].Requests.CPU = q("750m")
			res, err = Apply(ctx, p, req)
			require.NoError(t, err)
			assert.Equal(t, OutcomeUpdated, res.Outcome)
			content, _ = p.File(req.Branch, definedPath)
			assert.Equal(t, strings.Replace(tt.want, "cpu: 500m", "cpu: 750m", 1), content)
		})
	}
}

// The chart's own defaults stay when a kind has none from an operator.
func TestApplyDefined_HelmWithoutOperatorDefaults(t *testing.T) {
	r, err := targetkind.New(targetkind.Config{})
	require.NoError(t, err)
	p := fake.New("main", map[string]string{definedPath: "replicas: 2\n"})
	req := definedRequest(t, autoscalingv1alpha1.WriteBackTypeHelm, "resources")
	req.Definition = r.Lookup(schema.GroupKind{Group: "argoproj.io", Kind: "Rollout"})
	_, err = Apply(context.Background(), p, req)
	require.NoError(t, err)
	content, _ := p.File(req.Branch, definedPath)
	assert.Equal(t, "replicas: 2\nresources:\n  requests:\n    cpu: 500m\n", content)
}

func TestApplyDefined_Refused(t *testing.T) {
	p := fake.New("main", map[string]string{definedPath: elasticsearch})
	req := definedRequest(t, autoscalingv1alpha1.WriteBackTypeRaw, "")
	req.Workload.Component = "cold"
	_, err := Apply(context.Background(), p, req)
	assert.ErrorContains(t, err, `db/cluster.yaml: Elasticsearch search in the file has no component "cold": it has hot, warm`)

	p = fake.New("main", map[string]string{definedPath: elasticsearchValues})
	req = definedRequest(t, autoscalingv1alpha1.WriteBackTypeHelm, "nodeSets[name=cold].resources")
	_, err = Apply(context.Background(), p, req)
	assert.ErrorContains(t, err, "path not found: nodeSets[name=cold]")
	req.HelmValuePath = "nodeSets[0].resources"
	_, err = Apply(context.Background(), p, req)
	assert.ErrorContains(t, err, "is not a field name or field[name=x]")
	assert.Zero(t, p.Commits())
}

// An open pull request for one component must not get the values of another,
// also when no change record tells.
func TestApplyDefined_OtherComponent(t *testing.T) {
	ctx := context.Background()
	p := fake.New("main", map[string]string{definedPath: elasticsearch})
	req := definedRequest(t, autoscalingv1alpha1.WriteBackTypeRaw, "")
	opened, err := Apply(ctx, p, req)
	require.NoError(t, err)

	hot := req.Workload
	req.Workload.Component = "warm"
	_, err = Apply(ctx, p, req)
	require.ErrorIs(t, err, ErrOtherTarget)
	assert.ErrorContains(t, err, "component `hot`")

	req.Change = &autoscalingv1alpha1.ChangeRecord{PRNumber: opened.PR.Number, Target: &hot}
	_, err = Apply(ctx, p, req)
	require.ErrorIs(t, err, ErrOtherTarget)
	assert.ErrorContains(t, err, "Elasticsearch default/search (hot)")

	req.Workload.Component = "hot"
	_, err = Apply(ctx, p, req)
	require.NoError(t, err)
}

// The values an open pull request lowers are found and set back in the resource.
func TestCorrectOpenDefined(t *testing.T) {
	ctx := context.Background()
	p := fake.New("main", map[string]string{definedPath: elasticsearch})
	req := definedRequest(t, autoscalingv1alpha1.WriteBackTypeRaw, "")
	req.Updates[0] = writer.ResourceUpdate{ContainerName: "elasticsearch", Requests: &writer.ResourceValues{Memory: q("1Gi")}, Limits: &writer.ResourceValues{Memory: q("1Gi")}}
	opened, err := Apply(ctx, p, req)
	require.NoError(t, err)

	req.NoShrink = map[string]NoShrink{"elasticsearch": {Memory: "the container was OOM-killed"}}
	written := autoscalingv1alpha1.ResourceRequirements{
		Requests: &autoscalingv1alpha1.ResourceValues{Memory: q("1Gi")}, Limits: &autoscalingv1alpha1.ResourceValues{Memory: q("1Gi")},
	}
	req.Change = &autoscalingv1alpha1.ChangeRecord{
		PRNumber: opened.PR.Number, PRUrl: opened.PR.URL, Target: &req.Workload,
		Written: []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "elasticsearch", ResourceRequirements: written}},
	}
	res, err := CorrectOpen(ctx, p, req, func(Plan) string { return req.Body })
	require.NoError(t, err)
	assert.Len(t, res.Shortfall.Corrected, 2)
	content, _ := p.File(req.Branch, definedPath)
	assert.NotContains(t, content, "1Gi")
	assert.Equal(t, 2, strings.Count(content, "memory: 2Gi"))
}

// Pull requests of earlier versions name their target in this way.
func TestTargetTextOfBuiltInKinds(t *testing.T) {
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "x", "")
	req.Workload = autoscalingv1alpha1.TargetIdentity{Group: "apps", Kind: "Deployment", Namespace: "default", Name: "api"}
	assert.Equal(t, "`Deployment/api` in namespace `default`", writer.TargetText(req.TargetName()))
}

const withSidecar = `apiVersion: apps/v1
kind: Deployment
metadata: {name: api}
spec:
  template:
    spec:
      initContainers:
      - name: proxy
        restartPolicy: Always
      containers:
      - name: api
`

func TestApplyInitContainers(t *testing.T) {
	ctx := context.Background()
	proxy := writer.ResourceUpdate{ContainerName: "proxy", Requests: &writer.ResourceValues{CPU: q("50m")}}
	const resources = "        resources:\n          requests:\n            cpu: 50m\n"
	for name, tt := range map[string]struct {
		typ        autoscalingv1alpha1.WriteBackType
		file, want string
	}{
		"raw": {autoscalingv1alpha1.WriteBackTypeRaw, withSidecar, strings.Replace(withSidecar, "Always\n", "Always\n"+resources, 1)},
		"patch without it": {autoscalingv1alpha1.WriteBackTypeKustomize,
			strings.Replace(withSidecar, "      initContainers:\n      - name: proxy\n        restartPolicy: Always\n", "", 1),
			strings.Replace(withSidecar, "      initContainers:\n      - name: proxy\n        restartPolicy: Always\n", "", 1) + "      initContainers:\n      - name: proxy\n" + resources},
	} {
		t.Run(name, func(t *testing.T) {
			p := fake.New("main", map[string]string{"d.yaml": tt.file})
			req := baseRequest(tt.typ, "d.yaml", "")
			req.Containers, req.InitContainers, req.Updates = []string{"api", "proxy"}, []string{"proxy"}, []writer.ResourceUpdate{proxy}
			_, err := Apply(ctx, p, req)
			require.NoError(t, err)
			content, _ := p.File(req.Branch, "d.yaml")
			assert.Equal(t, tt.want, content)
		})
	}

	// Without being named as one, it is not touched.
	p := fake.New("main", map[string]string{"d.yaml": withSidecar})
	req := baseRequest(autoscalingv1alpha1.WriteBackTypeRaw, "d.yaml", "")
	req.Updates = []writer.ResourceUpdate{proxy}
	_, err := Apply(ctx, p, req)
	assert.ErrorContains(t, err, "container proxy not found")
}
