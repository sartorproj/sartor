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

package provider

import (
	"errors"
	"fmt"
)

// Provider types, as set in the Atelier's gitProvider.type.
const (
	TypeGitHub = "github"
	TypeGitLab = "gitlab"
)

// ErrNotSupported is returned (wrapped) for a provider type Sartor cannot use yet.
var ErrNotSupported = errors.New("is not supported yet")

// Config selects a Git provider and holds what it needs to connect.
type Config struct {
	// Type is the provider type, such as TypeGitHub.
	Type string
	// BaseURL is the URL of a self-hosted provider; empty means the public service.
	BaseURL string
	// Secret is the raw data of the credentials Secret. Each provider reads
	// and validates its own keys.
	Secret map[string][]byte
}

// SecretError reports missing or invalid data in the credentials Secret, so
// that callers can name the Secret in their message.
type SecretError struct {
	Err error
}

// Error implements error.
func (e *SecretError) Error() string { return "git provider secret: " + e.Err.Error() }

// Unwrap returns the underlying error.
func (e *SecretError) Unwrap() error { return e.Err }

// NotSupportedError returns the error for a provider type Sartor cannot use yet.
func NotSupportedError(providerType string) error {
	return fmt.Errorf("git provider %q %w (only %s and %s)", providerType, ErrNotSupported, TypeGitHub, TypeGitLab)
}
