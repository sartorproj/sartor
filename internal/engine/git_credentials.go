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
	"context"
	"errors"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/provider/factory"
	"github.com/sartorproj/sartor/internal/secretref"
)

// TokenExpiryNotice is how long before its expiry a token is reported.
const TokenExpiryNotice = 14 * 24 * time.Hour

// GitProviderFactory creates the Git provider selected by the config's type.
type GitProviderFactory func(cfg provider.Config) (provider.Provider, error)

// DefaultGitProviderFactory creates a real Git provider.
func DefaultGitProviderFactory(cfg provider.Config) (provider.Provider, error) {
	return factory.New(cfg)
}

// NewGitProvider creates the Git provider configured in the Atelier. A nil
// newProvider means DefaultGitProviderFactory.
func NewGitProvider(
	ctx context.Context,
	reader client.Reader,
	atelier *autoscalingv1alpha1.Atelier,
	controllerNamespace string,
	newProvider GitProviderFactory,
) (provider.Provider, error) {
	cfg, err := loadGitProviderConfig(ctx, reader, atelier, controllerNamespace)
	if err != nil {
		return nil, err
	}
	if newProvider == nil {
		newProvider = DefaultGitProviderFactory
	}
	p, err := newProvider(cfg)
	var secretErr *provider.SecretError
	if errors.As(err, &secretErr) {
		return nil, fmt.Errorf("git provider secret %s/%s: %w", controllerNamespace, atelier.Spec.GitProvider.SecretRef.Name, secretErr.Err)
	}
	return p, err
}

// loadGitProviderConfig reads the Git credentials Secret referenced by the
// Atelier. The provider validates its content.
//
// The Secret is fetched with a single GET and only from controllerNamespace
// (see secretref.Get): the controller is granted "get" on Secrets in its
// own namespace and nothing else, so a secretRef elsewhere is rejected before
// any API call.
func loadGitProviderConfig(
	ctx context.Context,
	reader client.Reader,
	atelier *autoscalingv1alpha1.Atelier,
	controllerNamespace string,
) (provider.Config, error) {
	gp := atelier.Spec.GitProvider
	if gp.SecretRef.Name == "" {
		return provider.Config{}, fmt.Errorf("gitProvider.secretRef.name is required")
	}

	secret, err := secretref.Get(ctx, reader, controllerNamespace, gp.SecretRef)
	if err != nil {
		if secretref.IsNamespaceError(err) {
			return provider.Config{}, err
		}
		return provider.Config{}, fmt.Errorf("failed to get Git provider secret %s/%s: %w", controllerNamespace, gp.SecretRef.Name, err)
	}
	return provider.Config{Type: string(gp.Type), BaseURL: gp.BaseURL, Secret: secret.Data}, nil
}
