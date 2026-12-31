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

package webhook

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/safehttp"
)

func networks(t *testing.T, list string) []netip.Prefix {
	t.Helper()
	parsed, err := safehttp.ParseNetworks(list)
	require.NoError(t, err)
	return parsed
}

func TestParseURL(t *testing.T) {
	loopback := Networks{Allowed: networks(t, "127.0.0.0/8")}
	for raw, want := range map[string]struct {
		networks Networks
		problem  string
	}{
		"https://hooks.example.com/a?b=hunter2": {},
		"https://8.8.8.8":                       {},
		"http://hooks.example.com/hunter2":      {Networks{}, "https://"},
		"http://receiver:8080/":                 {loopback, ""},
		"http://127.0.0.1/hunter2":              {loopback, ""},
		"https://127.0.0.1/hunter2":             {Networks{}, "can't be sent to this address"},
		"https://[::1]/hunter2":                 {Networks{}, "can't be sent to this address"},
		"https://[fe80::1%25eth0]/hunter2":      {loopback, "can't be sent to this address"},
		"https://169.254.169.254/hunter2":       {loopback, "can't be sent to this address"},
		"http://8.8.8.8/hunter2":                {loopback, "can't be sent to this address"},
		"https://user:hunter2@example.com":      {Networks{}, "user, a password"},
		"https://example.com/#hunter2":          {Networks{}, "fragment"},
		"ftp://example.com/hunter2":             {Networks{}, "https://"},
		"hunter2":                               {Networks{}, "can't be read"},
		"https:hunter2":                         {Networks{}, "can't be read"},
		"https:///hunter2":                      {Networks{}, "can't be read"},
		"https://exa mple.com/hunter2":          {Networks{}, "can't be read"},
		"https://example.com/" + strings.Repeat("hunter2", safehttp.MaxURL): {Networks{}, "longer than"},
	} {
		_, err := parseURL(want.networks, raw)
		if want.problem == "" {
			require.NoError(t, err, raw)
			continue
		}
		require.ErrorContains(t, err, want.problem, raw)
		assert.NotContains(t, err.Error(), "hunter2")
	}
}
