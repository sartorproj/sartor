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

package github

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/sartorproj/sartor/internal/gitops/provider"
)

// Keys read from the credentials Secret.
const (
	secretKeyToken          = "token"
	secretKeyAppID          = "appId"
	secretKeyInstallationID = "installationId"
	secretKeyPrivateKey     = "privateKey"
)

// NewFromConfig creates a GitHub provider from a credentials Secret holding
// either token, or appId, installationId and privateKey.
func NewFromConfig(cfg provider.Config) (provider.Provider, error) {
	ghCfg, err := parseConfig(cfg)
	if err != nil {
		return nil, &provider.SecretError{Err: err}
	}
	p, err := New(ghCfg)
	if err != nil {
		return nil, err
	}
	return p, nil
}

func parseConfig(cfg provider.Config) (Config, error) {
	out := Config{
		BaseURL:    cfg.BaseURL,
		Token:      strings.TrimSpace(string(cfg.Secret[secretKeyToken])),
		PrivateKey: cfg.Secret[secretKeyPrivateKey],
	}
	var err error
	if out.AppID, err = parseID(cfg.Secret, secretKeyAppID); err != nil {
		return Config{}, err
	}
	if out.InstallationID, err = parseID(cfg.Secret, secretKeyInstallationID); err != nil {
		return Config{}, err
	}
	return out, out.Validate()
}

// parseID returns the numeric value of key, or 0 when the key is absent.
func parseID(secret map[string][]byte, key string) (int64, error) {
	v, ok := secret[key]
	if !ok {
		return 0, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(string(v)), 10, 64)
	if err != nil {
		// The error of strconv would quote the value.
		return 0, fmt.Errorf("invalid %s: expected a number", key)
	}
	return id, nil
}
