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

package apiv2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/sartorproj/sartor/api/openapi"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/alertlogs"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/server/auth"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
	"github.com/sartorproj/sartor/internal/webhook"
)

const (
	home    = "home"
	webPath = "/clusters/home/namespaces/apps/workloads/Deployment/web"
)

// newest is when the last analyses were.
var newest = time.Now().UTC().Truncate(time.Second)

// record writes the Tailorings to the database, as the server does in the
// background.
func record(t *testing.T, db *database.DB, objs ...client.Object) {
	t.Helper()
	_, err := db.Exec(t.Context(), "UPDATE jobs SET run_at = now()")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	job := history.NewRecorder(func(ctx context.Context) ([]autoscalingv1alpha1.Tailoring, error) {
		return store.Kubernetes{Client: fakeClient(objs...)}.Tailorings(ctx, store.Filter{})
	}, home, logr.Discard()).Job()
	run := job.Run
	job.Run = func(jobCtx context.Context, lease *jobs.Lease) error {
		defer cancel()
		assert.NoError(t, run(jobCtx, lease))
		return nil
	}
	jobs.NewRunner(db, logr.Discard()).Run(ctx, job)
}

func fakeClient(objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = autoscalingv1alpha1.AddToScheme(scheme)
	_ = clientgoscheme.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func serviceFor(objs ...client.Object) *service.Service { return serviceWith(fakeClient(objs...)) }

func serviceWith(c client.Client) *service.Service {
	return service.New(service.Options{Store: store.Kubernetes{Client: c}, Cluster: c})
}

// brokenClient can't list anything.
type brokenClient struct{ client.Client }

func (brokenClient) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("list failed")
}

// tester sends requests and checks every answer against the specification.
type tester struct {
	*testing.T
	http.Handler
	spec    *openapi3.T
	service *service.Service
	k8s     client.Client
	handler *handler
	// answered are the operations that succeeded.
	answered map[string]bool
}

func newTester(t *testing.T, o Options, objs ...client.Object) *tester {
	return newTesterFor(t, o, fakeClient(objs...))
}

func newTesterFor(t *testing.T, o Options, c client.Client) *tester {
	o.Service, o.Cluster, o.Version = serviceWith(c), home, "v1.2.3"
	keys := auth.Keys{}
	if o.Database != nil {
		keys.Database = apikey.NewStore(o.Database)
		o.Audit = audit.NewLog(o.Database, home, logr.Discard())
		if o.AlertLogs == nil {
			o.AlertLogs = alertlogs.New(alertlogs.Options{DB: o.Database, Log: logr.Discard()})
		}
		if o.Webhooks == nil {
			o.Webhooks = webhook.NewStore(o.Database, testSealer(t), webhook.Networks{})
		}
	}
	h := newHandler(o)
	h.listAge = 0 // so that changes show at once
	return &tester{T: t, Handler: auth.Middleware(keys, h.routes()), handler: h, spec: strictSpec(t), service: o.Service, k8s: c, answered: map[string]bool{}}
}

func testSealer(t *testing.T) *webhook.Sealer {
	sealer, err := webhook.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	require.NoError(t, err)
	return sealer
}

// strictSpec is the specification with nothing allowed that it doesn't mention.
func strictSpec(t *testing.T) *openapi3.T {
	t.Helper()
	spec, err := openapi3.NewLoader().LoadFromData(openapi.V2)
	require.NoError(t, err)
	require.NoError(t, spec.Validate(t.Context()))
	seen := map[*openapi3.Schema]bool{}
	for _, s := range spec.Components.Schemas {
		strict(s, seen)
	}
	return spec
}

func strict(ref *openapi3.SchemaRef, seen map[*openapi3.Schema]bool) {
	s := ref.Value
	if s == nil || seen[s] {
		return
	}
	seen[s] = true
	for _, part := range s.AllOf {
		strict(part, seen)
		s.Required = append(s.Required, part.Value.Required...)
		for name, property := range part.Value.Properties {
			if s.Properties == nil {
				s.Properties = openapi3.Schemas{}
			}
			s.Properties[name] = property
		}
	}
	s.AllOf = nil
	for _, property := range s.Properties {
		strict(property, seen)
	}
	if s.Items != nil {
		strict(s.Items, seen)
	}
	if s.AdditionalProperties.Has == nil && len(s.Properties) > 0 {
		s.AdditionalProperties.Has = ptr.To(false)
	}
}

func (t *tester) send(method, path string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	return t.sendBody(method, path, "", header...)
}

func (t *tester) sendBody(method, path, body string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, auth.PathV2+path, strings.NewReader(body))
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	t.ServeHTTP(rec, r)
	return rec
}

// operation returns the operation at a path.
func (t *tester) operation(method, path string) *openapi3.Operation {
	path, _, _ = strings.Cut(path, "?")
	want := strings.Split(path, "/")
	for template, item := range t.spec.Paths.Map() {
		parts := strings.Split(template, "/")
		matches := len(parts) == len(want)
		for i := 0; matches && i < len(parts); i++ {
			matches = strings.HasPrefix(parts[i], "{") || parts[i] == want[i]
		}
		if matches {
			return item.GetOperation(method)
		}
	}
	return nil
}

func (t *tester) check(schema *openapi3.SchemaRef, body []byte) {
	t.Helper()
	var decoded any
	require.NoError(t, json.Unmarshal(body, &decoded))
	assert.NoError(t, schema.Value.VisitJSON(decoded, openapi3.MultiErrors(), openapi3.EnableFormatValidation()), string(body))
}

// get decodes the answer into out, which loses what it had.
func (t *tester) get(path string, out any, header ...string) {
	t.Helper()
	reflect.ValueOf(out).Elem().SetZero()
	t.answer(http.MethodGet, path, t.send(http.MethodGet, path, header...), http.StatusOK, out)
}

// answer decodes an answer with a body into out.
func (t *tester) answer(method, path string, rec *httptest.ResponseRecorder, status int, out any) {
	t.Helper()
	require.Equal(t, status, rec.Code, "%s: %s", path, rec.Body.String())
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	op := t.operation(method, path)
	require.NotNil(t, op, path)
	t.check(op.Responses.Value(strconv.Itoa(status)).Value.Content.Get("application/json").Schema, rec.Body.Bytes())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), out))
	t.answered[op.OperationID] = true
}

func (t *tester) problem(path string, status int, code string, header ...string) auth.Problem {
	t.Helper()
	return t.problemOf(t.send(http.MethodGet, path, header...), path, status, code)
}

func (t *tester) problemOf(rec *httptest.ResponseRecorder, path string, status int, code string) auth.Problem {
	t.Helper()
	require.Equal(t, status, rec.Code, "%s: %s", path, rec.Body.String())
	assert.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"), path)
	t.check(t.spec.Components.Schemas["Problem"], rec.Body.Bytes())
	var p auth.Problem
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &p))
	assert.Equal(t, code, p.Code, path)
	assert.Equal(t, status, p.Status, path)
	return p
}

func requests(cpu, memory string) autoscalingv1alpha1.ResourceRequirements {
	return autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{
		CPU: ptr.To(resource.MustParse(cpu)), Memory: ptr.To(resource.MustParse(memory)),
	}}
}

// tailoring returns the Tailoring of a Deployment that was not analyzed yet.
func tailoring(cluster, namespace, name string) *autoscalingv1alpha1.Tailoring {
	return &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, CreationTimestamp: metav1.NewTime(newest.Add(-time.Hour))},
		Spec: autoscalingv1alpha1.TailoringSpec{
			Target:        autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: name, Cluster: cluster},
			FitProfileRef: autoscalingv1alpha1.FitProfileRef{Name: "balanced"},
			WriteBack:     autoscalingv1alpha1.WriteBackConfig{Type: autoscalingv1alpha1.WriteBackTypeRaw},
		},
	}
}

// analyzed returns a Tailoring of a Deployment with two pods that request one
// core and could do with cpu.
func analyzed(cluster, namespace, name, cpu string) *autoscalingv1alpha1.Tailoring {
	t := tailoring(cluster, namespace, name)
	target := t.TargetIdentity()
	t.Status.ObservedTarget = &target
	t.Status.LastAnalysis = &autoscalingv1alpha1.AnalysisResult{
		Timestamp: metav1.NewTime(newest), AnalysisWindow: metav1.Duration{Duration: 7 * 24 * time.Hour}, Replicas: ptr.To[int32](2),
		Containers: []autoscalingv1alpha1.ContainerRecommendation{{Name: "app", Current: requests("1", "1Gi"), Recommended: requests(cpu, "512Mi")}},
	}
	return t
}

// full is analyzed with everything that can be in a status.
func full() *autoscalingv1alpha1.Tailoring {
	t := analyzed("", "apps", "web", "250m")
	at := metav1.NewTime(newest)
	condition := func(kind string, status metav1.ConditionStatus) metav1.Condition {
		return metav1.Condition{Type: kind, Status: status, Reason: "Tested", Message: "It was tested.", LastTransitionTime: at}
	}
	s := &t.Status
	s.Conditions = []metav1.Condition{condition("Ready", metav1.ConditionFalse), condition("Analyzed", metav1.ConditionTrue), condition("TargetFound", metav1.ConditionTrue), condition(engine.ConditionTypeHigherInGit, metav1.ConditionTrue)}
	s.NextAnalysisTime, s.ConsecutiveFailures, s.Provisioning = &at, 1, autoscalingv1alpha1.ProvisioningOver
	s.LastAnalysis.Confidence = &autoscalingv1alpha1.AnalysisConfidence{
		Score: 80, Level: "high", Reasons: []autoscalingv1alpha1.ConfidenceReason{{Code: "ShortHistory", Message: "Only 5 days.", Impact: -20}},
	}
	container := &s.LastAnalysis.Containers[0]
	container.P95CPU, container.P99CPU = ptr.To(resource.MustParse("200m")), ptr.To(resource.MustParse("300m"))
	container.P95Memory, container.P99Memory = ptr.To(resource.MustParse("400Mi")), ptr.To(resource.MustParse("450Mi"))
	s.LastAnalysis.Confidence.Windows = []autoscalingv1alpha1.WindowUsage{{
		Window: metav1.Duration{Duration: 30 * 24 * time.Hour}, DataFrom: &at,
		Containers: []autoscalingv1alpha1.ContainerWindowUsage{{Name: "app", P95CPU: container.P99CPU}},
	}}
	s.LastAnalysis.Runs = &autoscalingv1alpha1.RunSummary{Considered: 5, Complete: 3, Failed: 1, From: &at}
	t.Spec.WriteBack = autoscalingv1alpha1.WriteBackConfig{
		Type: autoscalingv1alpha1.WriteBackTypeRaw, Repository: "https://user:hunter2@git.example/apps", Branch: "main", Path: "web.yaml",
	}
	s.LastAnalysis.Signals = []autoscalingv1alpha1.ContainerSignals{{
		Name: "app", CPUThrottledPercent: ptr.To[int32](3), OOMKills: ptr.To[int32](1), OOMKillsAtLeast: true, LastOOMKill: &at, Restarts: ptr.To[int32](1),
	}}
	s.LastAnalysis.Explanation = &autoscalingv1alpha1.RecommendationExplanation{
		Strategy: "Percentile",
		Containers: []autoscalingv1alpha1.ContainerExplanation{{
			Name: "app", Guards: []autoscalingv1alpha1.AppliedGuard{{Guard: "MaxDecrease", Resource: "cpu", Clamped: true, Message: "At most half."}},
			Warnings: []string{"Lower the heap too."},
		}},
	}
	s.Autoscalers = []autoscalingv1alpha1.DetectedAutoscaler{{Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", MaxReplicas: ptr.To[int32](5)}}
	s.Scaling = &autoscalingv1alpha1.ScalingSummary{Reason: "The HPA scales on cpu.", Conflicts: []autoscalingv1alpha1.ScalingConflict{{}}}
	s.Scaling.Conversion = &autoscalingv1alpha1.TargetConversion{
		UtilizationTargets: autoscalingv1alpha1.UtilizationTargetsKeep, CPURequestFloor: autoscalingv1alpha1.CPURequestFloorScalingPoint, Message: "Only shown.",
		Targets: []autoscalingv1alpha1.ConversionTarget{{
			Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", Resource: "cpu", State: autoscalingv1alpha1.TargetConvertible,
			Before: autoscalingv1alpha1.TargetValue{AverageUtilization: ptr.To[int32](70)}, RequestBase: ptr.To(resource.MustParse("1")),
			After: &autoscalingv1alpha1.TargetValue{AverageValue: ptr.To(resource.MustParse("700m"))},
		}, {
			Kind: autoscalingv1alpha1.AutoscalerKindHPA, Name: "web", Resource: "memory", Container: "app", State: autoscalingv1alpha1.TargetWaiting,
			Before: autoscalingv1alpha1.TargetValue{AverageUtilization: ptr.To[int32](80)}, Reason: "NoRunningPods", Message: "No pod runs.",
		}},
		Containers: []autoscalingv1alpha1.ConversionContainer{{Name: "app", Recommended: autoscalingv1alpha1.ResourceRequirements{Requests: &autoscalingv1alpha1.ResourceValues{CPU: ptr.To(resource.MustParse("700m"))}}}},
	}
	s.ProfileRecommendation = &autoscalingv1alpha1.ProfileRecommendation{Pattern: "steady", Strategy: "Percentile", Confidence: 90, EvaluatedAt: at}
	s.GitOps = &autoscalingv1alpha1.GitOpsStatus{
		Owners:   []autoscalingv1alpha1.GitOpsOwner{{Tool: "flux", Kind: "Kustomization", Namespace: "flux-system", Name: "apps", Ready: ptr.To(true)}},
		Warnings: []autoscalingv1alpha1.GitOpsWarning{{Reason: "Suspended", Message: "It is suspended."}}, Note: "Not all could be read.",
	}
	s.PRState, s.PRNumber, s.PRUrl, s.BranchName = "open", 3, pullRequest(3), "sartor/web"
	s.Changes = []autoscalingv1alpha1.ChangeRecord{change(3, "open", 1), change(2, "merged", 2), change(1, "closed", 3)}
	s.Changes[1].Baseline, s.Changes[1].BaselineWindow = s.LastAnalysis.Signals, &metav1.Duration{Duration: 168 * time.Hour}
	s.Changes[1].Autoscaling = &autoscalingv1alpha1.ChangeAutoscaling{Path: "hpa.yaml", Targets: s.Scaling.Conversion.Targets[:1], LiveAt: &at}
	s.Changes[1].Verification = &autoscalingv1alpha1.ChangeVerification{Phase: autoscalingv1alpha1.VerificationVerified, CheckedAt: &at}
	s.RecommendationHistory = []autoscalingv1alpha1.RecommendationPoint{point(2, 300), point(1, 250)}
	return t
}

func pullRequest(number int) string { return fmt.Sprintf("https://example.com/pull/%d", number) }

// change was opened so many days ago.
func change(number int, state string, days int) autoscalingv1alpha1.ChangeRecord {
	c := autoscalingv1alpha1.ChangeRecord{
		Provider: "github", PRNumber: number, PRUrl: pullRequest(number), State: state,
		CreatedAt: metav1.NewTime(newest.AddDate(0, 0, -days)), Replicas: ptr.To[int32](2),
		Before:  []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: requests("2", "2Gi")}},
		Written: []autoscalingv1alpha1.ContainerResourcesRecord{{Name: "app", ResourceRequirements: requests("1", "1Gi")}},
	}
	if state == "merged" {
		c.MergedAt = ptr.To(metav1.NewTime(c.CreatedAt.Add(time.Hour)))
		c.RolledOutAt, c.MergeCommitSHA = c.MergedAt, "0123456789abcdef0123456789abcdef01234567"
	}
	return c
}

func point(days int, milli int64) autoscalingv1alpha1.RecommendationPoint {
	return autoscalingv1alpha1.RecommendationPoint{
		Time: metav1.NewTime(newest.AddDate(0, 0, -days)), Replicas: ptr.To[int32](2), CPURequestMilli: &milli, MemoryRequestMiB: ptr.To[int64](512),
	}
}

// prometheus answers everything with a value for each step.
func prometheus(t *testing.T) *autoscalingv1alpha1.Atelier {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/query") {
			usage := "0.5"
			if r.FormValue("query") == "vector(1)" {
				usage = "1"
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"container":"app"},"value":[0,%q]}]}}`, usage)
			return
		}
		start, step, end := 0.0, 1.0, 0.0
		_, _ = fmt.Sscan(r.FormValue("start"), &start)
		_, _ = fmt.Sscan(r.FormValue("step"), &step)
		_, _ = fmt.Sscan(r.FormValue("end"), &end)
		var values []string
		for at, i := start, 0; at <= end; at, i = at+step, i+1 {
			values = append(values, fmt.Sprintf(`[%f,"0.%d"]`, at, 1+i%7))
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"container":"app"},"values":[%s]}]}}`, strings.Join(values, ","))
	}))
	t.Cleanup(srv.Close)
	return &autoscalingv1alpha1.Atelier{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: autoscalingv1alpha1.AtelierSpec{
			Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: srv.URL},
			Pricing:    &autoscalingv1alpha1.PricingConfig{Provider: "aws", Region: "us-east-1"},
		},
	}
}

func names(items []Workload) (out []string) {
	for _, w := range items {
		out = append(out, w.Cluster+"/"+w.Namespace+"/"+w.Name)
	}
	return out
}

func numbers(items []Change) (out []int) {
	for _, c := range items {
		out = append(out, *c.Number)
	}
	return out
}
