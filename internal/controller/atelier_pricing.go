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
	"errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gpu"
	"github.com/sartorproj/sartor/internal/opencost"
	"github.com/sartorproj/sartor/internal/pricing"
)

const (
	// ConditionTypeOpenCostConnected indicates OpenCost connectivity.
	ConditionTypeOpenCostConnected = "OpenCostConnected"
	// ConditionTypePricingValid indicates that spec.pricing gives a price for
	// CPU and memory, and that every price in spec.pricing.gpus can be used.
	ConditionTypePricingValid = "PricingValid"

	openCostCheckTimeout = 10 * time.Second
)

// updateOpenCostStatus checks the OpenCost connection when it is enabled and
// clears its status otherwise.
func (r *AtelierReconciler) updateOpenCostStatus(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) {
	status := &atelier.Status
	if atelier.Spec.OpenCost == nil || !atelier.Spec.OpenCost.Enabled {
		status.OpenCostConnected = false
		status.LastOpenCostCheck = nil
		meta.RemoveStatusCondition(&status.Conditions, ConditionTypeOpenCostConnected)
		return
	}
	err := checkOpenCostConnection(ctx, atelier.Spec.OpenCost)
	status.OpenCostConnected = err == nil
	status.LastOpenCostCheck = &metav1.Time{Time: time.Now()}
	if err != nil {
		r.setCondition(atelier, ConditionTypeOpenCostConnected, metav1.ConditionFalse, "ConnectionFailed",
			fmt.Sprintf("Failed to connect to OpenCost: %v", err))
		return
	}
	r.setCondition(atelier, ConditionTypeOpenCostConnected, metav1.ConditionTrue, "Connected", "OpenCost connection successful")
}

func checkOpenCostConnection(ctx context.Context, cfg *autoscalingv1alpha1.OpenCostConfig) error {
	c, err := opencost.NewClient(opencost.Config{
		URL: cfg.URL, InsecureSkipVerify: cfg.InsecureSkipVerify, Timeout: openCostCheckTimeout,
	})
	if err != nil {
		return err
	}
	return c.HealthCheck(ctx)
}

// updatePricingStatus reports whether spec.pricing prices both resources and
// its GPU prices can be used. It does not query OpenCost: OpenCostConnected
// reports its health.
func (r *AtelierReconciler) updatePricingStatus(atelier *autoscalingv1alpha1.Atelier) {
	if atelier.Spec.Pricing == nil {
		meta.RemoveStatusCondition(&atelier.Status.Conditions, ConditionTypePricingValid)
		return
	}
	var prices pricing.Prices
	prices.FillFromConfig(atelier.Spec.Pricing, func() (pricing.UnitPrice, error) {
		if oc := atelier.Spec.OpenCost; oc == nil || !oc.Enabled || oc.URL == "" {
			return pricing.UnitPrice{}, errors.New("spec.opencost needs enabled: true and a url")
		}
		return pricing.UnitPrice{Source: pricing.SourceOpenCost}, nil
	})
	_, unused, unknown := gpu.OwnPrices(atelier.Spec.Pricing)
	problems := unused
	if prices.Note != "" {
		problems = append([]string{prices.Note}, unused...)
	}
	if len(problems) > 0 {
		r.setCondition(atelier, ConditionTypePricingValid, metav1.ConditionFalse, "InvalidPricing",
			strings.Join(append(problems, unknown...), "; "))
		return
	}
	message := "Savings are priced with source " + prices.Source
	if prices.Provider != "" {
		message += fmt.Sprintf(" (%s, %s)", prices.Provider, prices.Region)
	}
	message = strings.Join(append([]string{message}, unknown...), "; ")
	r.setCondition(atelier, ConditionTypePricingValid, metav1.ConditionTrue, "Valid", message)
}
