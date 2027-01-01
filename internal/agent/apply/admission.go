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

package apply

import (
	_ "embed"
	"slices"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// PolicyName is the name of the admission policy and of its binding.
const PolicyName = "sartor-applied-resources"

// AnnotationChange is on pods that got their values from the policy.
const AnnotationChange = "sartor.sartorproj.io/applied-change"

//go:embed admission.yaml
var admissionYAML []byte

// Policy returns the admission policy that gives new pods their values.
func Policy() (*admissionv1.MutatingAdmissionPolicy, error) {
	p := &admissionv1.MutatingAdmissionPolicy{}
	return p, yaml.UnmarshalStrict(admissionYAML, p)
}

// Binding returns what makes the policy work in some namespaces. Nobody can change the
// label it looks at.
func Binding(namespaces []string) *admissionv1.MutatingAdmissionPolicyBinding {
	allow := admissionv1.AllowAction
	return &admissionv1.MutatingAdmissionPolicyBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: admissionv1.SchemeGroupVersion.String(), Kind: "MutatingAdmissionPolicyBinding"},
		ObjectMeta: metav1.ObjectMeta{Name: PolicyName},
		Spec: admissionv1.MutatingAdmissionPolicyBindingSpec{
			PolicyName: PolicyName,
			ParamRef:   &admissionv1.ParamRef{Name: autoscalingv1alpha1.AppliedResourcesName, ParameterNotFoundAction: &allow},
			MatchResources: &admissionv1.MatchResources{NamespaceSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpIn, Values: namespaces,
				}},
			}},
		},
	}
}

// samePolicy reports whether an installed policy does what ours does. Kubernetes has
// filled in what ours leaves out.
func samePolicy(ours, installed *admissionv1.MutatingAdmissionPolicy) bool {
	a, b := ours.Spec.DeepCopy(), installed.Spec.DeepCopy()
	for _, s := range []*admissionv1.MutatingAdmissionPolicySpec{a, b} {
		if s.MatchConstraints == nil {
			return false
		}
		m := s.MatchConstraints
		if m.MatchPolicy != nil && *m.MatchPolicy == admissionv1.Equivalent {
			m.MatchPolicy = nil
		}
		m.NamespaceSelector, m.ObjectSelector = notEmpty(m.NamespaceSelector), notEmpty(m.ObjectSelector)
		for i := range m.ResourceRules {
			if r := &m.ResourceRules[i]; r.Scope != nil && *r.Scope == admissionv1.AllScopes {
				r.Scope = nil
			}
		}
	}
	return installed.DeletionTimestamp == nil && equality.Semantic.DeepEqual(a, b)
}

// sameBinding reports whether an installed binding is for the namespaces, and for
// everything in them.
func sameBinding(namespaces []string, installed *admissionv1.MutatingAdmissionPolicyBinding) bool {
	want, got := Binding(sorted(namespaces)).Spec, installed.Spec.DeepCopy()
	if m := got.MatchResources; m != nil {
		if m.MatchPolicy != nil && *m.MatchPolicy == admissionv1.Equivalent {
			m.MatchPolicy = nil
		}
		m.ObjectSelector = notEmpty(m.ObjectSelector)
		if s := m.NamespaceSelector; s != nil && len(s.MatchExpressions) == 1 {
			s.MatchExpressions[0].Values = sorted(s.MatchExpressions[0].Values)
		}
	}
	return installed.DeletionTimestamp == nil && equality.Semantic.DeepEqual(&want, got)
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return slices.Compact(s)
}

func notEmpty(s *metav1.LabelSelector) *metav1.LabelSelector {
	if s != nil && len(s.MatchLabels)+len(s.MatchExpressions) == 0 {
		return nil
	}
	return s
}
