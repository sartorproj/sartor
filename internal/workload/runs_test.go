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

package workload

import (
	"fmt"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	metricsapi "github.com/sartorproj/sartor/internal/metrics"
)

// createRuns adds a resource with the pod template of a Job.
func createRuns(t *testing.T, r Reader, apiVersion, kind, name, metadata, spec string) {
	t.Helper()
	const job = "template: {spec: {containers: [{name: app, resources: {requests: {cpu: 1}}}]}}"
	switch kind {
	case "CronJob":
		spec += "jobTemplate: {spec: {" + job + "}}"
	case "ScaledJob":
		spec += "jobTargetRef: {" + job + "}"
	default:
		spec += job
	}
	manifest := fmt.Sprintf("{apiVersion: %s, kind: %s, metadata: {name: %s, namespace: apps, uid: %s%s}, spec: {%s}}", apiVersion, kind, name, name, metadata, spec)
	u := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal([]byte(manifest), &u.Object), manifest)
	require.NoError(t, r.Reader.(client.Client).Create(t.Context(), u))
}

func TestResolve_Runs(t *testing.T) {
	for name, tt := range map[string]struct {
		apiVersion, kind, metadata, spec string
		suspended, once                  bool
	}{
		"cronjob":              {apiVersion: "batch/v1", kind: "CronJob"},
		"suspended-cronjob":    {apiVersion: "batch/v1", kind: "CronJob", spec: "suspend: true, ", suspended: true},
		"scaledjob":            {apiVersion: "keda.sh/v1alpha1", kind: "ScaledJob"},
		"paused-scaledjob":     {apiVersion: "keda.sh/v1alpha1", kind: "ScaledJob", metadata: ", annotations: {autoscaling.keda.sh/paused: 'true'}", suspended: true},
		"not-paused-scaledjob": {apiVersion: "keda.sh/v1alpha1", kind: "ScaledJob", metadata: ", annotations: {autoscaling.keda.sh/paused: 'false'}"},
		"job":                  {apiVersion: "batch/v1", kind: "Job", once: true},
		"suspended-job":        {apiVersion: "batch/v1", kind: "Job", spec: "suspend: true, ", once: true, suspended: true},
		"helm-hook":            {apiVersion: "batch/v1", kind: "Job", metadata: ", annotations: {helm.sh/hook: post-install}"},
		"argocd-hook":          {apiVersion: "batch/v1", kind: "Job", metadata: ", annotations: {argocd.argoproj.io/hook: PreSync}"},
		"argocd-replace":       {apiVersion: "batch/v1", kind: "Job", metadata: ", annotations: {argocd.argoproj.io/sync-options: 'Force=true, Replace=true'}"},
		"argocd-only-replace":  {apiVersion: "batch/v1", kind: "Job", metadata: ", annotations: {argocd.argoproj.io/sync-options: Replace=true}", once: true},
		"flux-force":           {apiVersion: "batch/v1", kind: "Job", metadata: ", annotations: {kustomize.toolkit.fluxcd.io/force: Enabled}"},
	} {
		t.Run(name, func(t *testing.T) {
			r := operatorReader(t, "")
			createRuns(t, r, tt.apiVersion, tt.kind, name, tt.metadata, tt.spec)
			group := "batch"
			if tt.kind == "ScaledJob" {
				group = "keda.sh"
			}
			target := resolve(t, r, identity(group, tt.kind, name, ""))
			assert.Equal(t, tt.suspended, target.Suspended)
			assert.Equal(t, tt.once, target.Once)
			assert.Nil(t, target.Replicas)
			assert.Equal(t, metricsapi.DefaultLastRuns, target.LastRuns())
			view, err := r.ReadTarget(t.Context(), nil, target, logr.Discard())
			require.NoError(t, err)
			assert.Equal(t, tt.suspended || tt.once, view.NoNewRuns)
			assert.Equal(t, "1", view.Current["app"].Requests.CPU.String())
		})
	}
	assert.Zero(t, resolve(t, operatorReader(t, ""), identity("rabbitmq.com", "RabbitmqCluster", "mq", "")).LastRuns())
	assert.Zero(t, resolve(t, operatorReader(t, ""), identity("apps", "Deployment", "web", "")).LastRuns())
}

func TestResolve_DeletedJob(t *testing.T) {
	_, err := operatorReader(t, "").Resolve(t.Context(), identity("batch", "Job", "import", ""))
	assert.ErrorIs(t, err, ErrNotFound)
	assert.ErrorContains(t, err, "Kubernetes deletes a Job with ttlSecondsAfterFinished some time after it ended")
	_, err = operatorReader(t, "").Resolve(t.Context(), identity("batch", "CronJob", "import", ""))
	assert.ErrorIs(t, err, ErrNotFound)
	assert.NotContains(t, err.Error(), "ttlSecondsAfterFinished")
}

func TestFindOwner_Jobs(t *testing.T) {
	r := operatorReader(t, "")
	owner := func(apiVersion, kind, name string) string {
		return fmt.Sprintf(", ownerReferences: [{apiVersion: %s, kind: %s, name: %s, uid: %s, controller: true}]", apiVersion, kind, name, name)
	}
	createRuns(t, r, "batch/v1", "CronJob", "nightly", "", "")
	createRuns(t, r, "keda.sh/v1alpha1", "ScaledJob", "worker", "", "")
	createRuns(t, r, "batch/v1", "Job", "nightly-29000000", owner("batch/v1", "CronJob", "nightly"), "")
	createRuns(t, r, "batch/v1", "Job", "worker-abcde", owner("keda.sh/v1alpha1", "ScaledJob", "worker"), "")
	createRuns(t, r, "batch/v1", "Job", "workflow-1", owner("example.com/v1", "Workflow", "workflow"), "")
	createRuns(t, r, "batch/v1", "Job", "import", "", "")
	for job, want := range map[string]*Owner{
		"nightly-29000000": {ID: identity("batch", "CronJob", "nightly", "")},
		"worker-abcde":     {ID: identity("keda.sh", "ScaledJob", "worker", "")},
		"workflow-1":       nil,
		"import":           nil,
	} {
		got, err := r.FindOwner(t.Context(), identity("batch", "Job", job, ""))
		require.NoError(t, err)
		assert.Equal(t, want, got, job)
	}
	got, err := r.FindOwner(t.Context(), identity("batch", "CronJob", "nightly", ""))
	require.NoError(t, err)
	assert.Nil(t, got)
}
