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

package factory

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/gitops/provider"
)

func TestNew(t *testing.T) {
	token := map[string][]byte{"token": []byte("example-token")}

	for _, typ := range []string{provider.TypeGitHub, provider.TypeGitLab} {
		p, err := New(provider.Config{Type: typ, Secret: token})
		require.NoError(t, err)
		assert.Equal(t, typ, p.Name())

		p, err = New(provider.Config{Type: typ})
		var secretErr *provider.SecretError
		require.ErrorAs(t, err, &secretErr)
		assert.Nil(t, p)
	}

	for _, typ := range []string{"bitbucket", ""} {
		p, err := New(provider.Config{Type: typ, Secret: token})
		require.ErrorIs(t, err, provider.ErrNotSupported, typ)
		assert.Nil(t, p)
	}
}
