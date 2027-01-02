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

package live

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// specificationsEnv turns on the comparison, which needs no account.
const specificationsEnv = "SARTOR_LIVE_SPECIFICATIONS"

// specification has the operations and events of a vendor that Sartor's
// integration is planned with. The vendor's file names no licence, so it is
// only read during the test, and nothing of it belongs in this repository.
type specification struct {
	name, url string
	// operations are GET requests by path.
	operations []string
	// parameters are what Sartor sends in a query, by path.
	parameters map[string][]string
	// webhooks are keys of the object "webhooks" of an OpenAPI 3.1 file.
	webhooks []string
	// events are texts anywhere in the file: PagerDuty names its events only in
	// examples.
	events []string
}

var specifications = []specification{
	{
		name:       "incident.io API",
		url:        "https://docs.incident.io/openapi/latest.json",
		operations: []string{"/v1/identity", "/v2/alerts/{id}", "/v2/incidents", "/v2/incidents/{id}"},
		parameters: map[string][]string{"/v2/incidents": {"page_size", "after", "updated_at"}},
	},
	{
		name: "incident.io webhooks",
		url:  "https://docs.incident.io/openapi/webhooks.json",
		webhooks: []string{
			"public_alert.alert_created_v1", "public_alert.alert_resolved_v1",
			"public_incident.incident_created_v2", "public_incident.incident_updated_v2",
			"public_incident.incident_status_updated_v2",
		},
	},
	{
		name:       "PagerDuty API and webhooks",
		url:        "https://raw.githubusercontent.com/PagerDuty/api-schema/main/reference/REST/openapiv3.json",
		operations: []string{"/incidents", "/incidents/{id}", "/log_entries"},
		parameters: map[string][]string{
			"/incidents":   {"date_range", "statuses[]", "sort_by", "limit", "offset"},
			"/log_entries": {"since", "until", "is_overview", "include[]", "limit", "offset"},
		},
		events: []string{"incident.acknowledged", "incident.reopened", "incident.resolved", "incident.triggered"},
	},
}

func TestSpecifications(t *testing.T) {
	if os.Getenv(specificationsEnv) == "" {
		t.Skipf("%s is not set", specificationsEnv)
	}
	for _, s := range specifications {
		t.Run(s.name, func(t *testing.T) {
			t.Cleanup(func() {
				if t.Failed() {
					summarize(t, "**%s: differs from what Sartor expects, or can't be read.**", s.name)
				} else {
					summarize(t, "%s: still has what Sartor uses.", s.name)
				}
			})
			content, err := download(t.Context(), s.url)
			require.NoError(t, err)
			missing, err := s.missing(content)
			require.NoError(t, err)
			assert.Empty(t, missing)
		})
	}
}

// download tries again, so that only a lasting problem fails the nightly run.
func download(ctx context.Context, url string) (content []byte, err error) {
	c := &http.Client{Timeout: time.Minute}
	for attempt := range 3 {
		if attempt > 0 {
			time.Sleep(10 * time.Second)
		}
		if content, err = get(ctx, c, url); err == nil {
			return content, nil
		}
	}
	return nil, err
}

func get(ctx context.Context, c *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

// missing returns what the published specification no longer has, or marks as
// deprecated.
func (s specification) missing(content []byte) ([]string, error) {
	type parameter struct {
		Name string `json:"name"`
		Ref  string `json:"$ref"`
	}
	type operation struct {
		Deprecated bool        `json:"deprecated"`
		Parameters []parameter `json:"parameters"`
	}
	var published struct {
		Paths map[string]struct {
			Get *operation `json:"get"`
		} `json:"paths"`
		Webhooks   map[string]any `json:"webhooks"`
		Components struct {
			Parameters map[string]parameter `json:"parameters"`
		} `json:"components"`
	}
	if err := json.Unmarshal(content, &published); err != nil {
		return nil, err
	}

	var missing []string
	for _, path := range s.operations {
		if op := published.Paths[path].Get; op == nil {
			missing = append(missing, "GET "+path)
		} else if op.Deprecated {
			missing = append(missing, "GET "+path+" (deprecated)")
		}
	}
	for path, names := range s.parameters {
		known := map[string]bool{}
		if op := published.Paths[path].Get; op != nil {
			for _, p := range op.Parameters {
				if name, ok := strings.CutPrefix(p.Ref, "#/components/parameters/"); ok {
					p = published.Components.Parameters[name]
				}
				known[p.Name] = true
			}
		}
		for _, name := range names {
			if !known[name] {
				missing = append(missing, "parameter "+name+" of "+path)
			}
		}
	}
	for _, name := range s.webhooks {
		if _, ok := published.Webhooks[name]; !ok {
			missing = append(missing, "webhook "+name)
		}
	}
	if len(s.events) > 0 {
		var all any
		if err := json.Unmarshal(content, &all); err != nil {
			return nil, err
		}
		values := texts(all, nil)
		for _, event := range s.events {
			if !slices.Contains(values, event) {
				missing = append(missing, "event "+event)
			}
		}
	}
	return missing, nil
}

// texts returns all texts below node, without the names of fields.
func texts(node any, found []string) []string {
	switch n := node.(type) {
	case string:
		found = append(found, n)
	case map[string]any:
		for _, child := range n {
			found = texts(child, found)
		}
	case []any:
		for _, child := range n {
			found = texts(child, found)
		}
	}
	return found
}

func TestMissing(t *testing.T) {
	s := specification{
		operations: []string{"/things/{id}", "/old", "/gone", "/written"},
		parameters: map[string][]string{"/things/{id}": {"limit", "offset", "since"}},
		webhooks:   []string{"thing.created", "thing.gone"},
		events:     []string{"thing.opened", "thing.closed", "thing.named"},
	}
	missing, err := s.missing([]byte(`{
		"paths": {"/things/{id}": {"get": {"parameters": [{"name": "limit"}, {"$ref": "#/components/parameters/from"}]}}, "/old": {"get": {"deprecated": true}}, "/written": {"post": {}}},
		"webhooks": {"thing.created": {}},
		"components": {"parameters": {"from": {"name": "offset"}}, "examples": [{"thing.named": "not thing.closed", "events": ["thing.opened", 1]}]}
	}`))
	require.NoError(t, err)
	assert.Equal(t, []string{"GET /old (deprecated)", "GET /gone", "GET /written", "parameter since of /things/{id}",
		"webhook thing.gone", "event thing.closed", "event thing.named"}, missing)

	_, err = s.missing([]byte("<html>"))
	assert.Error(t, err)
}
