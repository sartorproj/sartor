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
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/secretref"
)

const (
	// PodNamespaceEnv is the environment variable (set from the downward API)
	// holding the controller's namespace.
	PodNamespaceEnv = secretref.PodNamespaceEnv

	// serviceAccountNamespaceFile holds the pod's namespace when running in-cluster.
	serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

	// ReasonSecretNamespaceNotAllowed is the condition reason used when a
	// secretRef points outside the controller namespace.
	ReasonSecretNamespaceNotAllowed = "SecretNamespaceNotAllowed"
)

// SecretNamespaceError reports a secretRef the controller refuses to read.
type SecretNamespaceError = secretref.NamespaceError

// IsSecretNamespaceError reports whether err is a *SecretNamespaceError.
func IsSecretNamespaceError(err error) bool {
	return secretref.IsNamespaceError(err)
}

// ResolveControllerNamespace returns the namespace the controller runs in:
// $POD_NAMESPACE, else the in-cluster service account namespace file, else "".
func ResolveControllerNamespace() string {
	return resolveControllerNamespace(os.Getenv, os.ReadFile)
}

func resolveControllerNamespace(getenv func(string) string, readFile func(string) ([]byte, error)) string {
	if ns := strings.TrimSpace(getenv(PodNamespaceEnv)); ns != "" {
		return ns
	}
	if data, err := readFile(serviceAccountNamespaceFile); err == nil {
		return strings.TrimSpace(string(data))
	}
	return ""
}

// secretKeyFor returns the key of the Secret a secretRef may be read from
// (see secretref.Key).
func secretKeyFor(controllerNamespace string, ref corev1.SecretReference) (types.NamespacedName, error) {
	return secretref.Key(controllerNamespace, ref)
}

// getCredentialSecret reads a credentials Secret referenced by the Atelier,
// enforcing the controller-namespace restriction (see secretref.Get).
func getCredentialSecret(ctx context.Context, c client.Reader, controllerNamespace string, ref corev1.SecretReference) (*corev1.Secret, error) {
	return secretref.Get(ctx, c, controllerNamespace, ref)
}
