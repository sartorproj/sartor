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

package logsource

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAddress(t *testing.T) {
	for _, raw := range []string{"http://loki:3100", "https://logs.example.com/loki-prefix/", "https://[2001:db8::1]:8443"} {
		_, err := ParseAddress("SARTOR_URL", raw)
		require.NoError(t, err, raw)
	}
	for _, raw := range []string{
		"", "loki:3100", "ftp://logs.example.com", "https://", "https://:8443", "https://me:hunter2@logs.example.com", "https://logs.example.com?x=hunter2",
		"https://logs.example.com?", "https://logs.example.com#hunter2", "https://logs.example.com/\nhunter2", "https://logs.example.com/" + strings.Repeat("a", 2000),
	} {
		_, err := ParseAddress("SARTOR_URL", raw)
		require.ErrorContains(t, err, "SARTOR_URL", raw)
		assert.NotContains(t, err.Error(), "hunter2")
	}
}

func TestCheckLogin(t *testing.T) {
	require.NoError(t, CheckLogin("USER", "", "PASSWORD", ""))
	require.NoError(t, CheckLogin("USER", "me", "PASSWORD", "hunter2: é"))
	require.NoError(t, CheckLogin("USER", "me", "PASSWORD", ""))
	for name, test := range map[string][3]string{
		"no username": {"", "hunter2", "USER"}, "colon": {"me:hunter2", "", "USER"}, "line end": {"me\nhunter2", "", "USER"},
		"password": {"me", "hunter2\n", "PASSWORD"},
	} {
		err := CheckLogin("USER", test[0], "PASSWORD", test[1])
		require.ErrorContains(t, err, test[2], name)
		assert.NotContains(t, err.Error(), "hunter2", name)
	}
}

func TestIsCluster(t *testing.T) {
	for _, name := range []string{"one", `a"b'c`, "étage/1"} {
		assert.True(t, IsCluster(name), name)
	}
	for _, name := range []string{"", "a\nb", "\xff", strings.Repeat("a", 254)} {
		assert.False(t, IsCluster(name), name)
	}
}
