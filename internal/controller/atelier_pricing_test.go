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
	"net/http"
	"net/http/httptest"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// requireCondition checks a condition; an empty status means it is absent.
func requireCondition(
	t *testing.T, a *autoscalingv1alpha1.Atelier, conditionType string, status metav1.ConditionStatus, message string,
) {
	t.Helper()
	c := meta.FindStatusCondition(a.Status.Conditions, conditionType)
	switch {
	case c == nil && status == "":
	case c == nil:
		t.Fatalf("condition %s is missing", conditionType)
	case c.Status != status || c.Message != message:
		t.Fatalf("condition %s = %s %q, want %s %q", conditionType, c.Status, c.Message, status, message)
	}
}

func TestUpdateOpenCostStatus(t *testing.T) {
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	defer server.Close()
	r := &AtelierReconciler{}
	a := &autoscalingv1alpha1.Atelier{}

	r.updateOpenCostStatus(context.Background(), a)
	requireCondition(t, a, ConditionTypeOpenCostConnected, "", "")

	a.Spec.OpenCost = &autoscalingv1alpha1.OpenCostConfig{Enabled: true, URL: server.URL}
	r.updateOpenCostStatus(context.Background(), a)
	if !a.Status.OpenCostConnected || a.Status.LastOpenCostCheck == nil {
		t.Fatalf("status = %+v, want connected with a check time", a.Status)
	}
	requireCondition(t, a, ConditionTypeOpenCostConnected, metav1.ConditionTrue, "OpenCost connection successful")

	status = http.StatusBadGateway
	r.updateOpenCostStatus(context.Background(), a)
	if a.Status.OpenCostConnected {
		t.Fatal("OpenCost is reported as connected although it answers 502")
	}
	requireCondition(t, a, ConditionTypeOpenCostConnected, metav1.ConditionFalse,
		"Failed to connect to OpenCost: OpenCost returned status 502")

	a.Spec.OpenCost.URL = ""
	r.updateOpenCostStatus(context.Background(), a)
	requireCondition(t, a, ConditionTypeOpenCostConnected, metav1.ConditionFalse,
		"Failed to connect to OpenCost: opencost URL is required")

	a.Spec.OpenCost.Enabled = false
	r.updateOpenCostStatus(context.Background(), a)
	requireCondition(t, a, ConditionTypeOpenCostConnected, "", "")
	if a.Status.LastOpenCostCheck != nil {
		t.Fatal("a disabled integration keeps its last check time")
	}
}

func TestUpdatePricingStatus(t *testing.T) {
	r := &AtelierReconciler{}
	gpus := func(modelAndPrice ...string) (out []autoscalingv1alpha1.GPUPrice) {
		for i := 0; i < len(modelAndPrice); i += 2 {
			out = append(out, autoscalingv1alpha1.GPUPrice{Model: modelAndPrice[i], PerHour: modelAndPrice[i+1]})
		}
		return out
	}
	openCost := &autoscalingv1alpha1.OpenCostConfig{Enabled: true, URL: "http://opencost.example:9003"}
	tests := []struct {
		name     string
		pricing  *autoscalingv1alpha1.PricingConfig
		openCost *autoscalingv1alpha1.OpenCostConfig
		status   metav1.ConditionStatus
		message  string
	}{
		{name: "not configured"},
		{name: "static", pricing: &autoscalingv1alpha1.PricingConfig{Provider: "aws"},
			status: metav1.ConditionTrue, message: "Savings are priced with source static (aws, us-east-1)"},
		{name: "opencost", pricing: &autoscalingv1alpha1.PricingConfig{Source: "opencost"}, openCost: openCost,
			status: metav1.ConditionTrue, message: "Savings are priced with source opencost"},
		{name: "opencost not configured", pricing: &autoscalingv1alpha1.PricingConfig{Source: "opencost", Provider: "aws"},
			status:  metav1.ConditionFalse,
			message: "OpenCost prices are not available: spec.opencost needs enabled: true and a url"},
		{name: "one price", pricing: &autoscalingv1alpha1.PricingConfig{MemoryPerGiBHour: "0.004"},
			status:  metav1.ConditionFalse,
			message: "CPU has no price: set provider or cpuPerCoreHour in spec.pricing of the Atelier"},
		{name: "GPU prices", pricing: &autoscalingv1alpha1.PricingConfig{Provider: "aws", GPUs: gpus("l4", "0.4")},
			status: metav1.ConditionTrue, message: "Savings are priced with source static (aws, us-east-1)"},
		{name: "unknown GPU model", pricing: &autoscalingv1alpha1.PricingConfig{Provider: "aws", GPUs: gpus("a40", "0.9")},
			status: metav1.ConditionTrue, message: "Savings are priced with source static (aws, us-east-1); " +
				"spec.pricing.gpus: the model a40 is not known, so its price is only used for GPUs with that name"},
		{name: "unusable GPU price", pricing: &autoscalingv1alpha1.PricingConfig{Provider: "aws", GPUs: gpus("l4", "0.0")},
			status:  metav1.ConditionFalse,
			message: `spec.pricing.gpus: "0.0" is not a price above zero for l4, so it is not used`},
		{name: "unusable GPU and no CPU price", status: metav1.ConditionFalse,
			pricing: &autoscalingv1alpha1.PricingConfig{MemoryPerGiBHour: "0.004", GPUs: gpus("l4", "0.4", "L4", "0.5")},
			message: "CPU has no price: set provider or cpuPerCoreHour in spec.pricing of the Atelier; " +
				"spec.pricing.gpus: l4 has more than one price, so none is used"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &autoscalingv1alpha1.Atelier{}
			a.Spec.Pricing, a.Spec.OpenCost = tt.pricing, tt.openCost
			r.updatePricingStatus(a)
			requireCondition(t, a, ConditionTypePricingValid, tt.status, tt.message)

			a.Spec.Pricing = nil
			r.updatePricingStatus(a)
			requireCondition(t, a, ConditionTypePricingValid, "", "")
		})
	}
}
