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
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/gitops/provider"
)

func TestParseConfig(t *testing.T) {
	got, err := parseConfig(provider.Config{
		BaseURL: "https://github.example.com",
		Secret:  map[string][]byte{"token": []byte(" example-token\n")},
	})
	require.NoError(t, err)
	assert.Equal(t, Config{Token: "example-token", BaseURL: "https://github.example.com"}, got)

	got, err = parseConfig(provider.Config{Secret: map[string][]byte{
		"appId": []byte("12\n"), "installationId": []byte("34"), "privateKey": []byte("example-key"),
	}})
	require.NoError(t, err)
	assert.Equal(t, Config{AppID: 12, InstallationID: 34, PrivateKey: []byte("example-key")}, got)
}

func TestNewFromConfig(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})

	p, err := NewFromConfig(provider.Config{Secret: map[string][]byte{
		"appId": []byte("12"), "installationId": []byte("34"), "privateKey": keyPEM,
	}})
	require.NoError(t, err)
	assert.Equal(t, provider.TypeGitHub, p.Name())

	tests := []struct {
		name    string
		secret  map[string][]byte
		wantErr string
	}{
		{name: "empty", wantErr: "GitHub authentication requires a token, or appId, installationId and privateKey"},
		{name: "blank token", secret: map[string][]byte{"token": []byte("\n")}, wantErr: "requires a token"},
		{name: "incomplete app", secret: map[string][]byte{"appId": []byte("12")}, wantErr: "requires a token"},
		{name: "invalid app ID", secret: map[string][]byte{"appId": []byte("x")}, wantErr: "invalid appId: expected a number"},
		{name: "invalid installation ID", secret: map[string][]byte{"token": []byte("t"), "installationId": []byte("x")}, wantErr: "invalid installationId: expected a number"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := NewFromConfig(provider.Config{Secret: tt.secret})
			var secretErr *provider.SecretError
			require.ErrorAs(t, err, &secretErr)
			assert.ErrorContains(t, err, tt.wantErr)
			assert.True(t, p == nil, "the interface must be nil on error")
		})
	}
}
