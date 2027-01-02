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

package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
)

const (
	wbControllerNS = "sartor-system"
	wbAppNS        = "payments"
	wbValuesPath   = "apps/api/values.yaml"
	wbValues       = "api:\n  resources:\n    requests:\n      cpu: 100m # tuned\n      memory: 128Mi\n"
)

// countingClient records every Secret read so tests can assert none happened.
type countingClient struct {
	client.Client
	mu      sync.Mutex
	secrets []string
}

func (c *countingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Secret); ok {
		c.mu.Lock()
		c.secrets = append(c.secrets, key.String())
		c.mu.Unlock()
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *countingClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.SecretList); ok {
		return fmt.Errorf("listing Secrets is not allowed")
	}
	return c.Client.List(ctx, list, opts...)
}

type wbFixture struct {
	reconciler *TailoringReconciler
	reader     *countingClient
	git        *fakegit.Provider
	factoryN   int
	client     client.Client
}

func q(s string) *resource.Quantity {
	v := resource.MustParse(s)
	return &v
}

func wbScheme(t *testing.T) *runtime.Scheme {
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, autoscalingv1alpha1.AddToScheme(s))
	return s
}

func wbAtelier(promURL, secretNS string) *autoscalingv1alpha1.Atelier {
	return &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: autoscalingv1alpha1.AtelierSpec{
			Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: promURL},
			GitProvider: autoscalingv1alpha1.GitProviderConfig{
				Type:      autoscalingv1alpha1.GitProviderGitHub,
				SecretRef: corev1.SecretReference{Name: "github-token", Namespace: secretNS},
			},
			PRSettings: &autoscalingv1alpha1.PRSettingsConfig{BaseBranch: "main", BranchPrefix: "sartor/"},
		},
	}
}

func wbTailoring(recommendedCPU string) *autoscalingv1alpha1.Tailoring {
	return &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: wbAppNS},
		Spec: autoscalingv1alpha1.TailoringSpec{
			Target:        autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "api"},
			FitProfileRef: autoscalingv1alpha1.FitProfileRef{Name: "balanced"},
			WriteBack: autoscalingv1alpha1.WriteBackConfig{
				Repository:    "https://github.com/acme/gitops.git",
				Path:          wbValuesPath,
				Type:          autoscalingv1alpha1.WriteBackTypeHelm,
				HelmValuePath: "api.resources",
			},
		},
		Status: autoscalingv1alpha1.TailoringStatus{LastAnalysis: &autoscalingv1alpha1.AnalysisResult{
			AnalysisWindow: metav1.Duration{Duration: 168 * time.Hour},
			Containers: []autoscalingv1alpha1.ContainerRecommendation{{
				Name:        "api",
				Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: q(recommendedCPU)}},
			}},
		}},
	}
}

func wbLive() map[string]autoscalingv1alpha1.ResourceRequirements {
	return map[string]autoscalingv1alpha1.ResourceRequirements{
		"api": {Requests: &autoscalingv1alpha1.ResourceValues{CPU: q("100m"), Memory: q("128Mi")}},
	}
}

func newWBFixture(t *testing.T, enabled bool, atelier *autoscalingv1alpha1.Atelier, extra ...client.Object) *wbFixture {
	t.Helper()
	objs := make([]client.Object, 0, 4+len(extra))
	objs = append(objs,
		atelier,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "github-token", Namespace: wbControllerNS},
			Data:       map[string][]byte{"token": []byte("ghp_test")},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "github-token", Namespace: "kube-system"},
			Data:       map[string][]byte{"token": []byte("ghp_other_namespace")},
		},
		&autoscalingv1alpha1.FitProfile{
			ObjectMeta: metav1.ObjectMeta{Name: "balanced", Namespace: wbAppNS},
			Spec: autoscalingv1alpha1.FitProfileSpec{
				Strategy:   "percentile",
				Parameters: &runtime.RawExtension{Raw: []byte(`{"maxChangePercent": 50}`)},
			},
		},
	)
	objs = append(objs, extra...)
	c := fake.NewClientBuilder().WithScheme(wbScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&autoscalingv1alpha1.Tailoring{}).Build()

	f := &wbFixture{
		reader: &countingClient{Client: c},
		git:    fakegit.New("main", map[string]string{wbValuesPath: wbValues}),
		client: c,
	}
	f.reconciler = &TailoringReconciler{
		Client:              f.reader,
		Scheme:              c.Scheme(),
		ControllerNamespace: wbControllerNS,
		EnableGitWriteBack:  enabled,
		NewGitProvider: func(cfg provider.Config) (provider.Provider, error) {
			f.factoryN++
			if string(cfg.Secret["token"]) != "ghp_test" {
				return nil, fmt.Errorf("unexpected credentials")
			}
			return f.git, nil
		},
	}
	return f
}

func reason(t *autoscalingv1alpha1.Tailoring, condType string) string {
	if c := meta.FindStatusCondition(t.Status.Conditions, condType); c != nil {
		return c.Reason
	}
	return ""
}

// TestWriteBackNeverTouchesGit covers every guard that must keep the
// controller away from Git, including bypass attempts.
func TestWriteBackNeverTouchesGit(t *testing.T) {
	tests := []struct {
		name          string
		enabled       bool
		secretNS      string
		controllerNS  *string
		mutate        func(*autoscalingv1alpha1.Tailoring)
		wantReady     string
		wantPRCreated string
	}{
		{name: "flag off", enabled: false, wantReady: "Ready"},
		{name: "flag off and paused", enabled: false, mutate: func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Paused = true }, wantReady: "Paused"},
		{name: "paused with flag on", enabled: true, mutate: func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Paused = true }, wantReady: "Paused"},
		{name: "paused with an open PR in status", enabled: true, mutate: func(tl *autoscalingv1alpha1.Tailoring) {
			tl.Spec.Paused = true
			tl.Status.PRNumber, tl.Status.PRState = 7, autoscalingv1alpha1.PRStateOpen
		}, wantReady: "Paused"},
		{name: "missing helmValuePath", enabled: true, mutate: func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.WriteBack.HelmValuePath = "" },
			wantReady: ReasonWriteBackFailed, wantPRCreated: ReasonWriteBackFailed},
		{name: "secretRef in another namespace is not read", enabled: true, secretNS: "kube-system", wantPRCreated: ReasonWriteBackFailed},
		{name: "controller namespace unknown", enabled: true, controllerNS: ptrTo(""), wantPRCreated: ReasonWriteBackFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newWBFixture(t, tt.enabled, wbAtelier("http://unused", tt.secretNS))
			if tt.controllerNS != nil {
				f.reconciler.ControllerNamespace = *tt.controllerNS
			}
			tl := wbTailoring("150m")
			if tt.mutate != nil {
				tt.mutate(tl)
			}
			atelier := wbAtelier("http://unused", tt.secretNS)

			f.reconciler.reconcileGitOps(context.Background(), tl, atelier, wbLive(), logr.Discard())

			assert.Empty(t, f.reader.secrets, "no Secret may be read")
			assert.Zero(t, f.factoryN, "no Git provider may be created")
			assert.Empty(t, f.git.Calls, "no Git call may happen")
			if tt.wantReady != "" {
				assert.Equal(t, tt.wantReady, reason(tl, ConditionTypeReady))
			}
			if tt.wantPRCreated != "" {
				assert.Equal(t, tt.wantPRCreated, reason(tl, ConditionTypePRCreated))
			}
		})
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestWriteBackOpensOnePRAndUpdatesIt(t *testing.T) {
	for _, secretNS := range []string{wbControllerNS, ""} {
		t.Run("secretRef namespace "+secretNS, func(t *testing.T) {
			ctx := context.Background()
			atelier := wbAtelier("http://unused", secretNS)
			f := newWBFixture(t, true, atelier)
			tl := wbTailoring("130m")

			f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
			require.Equal(t, "Created", reason(tl, ConditionTypePRCreated))
			assert.Equal(t, []string{wbControllerNS + "/github-token"}, f.reader.secrets)
			assert.Equal(t, 1, tl.Status.PRNumber)
			assert.Equal(t, autoscalingv1alpha1.PRStateOpen, tl.Status.PRState)
			assert.Equal(t, "sartor/payments/api", tl.Status.BranchName)
			assert.NotNil(t, tl.Status.LastPRUpdateTime)
			content, _ := f.git.File("sartor/payments/api", wbValuesPath)
			assert.Equal(t, strings.Replace(wbValues, "cpu: 100m", "cpu: 130m", 1), content)

			// Rerun many times (e.g. after a lost status update): never a second PR.
			for i := 0; i < 3; i++ {
				f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
				assert.Equal(t, "Unchanged", reason(tl, ConditionTypePRCreated))
			}
			lost := wbTailoring("130m")
			f.reconciler.reconcileGitOps(ctx, lost, atelier, wbLive(), logr.Discard())
			assert.Equal(t, 1, lost.Status.PRNumber, "status lost: the open PR is found by branch")

			tl.Status.LastAnalysis.Containers[0].Recommended.Requests.CPU = q("140m")
			f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
			assert.Equal(t, "Updated", reason(tl, ConditionTypePRCreated))
			assert.Len(t, f.git.PullRequests(), 1)
			assert.Equal(t, 2, f.git.Commits())
			base, _ := f.git.File("main", wbValuesPath)
			assert.Equal(t, wbValues, base)
		})
	}
}

func TestWriteBackGuards(t *testing.T) {
	tests := []struct {
		name        string
		recommended string
		atelier     func(*autoscalingv1alpha1.Atelier)
		tailoring   func(*autoscalingv1alpha1.Tailoring)
		wantReady   string
		wantCPU     string
		wantBody    string
	}{
		{name: "maxChangePercent caps a 10x recommendation", recommended: "1", wantReady: "Ready", wantCPU: "cpu: 150m"},
		{name: "safety rail max applies after the cap", recommended: "1", wantReady: "Ready", wantCPU: "cpu: 120m",
			atelier: func(a *autoscalingv1alpha1.Atelier) {
				a.Spec.SafetyRails = &autoscalingv1alpha1.SafetyRailsConfig{MaxCPU: q("120m")}
			}},
		{name: "the LimitRange minimum applies after the cap", recommended: "1", wantReady: "Ready", wantCPU: "cpu: 200m",
			wantBody: "cpu request: Raised to the LimitRange minimum",
			tailoring: func(tl *autoscalingv1alpha1.Tailoring) {
				tl.Status.LastAnalysis.Explanation = &autoscalingv1alpha1.RecommendationExplanation{
					LimitRange: &autoscalingv1alpha1.LimitRangeConstraints{
						Names: []string{"example-limits"}, Min: &autoscalingv1alpha1.ResourceValues{CPU: q("200m")},
					},
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			atelier := wbAtelier("http://unused", wbControllerNS)
			if tt.atelier != nil {
				tt.atelier(atelier)
			}
			f := newWBFixture(t, true, atelier)
			tl := wbTailoring(tt.recommended)
			if tt.tailoring != nil {
				tt.tailoring(tl)
			}

			f.reconciler.reconcileGitOps(context.Background(), tl, atelier, wbLive(), logr.Discard())
			assert.Equal(t, tt.wantReady, reason(tl, ConditionTypeReady))
			content, _ := f.git.File("sartor/payments/api", wbValuesPath)
			assert.Contains(t, content, tt.wantCPU)
			if tt.wantBody != "" {
				prs := f.git.PullRequests()
				require.Len(t, prs, 1)
				assert.Contains(t, f.git.Body(prs[0].Number), tt.wantBody)
			}
		})
	}
}

// fakeContainerPrometheus answers every instant query with one sample per container.
func fakeContainerPrometheus(others ...string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if noHistory(w, r) {
			return
		}
		_ = r.ParseForm()
		value := "0.15"
		if strings.Contains(r.Form.Get("query"), "memory") {
			value = "134217728"
		}
		w.Header().Set("Content-Type", "application/json")
		samples := make([]string, 0, 1+len(others))
		for _, c := range append([]string{"api"}, others...) {
			samples = append(samples, fmt.Sprintf(`{"metric":{"container":"%s","pod":"api-7d9f8b6c5-abcde"},"value":[%d,"%s"]}`, c, time.Now().Unix(), value))
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[%s]}}`, strings.Join(samples, ","))
	}))
}

// TestReconcilePausedNeverReachesGit runs the full reconcile loop with Git
// write-back enabled and checks a paused Tailoring never reads the Git Secret
// or calls the Git provider, while an identical unpaused one does.
func TestReconcilePausedNeverReachesGit(t *testing.T) {
	for _, paused := range []bool{true, false} {
		t.Run(fmt.Sprintf("paused=%v", paused), func(t *testing.T) {
			prom := fakeContainerPrometheus()
			defer prom.Close()

			tl := wbTailoring("150m")
			tl.Status = autoscalingv1alpha1.TailoringStatus{}
			tl.Spec.Paused = paused
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: wbAppNS},
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "api",
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					}},
				}}}}},
			}
			f := newWBFixture(t, true, wbAtelier(prom.URL, wbControllerNS), tl, deploy)

			_, err := f.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tl)})
			require.NoError(t, err)

			got := &autoscalingv1alpha1.Tailoring{}
			require.NoError(t, f.client.Get(context.Background(), client.ObjectKeyFromObject(tl), got))
			require.NotNil(t, got.Status.LastAnalysis, "analysis still runs")

			if paused {
				assert.Equal(t, "Paused", reason(got, ConditionTypeReady))
				assert.Empty(t, f.reader.secrets)
				assert.Zero(t, f.factoryN)
				assert.Empty(t, f.git.Calls)
				return
			}
			assert.Equal(t, "Created", reason(got, ConditionTypePRCreated))
			assert.Len(t, f.git.PullRequests(), 1)
		})
	}
}

// wbContainers returns an analysis and the live resources of a workload with
// the containers of recommended and, without a recommendation, unmeasured.
func wbContainers(tl *autoscalingv1alpha1.Tailoring, recommended map[string]string, unmeasured ...string) map[string]autoscalingv1alpha1.ResourceRequirements {
	live := map[string]autoscalingv1alpha1.ResourceRequirements{}
	tl.Status.LastAnalysis.Containers = nil
	for name, cpu := range recommended {
		live[name] = wbLive()["api"]
		tl.Status.LastAnalysis.Containers = append(tl.Status.LastAnalysis.Containers, autoscalingv1alpha1.ContainerRecommendation{
			Name:        name,
			Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: q(cpu)}},
		})
	}
	for _, name := range unmeasured {
		live[name] = autoscalingv1alpha1.ResourceRequirements{}
	}
	return live
}

// TestFluxWriteBack: the settings of spec.writeBack reach the file.
func TestFluxWriteBack(t *testing.T) {
	const release = `apiVersion: v1
kind: ConfigMap
metadata: {name: api-values, namespace: payments}
data:
  sizes.yaml: |
    resources: {requests: {cpu: 100m}}
    agent: {resources: {requests: {cpu: 100m}}}
`
	const kustomization = `apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: apps}
spec:
  patches:
  - target: {kind: Deployment, name: api}
    patch: |
      - {op: add, path: /spec/template/spec/containers/0/resources, value: {requests: {cpu: 100m}}}
---
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: other}
`
	t.Run("several containers in a ConfigMap", func(t *testing.T) {
		atelier := wbAtelier("http://unused", wbControllerNS)
		f := newWBFixture(t, true, atelier)
		f.git.SetFile("main", wbValuesPath, release)
		tl := wbTailoring("150m")
		wb := &tl.Spec.WriteBack
		wb.Type, wb.HelmValuePath = autoscalingv1alpha1.WriteBackTypeFluxHelmRelease, ""
		wb.Containers = []autoscalingv1alpha1.ContainerValuePath{{Name: "api", ValuePath: "resources"}, {Name: "agent", ValuePath: "agent.resources"}}
		wb.Flux = &autoscalingv1alpha1.FluxWriteBack{Namespace: "payments", ValuesConfigMap: &autoscalingv1alpha1.FluxValuesConfigMap{Name: "api-values", Key: "sizes.yaml"}}
		live := wbContainers(tl, map[string]string{"agent": "60m", "api": "150m"})

		f.reconciler.reconcileGitOps(context.Background(), tl, atelier, live, logr.Discard())
		require.Equal(t, "Ready", reason(tl, ConditionTypeReady), "%v", tl.Status.Conditions)
		content, _ := f.git.File("sartor/payments/api", wbValuesPath)
		assert.Equal(t, strings.NewReplacer("resources: {requests: {cpu: 100m}}\n", "resources: {requests: {cpu: 150m}}\n", "cpu: 100m}}}", "cpu: 60m}}}").Replace(release), content)
	})

	// The index in a JSON patch is only certain when the workload has one
	// container, and an excluded container counts.
	for name, tt := range map[string]struct {
		unmeasured []string
		inPlace    bool
	}{
		"one container":      {nil, true},
		"excluded container": {[]string{"agent"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			atelier := wbAtelier("http://unused", wbControllerNS)
			f := newWBFixture(t, true, atelier)
			f.git.SetFile("main", wbValuesPath, kustomization)
			tl := wbTailoring("150m")
			tl.Spec.ExcludeContainers = tt.unmeasured
			wb := &tl.Spec.WriteBack
			wb.Type, wb.HelmValuePath, wb.Flux = autoscalingv1alpha1.WriteBackTypeFluxKustomization, "", &autoscalingv1alpha1.FluxWriteBack{Name: "apps"}
			live := wbContainers(tl, map[string]string{"api": "150m"}, tt.unmeasured...)

			f.reconciler.reconcileGitOps(context.Background(), tl, atelier, live, logr.Discard())
			require.Equal(t, "Ready", reason(tl, ConditionTypeReady), "%v", tl.Status.Conditions)
			content, _ := f.git.File("sartor/payments/api", wbValuesPath)
			if tt.inPlace {
				assert.Equal(t, strings.Replace(kustomization, "100m", "150m", 1), content)
				return
			}
			assert.Contains(t, content, "{cpu: 100m}")
			assert.Contains(t, content, "cpu: 150m\n    target:\n      kind: Deployment\n      name: api\n      namespace: payments|default\n---\n")
			assert.Contains(t, f.git.PullRequests()[0].Body, "`payments|default`")
		})
	}
}

// TestHelmWriteBackNeedsOneContainer: helmValuePath holds the values of one
// container, so Helm write-back is refused before Git is contacted unless
// exactly one container of the workload is left after excludeContainers.
func TestHelmWriteBackNeedsOneContainer(t *testing.T) {
	const refused = "the pods run agent, api; list the other containers in spec.excludeContainers"
	tests := []struct {
		name        string
		recommended map[string]string
		unmeasured  []string
		exclude     []string
		wantErr     string
		wantCPU     string
	}{
		{name: "single container", recommended: map[string]string{"api": "150m"}, wantCPU: "cpu: 150m"},
		{name: "two containers", recommended: map[string]string{"agent": "60m", "api": "150m"}, wantErr: refused},
		{name: "one recommendation but two containers", recommended: map[string]string{"api": "150m"}, unmeasured: []string{"agent"}, wantErr: refused},
		{name: "only the other container has a recommendation", recommended: map[string]string{"agent": "60m"}, unmeasured: []string{"api"}, wantErr: refused},
		{name: "the other container is excluded", recommended: map[string]string{"api": "150m"}, unmeasured: []string{"agent"},
			exclude: []string{"agent"}, wantCPU: "cpu: 150m"},
		{name: "excluded since the last analysis", recommended: map[string]string{"agent": "60m", "api": "150m"},
			exclude: []string{"agent"}, wantCPU: "cpu: 150m"},
		{name: "two containers left after an exclusion", recommended: map[string]string{"agent": "60m", "api": "150m"},
			unmeasured: []string{"log-agent"}, exclude: []string{"log-agent"}, wantErr: refused},
	}
	for _, source := range []WorkloadSource{WorkloadSourceKubernetes, WorkloadSourceMetrics} {
		for _, tt := range tests {
			t.Run(string(source)+"/"+tt.name, func(t *testing.T) {
				atelier := wbAtelier("http://unused", wbControllerNS)
				f := newWBFixture(t, true, atelier)
				f.reconciler.WorkloadSource = source
				tl := wbTailoring("150m")
				tl.Spec.ExcludeContainers = tt.exclude
				live := wbContainers(tl, tt.recommended, tt.unmeasured...)

				f.reconciler.reconcileGitOps(context.Background(), tl, atelier, live, logr.Discard())

				content, _ := f.git.File("sartor/payments/api", wbValuesPath)
				if tt.wantErr == "" {
					assert.Equal(t, "Ready", reason(tl, ConditionTypeReady))
					assert.Contains(t, content, tt.wantCPU)
					return
				}
				assert.Empty(t, content, "nothing may be written")
				assert.Empty(t, f.git.Calls, "no Git call may happen")
				assert.Empty(t, f.reader.secrets, "no Secret may be read")
				for _, condType := range []string{ConditionTypeReady, ConditionTypePRCreated} {
					c := meta.FindStatusCondition(tl.Status.Conditions, condType)
					require.NotNil(t, c, condType)
					assert.Equal(t, ReasonWriteBackFailed, c.Reason)
					assert.Contains(t, c.Message, tt.wantErr)
				}
			})
		}
	}
}

// TestHelmWriteBackIgnoresContainersOutsideTheWorkload: usage history can
// name containers that are not in the pod template (injected or renamed); they
// are never written and do not block the write-back.
func TestHelmWriteBackIgnoresContainersOutsideTheWorkload(t *testing.T) {
	atelier := wbAtelier("http://unused", wbControllerNS)
	f := newWBFixture(t, true, atelier)
	tl := wbTailoring("150m")
	wbContainers(tl, map[string]string{"api": "150m", "agent": "60m"})

	f.reconciler.reconcileGitOps(context.Background(), tl, atelier, wbLive(), logr.Discard())

	assert.Equal(t, "Created", reason(tl, ConditionTypePRCreated))
	content, _ := f.git.File("sartor/payments/api", wbValuesPath)
	assert.Contains(t, content, "cpu: 150m")
}

// TestReconcileHelmWithUnmeasuredContainer runs the full reconcile loop on a
// workload whose second container reports no usage: the analysis has one
// recommendation, but the write-back must still see two containers.
func TestReconcileHelmWithUnmeasuredContainer(t *testing.T) {
	for _, exclude := range [][]string{nil, {"agent"}} {
		t.Run(fmt.Sprintf("exclude=%v", exclude), func(t *testing.T) {
			prom := fakeContainerPrometheus()
			defer prom.Close()

			tl := wbTailoring("150m")
			tl.Status = autoscalingv1alpha1.TailoringStatus{}
			tl.Spec.ExcludeContainers = exclude
			deploy := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: wbAppNS},
				Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
					{Name: "agent"},
					{Name: "api", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("100m"),
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					}}},
				}}}},
			}
			f := newWBFixture(t, true, wbAtelier(prom.URL, wbControllerNS), tl, deploy)

			_, err := f.reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tl)})
			require.NoError(t, err)

			got := &autoscalingv1alpha1.Tailoring{}
			require.NoError(t, f.client.Get(context.Background(), client.ObjectKeyFromObject(tl), got))
			require.NotNil(t, got.Status.LastAnalysis)
			require.Len(t, got.Status.LastAnalysis.Containers, 1, "only one container has a recommendation")
			if exclude == nil {
				assert.Equal(t, ReasonWriteBackFailed, reason(got, ConditionTypePRCreated))
				assert.Empty(t, f.git.Calls)
				return
			}
			assert.Equal(t, "Created", reason(got, ConditionTypePRCreated))
			assert.Len(t, f.git.PullRequests(), 1)
		})
	}
}
