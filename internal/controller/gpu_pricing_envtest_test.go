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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

var _ = Describe("GPU prices of an Atelier", func() {
	create := func(name string, pricing *autoscalingv1alpha1.PricingConfig, opts ...client.CreateOption) error {
		return k8sClient.Create(ctx, &autoscalingv1alpha1.Atelier{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: autoscalingv1alpha1.AtelierSpec{
				Prometheus: autoscalingv1alpha1.PrometheusConfig{URL: "http://prometheus:9090"},
				GitProvider: autoscalingv1alpha1.GitProviderConfig{
					Type:      autoscalingv1alpha1.GitProviderGitHub,
					SecretRef: corev1.SecretReference{Name: "github-token", Namespace: "default"},
				},
				Pricing: pricing,
			},
		}, opts...)
	}
	gpus := func(modelAndPrice ...string) *autoscalingv1alpha1.PricingConfig {
		cfg := &autoscalingv1alpha1.PricingConfig{Provider: "aws"}
		for i := 0; i < len(modelAndPrice); i += 2 {
			cfg.GPUs = append(cfg.GPUs, autoscalingv1alpha1.GPUPrice{Model: modelAndPrice[i], PerHour: modelAndPrice[i+1]})
		}
		return cfg
	}

	It("Should validate them", func() {
		const name = "test-atelier-gpu"
		for _, valid := range [][]string{{"a100-80gb", "1.80", "l4", "0.4"}, {"a40", "0.000001"}, {"t4", "10"}} {
			Expect(create(name, gpus(valid...), client.DryRunAll)).Should(Succeed(), "%v", valid)
		}
		for _, invalid := range []struct {
			pricing []string
			message string
		}{
			{[]string{"l4", "0"}, "perHour must be above zero"},
			{[]string{"l4", "0.00"}, "perHour must be above zero"},
			{[]string{"l4", "-1"}, "spec.pricing.gpus[0].perHour"},
			{[]string{"l4", "1,80"}, "spec.pricing.gpus[0].perHour"},
			{[]string{"l4", "NaN"}, "spec.pricing.gpus[0].perHour"},
			{[]string{"l4", ""}, "spec.pricing.gpus[0].perHour"},
			{[]string{"", "1"}, "spec.pricing.gpus[0].model"},
			{[]string{"NVIDIA L4", "1"}, "spec.pricing.gpus[0].model"},
			{[]string{"l4", "1", "l4", "2"}, "Duplicate value"},
		} {
			Expect(create(name, gpus(invalid.pricing...), client.DryRunAll)).
				Should(MatchError(ContainSubstring(invalid.message)), "%v", invalid.pricing)
		}
	})

	It("Should leave an Atelier without them as it was", func() {
		const name = "test-atelier-no-gpu"
		for _, pricing := range []*autoscalingv1alpha1.PricingConfig{nil, {Provider: "aws", CPUPerCoreHour: "0.03"}} {
			Expect(create(name, pricing)).Should(Succeed())
			stored := &unstructured.Unstructured{}
			stored.SetGroupVersionKind(schema.GroupVersionKind{
				Group: autoscalingv1alpha1.GroupVersion.Group, Version: autoscalingv1alpha1.GroupVersion.Version, Kind: "Atelier",
			})
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, stored)).Should(Succeed())
			got, _, err := unstructured.NestedMap(stored.Object, "spec", "pricing")
			Expect(err).ShouldNot(HaveOccurred())
			if pricing == nil {
				Expect(got).Should(BeNil())
			} else {
				Expect(got).Should(Equal(map[string]any{"source": "static", "provider": "aws", "cpuPerCoreHour": "0.03"}))
			}
			Expect(k8sClient.Delete(ctx, stored)).Should(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &autoscalingv1alpha1.Atelier{}))
			}, "30s", "100ms").Should(BeTrue())
		}
	})
})
