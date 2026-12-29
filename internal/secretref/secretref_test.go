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

package secretref

import (
	"context"
	"errors"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestGet(t *testing.T) {
	secret := func(ns string) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: ns}}
	}
	c := fake.NewClientBuilder().WithObjects(secret("sartor"), secret("kube-system")).Build()

	tests := []struct {
		name         string
		controllerNS string
		ref          corev1.SecretReference
		wantErr      func(error) bool
	}{
		{name: "empty namespace", controllerNS: "sartor", ref: corev1.SecretReference{Name: "creds"}},
		{name: "controller namespace", controllerNS: "sartor", ref: corev1.SecretReference{Name: "creds", Namespace: "sartor"}},
		{name: "other namespace", controllerNS: "sartor", ref: corev1.SecretReference{Name: "creds", Namespace: "kube-system"}, wantErr: IsNamespaceError},
		{name: "unknown controller namespace", ref: corev1.SecretReference{Name: "creds", Namespace: "sartor"}, wantErr: IsNamespaceError},
		{name: "missing Secret", controllerNS: "sartor", ref: corev1.SecretReference{Name: "missing"}, wantErr: apierrors.IsNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Get(context.Background(), c, tt.controllerNS, tt.ref)
			if tt.wantErr != nil {
				if !tt.wantErr(err) || got != nil {
					t.Fatalf("got %v, %v", got, err)
				}
				return
			}
			if err != nil || got.Namespace != "sartor" {
				t.Fatalf("got %v, %v; want the Secret in sartor", got, err)
			}
		})
	}
}

func TestIsNamespaceError_Wrapped(t *testing.T) {
	if !IsNamespaceError(fmt.Errorf("outer: %w", &NamespaceError{})) {
		t.Fatal("wrapped error not detected")
	}
	if IsNamespaceError(errors.New("other")) {
		t.Fatal("unrelated error detected")
	}
}
