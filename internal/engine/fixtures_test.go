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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

const (
	wbControllerNS = "sartor-system"
	wbAppNS        = "payments"
	wbValuesPath   = "apps/api/values.yaml"

	mmTailoringNS = "apps"
	mmPath        = "deploy/web.yaml"
)

var prMergedAt = time.Date(2026, 3, 4, 10, 30, 0, 0, time.UTC)

func unitScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, appsv1.AddToScheme, batchv1.AddToScheme, autoscalingv1alpha1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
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

func q(s string) *resource.Quantity {
	v := resource.MustParse(s)
	return &v
}

func mmTailoring(name string, mutate ...func(*autoscalingv1alpha1.Tailoring)) *autoscalingv1alpha1.Tailoring {
	tl := &autoscalingv1alpha1.Tailoring{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: mmTailoringNS, UID: types.UID("uid-" + name)},
		Spec: autoscalingv1alpha1.TailoringSpec{
			Target:        autoscalingv1alpha1.TargetRef{Kind: "Deployment", Name: "web"},
			FitProfileRef: autoscalingv1alpha1.FitProfileRef{Name: "balanced"},
			WriteBack: autoscalingv1alpha1.WriteBackConfig{
				Repository: "https://github.com/acme/gitops.git",
				Path:       mmPath,
				Type:       autoscalingv1alpha1.WriteBackTypeRaw,
			},
		},
	}
	for _, m := range mutate {
		m(tl)
	}
	return tl
}

func condition(tl *autoscalingv1alpha1.Tailoring, condType string) *metav1.Condition {
	return meta.FindStatusCondition(tl.Status.Conditions, condType)
}

// fitProfile returns the FitProfile my-profile in namespace.
func fitProfile(namespace, strategyName, params string) *autoscalingv1alpha1.FitProfile {
	fp := &autoscalingv1alpha1.FitProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "my-profile", Namespace: namespace},
		Spec:       autoscalingv1alpha1.FitProfileSpec{Strategy: strategyName},
	}
	if params != "" {
		fp.Spec.Parameters = &runtime.RawExtension{Raw: []byte(params)}
	}
	return fp
}

func gitSecret(data map[string]string) *corev1.Secret {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "github-token", Namespace: wbControllerNS}, Data: map[string][]byte{}}
	for k, v := range data {
		s.Data[k] = []byte(v)
	}
	return s
}

func values(cpu, memory string) *autoscalingv1alpha1.ResourceValues {
	v := &autoscalingv1alpha1.ResourceValues{}
	if cpu != "" {
		v.CPU = q(cpu)
	}
	if memory != "" {
		v.Memory = q(memory)
	}
	return v
}

func containerValues(name string, requests, limits *autoscalingv1alpha1.ResourceValues) autoscalingv1alpha1.ContainerResourcesRecord {
	return autoscalingv1alpha1.ContainerResourcesRecord{
		Name: name, ResourceRequirements: autoscalingv1alpha1.ResourceRequirements{Requests: requests, Limits: limits},
	}
}

// assertChange compares records with quantities by value.
func assertChange(t *testing.T, want, got autoscalingv1alpha1.ChangeRecord) {
	t.Helper()
	flat := func(records []autoscalingv1alpha1.ContainerResourcesRecord) string {
		out := ""
		for _, r := range records {
			out += r.Name
			for _, v := range []*autoscalingv1alpha1.ResourceValues{r.Requests, r.Limits} {
				if v == nil {
					out += " -"
					continue
				}
				out += fmt.Sprintf(" cpu=%s,memory=%s", quantityString(v.CPU), quantityString(v.Memory))
			}
			out += "; "
		}
		return out
	}
	assert.Equal(t, flat(want.Before), flat(got.Before), "before")
	assert.Equal(t, flat(want.Written), flat(got.Written), "written")
	want.Before, want.Written, got.Before, got.Written = nil, nil, nil, nil
	assert.Equal(t, want, got)
}
