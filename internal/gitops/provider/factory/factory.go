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

// Package factory creates the Git provider selected by type. It is separate
// from package provider so that providers do not import each other.
package factory

import (
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/provider/github"
	"github.com/sartorproj/sartor/internal/gitops/provider/gitlab"
)

// New creates the provider named by cfg.Type. Types without an implementation
// return an error wrapping provider.ErrNotSupported.
func New(cfg provider.Config) (provider.Provider, error) {
	switch cfg.Type {
	case provider.TypeGitHub:
		return github.NewFromConfig(cfg)
	case provider.TypeGitLab:
		return gitlab.NewFromConfig(cfg)
	default:
		return nil, provider.NotSupportedError(cfg.Type)
	}
}
