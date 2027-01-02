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

package hosted

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
)

func TestSeverityOf(t *testing.T) {
	for name, want := range map[string]integration.Severity{
		"Critical": integration.Critical, "SEV1": integration.Critical, "sev-1 (Major)": integration.Critical, "P1": integration.Critical, "SEV 0": integration.Critical,
		"Minor": integration.Warning, "P2": integration.Warning, "SEV3 - medium": integration.Warning, "Warning": integration.Warning,
		"P5": integration.Info, "low": integration.Info, "SEV-4": integration.Info,
		"Low, was critical": integration.Critical,
		"":                  integration.UnknownSeverity, "P10": integration.UnknownSeverity, "Purple": integration.UnknownSeverity, "3": integration.UnknownSeverity,
	} {
		assert.Equal(t, want, SeverityOf(name), name)
	}
}

func TestTime(t *testing.T) {
	var all []Time
	require.NoError(t, json.Unmarshal([]byte(`["2026-01-02T03:04:05+01:00", null, "", "soon", 7, {}, "0001-01-01T00:00:00Z"]`), &all))
	require.Len(t, all, 7)
	assert.Equal(t, "2026-01-02T02:04:05Z", all[0].Format("2006-01-02T15:04:05Z07:00"))
	for _, other := range all[1:] {
		assert.Nil(t, other.Time)
	}
}

func TestSecure(t *testing.T) {
	assert.Equal(t, "https://p.example.com/x", Secure("https://me:pw@p.example.com/x"))
	for _, address := range []string{"", "javascript:alert(1)", "http://p.example.com", "https:///x", "https://%"} {
		assert.Empty(t, Secure(address), address)
	}
}

func TestCheckID(t *testing.T) {
	require.NoError(t, CheckID("01EXAMPLE_a-b"))
	for _, id := range []string{"", "..", "a/b", "a%2fb", "a b", "ä"} {
		require.ErrorIs(t, CheckID(id), integration.ErrRejected, id)
	}
}

type env map[string]string

func (e env) Get(name string) string { return e[name] }

func TestPolling(t *testing.T) {
	p, err := Polling(env{"E": "30s", "L": "2160h"}, "E", "L")
	require.NoError(t, err)
	assert.Equal(t, integration.Polling{Every: 30 * time.Second, Lookback: 90 * 24 * time.Hour}, p)
	p, err = Polling(env{"E": "0", "L": "1h"}, "E", "L")
	require.NoError(t, err)
	assert.Zero(t, p.Every)
	for _, e := range []env{{"L": "1h"}, {"E": "29s", "L": "1h"}, {"E": "-1m", "L": "1h"}, {"E": "61m", "L": "1h"}, {"E": "60", "L": "1h"}} {
		_, err = Polling(e, "E", "L")
		require.ErrorContains(t, err, "E must be from 30s", e)
	}
	for _, lookback := range []string{"", "0", "59m", "2161h", "30d"} {
		_, err = Polling(env{"E": "1m", "L": lookback}, "E", "L")
		require.ErrorContains(t, err, "L must be from 1h", lookback)
	}
}
