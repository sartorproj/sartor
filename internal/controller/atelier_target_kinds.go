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
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// ConditionTypeTargetKindsAvailable is a condition of the Atelier. It is
// False when a kind can't be used although the cluster has it.
const ConditionTypeTargetKindsAvailable = "TargetKindsAvailable"

// The permissions to read the kinds of the presets.
// +kubebuilder:rbac:groups=argoproj.io,resources=rollouts,verbs=get;list
// +kubebuilder:rbac:groups=batch,resources=cronjobs;jobs,verbs=get;list
// +kubebuilder:rbac:groups=clickhouse-keeper.altinity.com,resources=clickhousekeeperinstallations,verbs=get;list
// +kubebuilder:rbac:groups=clickhouse.altinity.com,resources=clickhouseinstallations,verbs=get;list
// +kubebuilder:rbac:groups=core.strimzi.io,resources=strimzipodsets,verbs=get;list
// +kubebuilder:rbac:groups=databases.spotahome.com,resources=redisfailovers,verbs=get;list
// +kubebuilder:rbac:groups=elasticsearch.k8s.elastic.co,resources=elasticsearches,verbs=get;list
// +kubebuilder:rbac:groups=kafka.strimzi.io,resources=kafkaconnects;kafkanodepools;kafkas,verbs=get;list
// +kubebuilder:rbac:groups=keda.sh,resources=scaledjobs,verbs=get;list
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=clusters;poolers,verbs=get;list
// +kubebuilder:rbac:groups=rabbitmq.com,resources=rabbitmqclusters,verbs=get;list
// +kubebuilder:rbac:groups=redis.redis.opstreelabs.in,resources=redis;redisclusters;redisreplications;redissentinels,verbs=get;list

// updateTargetKinds reports for every target kind whether it can be used.
func (r *AtelierReconciler) updateTargetKinds(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) {
	atelier.Status.TargetKinds = nil
	if r.TargetKinds == nil {
		meta.RemoveStatusCondition(&atelier.Status.Conditions, ConditionTypeTargetKindsAvailable)
		return
	}
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	var problems []string
	for _, a := range r.TargetKinds.Check(ctx, reader, r.RESTMapper()) {
		atelier.Status.TargetKinds = append(atelier.Status.TargetKinds, autoscalingv1alpha1.TargetKindStatus{
			Definition: a.Set, Preset: a.Preset, Group: a.Group, Kind: a.Kind.Kind, Version: a.Version,
			State: autoscalingv1alpha1.TargetKindState(a.State), Message: a.Message,
		})
		if a.NeedsAttention() {
			problems = append(problems, a.Message)
		}
	}
	if len(problems) > 0 {
		r.setCondition(atelier, ConditionTypeTargetKindsAvailable, metav1.ConditionFalse, "Unavailable", strings.Join(problems, "; "))
		return
	}
	r.setCondition(atelier, ConditionTypeTargetKindsAvailable, metav1.ConditionTrue, "Available",
		"Every target kind that is installed in the cluster can be used")
}
