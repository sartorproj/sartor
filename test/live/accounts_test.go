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

// Package live runs tests against real accounts, and compares what Sartor uses
// of the vendors' interfaces with their published specifications. Only
// .github/workflows/live.yml runs it; see TESTING.md.
package live

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const workflowFile = "../../.github/workflows/live.yml"

type account struct {
	name string
	// variables are what the tests of the account need, all of them.
	variables []string
	// test is nil until Sartor supports the provider.
	test func(t *testing.T, values map[string]string)
}

var accounts = []account{
	{name: "Slack", variables: []string{"SLACK_BOT_TOKEN", "SLACK_CHANNEL"}},
	{name: "Microsoft Teams", variables: []string{"TEAMS_WORKFLOW_URL"}},
	{name: "Datadog", variables: []string{"DATADOG_SITE", "DATADOG_API_KEY", "DATADOG_APP_KEY"}},
	{name: "incident.io", variables: []string{"INCIDENT_IO_API_KEY"}},
	{name: "PagerDuty", variables: []string{"PAGERDUTY_API_KEY", "PAGERDUTY_INTEGRATION_KEY"}},
}

// state returns the values of an account, or why it can't be tested. Some of
// the variables without the others are a mistake, not a missing account.
func (a account) state(getenv func(string) string) (values map[string]string, skip string, err error) {
	values = map[string]string{}
	var missing []string
	for _, name := range a.variables {
		if value := getenv(name); value != "" {
			values[name] = value
		} else {
			missing = append(missing, name)
		}
	}
	switch {
	case len(missing) == len(a.variables):
		return nil, "no account: " + strings.Join(missing, ", ") + " not set", nil
	case len(missing) > 0:
		return nil, "", fmt.Errorf("the account is incomplete: %s not set", strings.Join(missing, ", "))
	case a.test == nil:
		return nil, "the account is set up, but Sartor has no test for it yet", nil
	}
	return values, "", nil
}

func TestAccounts(t *testing.T) {
	for _, a := range accounts {
		t.Run(a.name, func(t *testing.T) {
			values, skip, err := a.state(os.Getenv)
			t.Cleanup(func() {
				switch {
				case t.Failed():
					summarize(t, "**%s: failed.**", a.name)
				case skip != "":
					summarize(t, "%s: **not tested**, %s.", a.name, skip)
				default:
					summarize(t, "%s: passed.", a.name)
				}
			})
			require.NoError(t, err)
			if skip != "" {
				t.Skip(skip)
			}
			a.test(t, values)
		})
	}
}

// summarize adds a line to the page of the workflow run.
func summarize(t *testing.T, format string, args ...any) {
	path := os.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if !assert.NoError(t, err) {
		return
	}
	_, err = fmt.Fprintf(f, "- "+format+"\n", args...)
	assert.NoError(t, err)
	assert.NoError(t, f.Close())
}

func TestAccountState(t *testing.T) {
	complete := map[string]string{"KEY": "a", "SITE": "b"}
	test := func(*testing.T, map[string]string) {}
	for name, tt := range map[string]struct {
		env       map[string]string
		test      func(*testing.T, map[string]string)
		values    map[string]string
		skip, err string
	}{
		"no account":      {test: test, skip: "no account: KEY, SITE not set"},
		"half an account": {env: map[string]string{"KEY": "a"}, test: test, err: "the account is incomplete: SITE not set"},
		"no test yet":     {env: complete, skip: "the account is set up, but Sartor has no test for it yet"},
		"half an account without a test": {env: map[string]string{"SITE": "b"},
			err: "the account is incomplete: KEY not set"},
		"complete": {env: complete, test: test, values: complete},
	} {
		t.Run(name, func(t *testing.T) {
			a := account{variables: []string{"KEY", "SITE"}, test: tt.test}
			values, skip, err := a.state(func(name string) string { return tt.env[name] })
			assert.Equal(t, tt.values, values)
			assert.Equal(t, tt.skip, skip)
			if tt.err == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tt.err)
			}
		})
	}
}

// TestWorkflow keeps secrets away from pull requests, and the names in the
// workflow the same as in the tests.
func TestWorkflow(t *testing.T) {
	content, err := os.ReadFile(workflowFile)
	require.NoError(t, err)
	var workflow struct {
		// The parser reads the key "on" as a boolean.
		On   map[string]any `json:"true"`
		Jobs map[string]struct {
			If          string `json:"if"`
			Environment string `json:"environment"`
			Needs       string `json:"needs"`
			Steps       []struct {
				Env map[string]string `json:"env"`
			} `json:"steps"`
		} `json:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(content, &workflow))

	for trigger := range workflow.On {
		assert.Contains(t, []string{"schedule", "workflow_dispatch"}, trigger)
	}
	assert.Len(t, workflow.On, 2)

	var want []string
	for _, a := range accounts {
		for _, name := range a.variables {
			want = append(want, "secrets."+name)
		}
	}
	got := regexp.MustCompile(`secrets\.\w+`).FindAllString(string(content), -1)
	assert.ElementsMatch(t, want, got, "the secrets in the workflow are the variables of the accounts")

	for name, job := range workflow.Jobs {
		assert.Contains(t, job.If, "github.ref == 'refs/heads/main'", name)
		if name == "accounts" {
			assert.Equal(t, "live-tests", job.Environment)
			assert.Equal(t, "environment", job.Needs, "only after the check of the environment")
			assert.Contains(t, job.If, "needs.environment.outputs.ready == 'true'")
			continue
		}
		assert.Empty(t, job.Environment, name)
		for _, step := range job.Steps {
			for key, value := range step.Env {
				assert.NotContains(t, value, "secrets.", "%s: %s", name, key)
			}
		}
	}
}
