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

// Package fixtures checks that test data is invented: no credential that could
// be real, and no name, address or account of a real person or organisation.
package fixtures

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const root = "../.."

// tokens are the formats of real credentials. Short stand-ins such as
// ghp_test don't match.
var tokens = map[string]*regexp.Regexp{
	"AWS access key":          regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`),
	"Datadog key":             regexp.MustCompile(`(?i)(?:\bdd|datadog|api|app|application)[-_ ]?key["'` + "`" + `]?\s*[:=,]\s*["'` + "`" + `]?([0-9a-f]{40}|[0-9a-f]{32})\b`),
	"GitHub token":            regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36}|github_pat_[A-Za-z0-9_]{60,})`),
	"GitLab token":            regexp.MustCompile(`\bgl(?:pat|dt|rt|ptt|cbt)-[A-Za-z0-9_-]{20,}`),
	"Google API key":          regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{35}\b`),
	"incident.io key":         regexp.MustCompile(`\binc_(?:[a-z]+_)?[A-Za-z0-9]{40,}\b`),
	"JSON web token":          regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{20,}`),
	"PagerDuty key":           regexp.MustCompile(`(?i)(?:token token=|(?:routing|integration|service)_key["'` + "`" + `]?\s*[:=,]\s*["'` + "`" + `]?)([A-Za-z0-9+_-]{20}|[A-Za-z0-9]{32})\b`),
	"private key":             regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----(?:\\n|\s)*[A-Za-z0-9+/]{40,}`),
	"signature in an address": regexp.MustCompile(`[?&]sig=([A-Za-z0-9_%-]{20,})`),
	"signing secret":          regexp.MustCompile(`\bwhsec_[A-Za-z0-9+/]{32,}={0,2}`),
	"Slack token":             regexp.MustCompile(`\bx(?:ox[abeoprs]|app)-[A-Za-z0-9-]{20,}`),
	"Slack webhook":           regexp.MustCompile(`hooks\.slack\.com/(?:services|workflows|triggers)/[A-Za-z0-9/]{20,}`),
	"model provider key":      regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{32,}`),
}

// refused is a test with values that a similar check has to refuse.
const refused = "internal/integration/integrationtest/suite_test.go"

// known are values that look real and aren't. With the path of a file before
// the value, it is only known in that file.
var known = map[string]string{
	"whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw": "the example in the specification of Standard Webhooks",
	"whsec_MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3": "0123456789abcdef01234567",

	"onsi.github.io":     "documentation of the test framework",
	"github.company.com": "stands for a self-managed server",
	"gitlab.company.com": "stands for a self-managed server",
	"notgithub.com":      "tests that only the end of a name matches",
	"opencost.opencost":  "a Service in the cluster",

	// Credentials in repository addresses, which must not reach any message.
	"pass@github.com":          "a password",
	"secret@github.com":        "a password",
	"ret@github.com":           "a password with an @",
	"s3cret@gitlab.com":        "a password",
	"x-oauth-basic@gitlab.com": "a password",

	refused + ":acme":                  "an example of a real account",
	refused + ":acme.io":               "an example of a real host",
	refused + ":somebody@acme" + ".io": "an example of a real address",
}

var (
	addresses = regexp.MustCompile(`\b[a-z][a-z0-9+.-]*://[^\s"'` + "`" + `<>\\)\]},|]+`)
	emails    = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}\b`)

	// tenants are hosts of which every customer has its own.
	tenants = regexp.MustCompile(`(?i)\b([a-z0-9-]+)\.((?:eu\.)?pagerduty\.com|(?:enterprise\.)?slack\.com|datadoghq\.(?:com|eu)|incident\.io|atlassian\.net|sharepoint\.com|onmicrosoft\.com|webhook\.office\.com|okta\.com|grafana\.net|clickhouse\.cloud|ghe\.com)\b`)
	// slackIDs are those of a workspace, a person, a bot or a channel.
	slackIDs = regexp.MustCompile(`\b[TUWBCD]0[A-Z0-9]{8,9}\b`)

	// people are keys whose value names a person or an organisation.
	people = regexp.MustCompile(`["'` + "`" + `]?\b(real_name|display_name|full_name|first_name|last_name|author_name|user_name|team_domain|org_name|organi[sz]ation(?:_name)?|company(?:_name)?|account_name|customer(?:_name)?|workspace_name)["'` + "`" + `]?\s*:\s*["'` + "`" + `]([^"'` + "`" + `\n]+)["'` + "`" + `]`)

	invented = regexp.MustCompile(`(?i)example|test|fake|dummy|invalid|redacted|hunter2|somebody|0000`)
)

// owners are the objects of alert and chat tools that stand for a person or
// an organisation; their name has to be invented.
var owners = []string{
	"account", "acknowledger", "actor", "agent", "assignee", "author", "creator", "customer",
	"escalation_policy", "organisation", "organization", "owner", "responder", "team", "user",
}

// publicHosts belong to products and documentation, not to a user of them.
var publicHosts = []string{
	"akuity.io", "apache.org", "azure.com", "clickhouse.com", "cloud.google.com", "datadoghq.com", "datadoghq.eu", "github.com",
	"githubusercontent.com", "gitlab.com", "googleapis.com",
	"incident.io", "k8s.io", "kubernetes.io", "microsoft.com", "opentelemetry.io", "pagerduty.com", "prometheus.io", "sartorproj.io", "slack.com",
	"standardwebhooks.com", "w3.org",
}

// publicTenants also has the regions of Datadog.
var publicTenants = []string{"ap1", "ap2", "api", "app", "docs", "events", "hooks", "status", "us3", "us5", "www"}

func reserved(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	last := host[strings.LastIndex(host, ".")+1:]
	switch {
	case !strings.Contains(host, "."), strings.Trim(last, "0123456789") == "", strings.Contains(host, ":"):
		return true // a Service, a placeholder or an IP address
	case slices.Contains([]string{"example", "integration-env", "internal", "invalid", "local", "localhost", "svc", "test"}, last):
		return true
	}
	for part := range strings.SplitSeq(host, ".") {
		if part == "example" || strings.HasPrefix(part, "example-") {
			return true
		}
	}
	return false
}

func public(host string) bool {
	host = strings.ToLower(host)
	return slices.ContainsFunc(publicHosts, func(p string) bool { return host == p || strings.HasSuffix(host, "."+p) })
}

// problems returns what in content could be real.
func problems(name, content string) []string {
	var found []string
	add := func(at int, what, value string) {
		for _, key := range []string{value, name + ":" + value} {
			if _, ok := known[key]; ok {
				return
			}
		}
		// The value itself stays out of the log: it may be a secret.
		found = append(found, fmt.Sprintf("%s:%d: %s (%d characters, starts with %.4q)", name, 1+strings.Count(content[:at], "\n"), what, len(value), value))
	}
	for what, format := range tokens {
		for _, m := range format.FindAllStringSubmatchIndex(content, -1) {
			value := content[m[len(m)-2]:m[len(m)-1]]
			if !invented.MatchString(value) && !monotonous(value) {
				add(m[0], what, value)
			}
		}
	}
	inAddress := func(at int) bool {
		return slices.ContainsFunc(addresses.FindAllStringIndex(content, -1), func(a []int) bool { return a[0] <= at && at < a[1] })
	}
	for _, m := range addresses.FindAllStringIndex(content, -1) {
		if u, err := url.Parse(content[m[0]:m[1]]); err == nil && !reserved(u.Hostname()) && !public(u.Hostname()) {
			add(m[0], "address of a real host", u.Hostname())
		}
	}
	for _, m := range emails.FindAllStringIndex(content, -1) {
		user, host, _ := strings.Cut(content[m[0]:m[1]], "@")
		if user != "git" && !reserved(host) && !inAddress(m[0]) {
			add(m[0], "email address", content[m[0]:m[1]])
		}
	}
	for _, m := range tenants.FindAllStringSubmatchIndex(content, -1) {
		if tenant := strings.ToLower(content[m[2]:m[3]]); !slices.Contains(publicTenants, tenant) && !invented.MatchString(tenant) && tenant != "eu" {
			add(m[0], "account of a provider", tenant)
		}
	}
	for _, m := range slackIDs.FindAllStringIndex(content, -1) {
		if id := content[m[0]:m[1]]; !invented.MatchString(id) && !strings.Contains(id, "0123456789") {
			add(m[0], "Slack ID", id)
		}
	}
	for _, m := range people.FindAllStringSubmatchIndex(content, -1) {
		if value := content[m[4]:m[5]]; !invented.MatchString(value) {
			add(m[0], content[m[2]:m[3]], value)
		}
	}
	for _, value := range ownerNames(name, content) {
		found = append(found, fmt.Sprintf("%s: name of a person or an organisation (%d characters, starts with %.4q)", name, len(value), value))
	}
	slices.Sort(found)
	return found
}

// monotonous tells whether a value repeats itself, as in aaaa.
func monotonous(value string) bool {
	distinct := map[rune]bool{}
	for _, r := range value[strings.LastIndexAny(value, "_-/")+1:] {
		distinct[r] = true
	}
	return len(distinct) <= 4
}

// ownerNames returns the names in a JSON or YAML file that aren't invented.
func ownerNames(name, content string) []string {
	var documents []any
	switch filepath.Ext(name) {
	case ".json":
		var v any
		if json.Unmarshal([]byte(content), &v) != nil {
			return nil
		}
		documents = append(documents, v)
	case ".yaml", ".yml":
		decoder := yaml.NewYAMLOrJSONDecoder(strings.NewReader(content), 4096)
		for {
			var v any
			if decoder.Decode(&v) != nil {
				break
			}
			documents = append(documents, v)
		}
	}
	var found []string
	var walk func(v any, owner bool)
	walk = func(v any, owner bool) {
		switch v := v.(type) {
		case []any:
			for _, item := range v {
				walk(item, owner)
			}
		case map[string]any:
			for key, value := range v {
				if s, ok := value.(string); ok && owner && (key == "name" || key == "summary") && !invented.MatchString(s) {
					found = append(found, s)
				}
				walk(value, slices.Contains(owners, strings.TrimSuffix(strings.ToLower(key), "s")))
			}
		}
	}
	for _, d := range documents {
		walk(d, false)
	}
	return found
}

// isFixture tells whether a file holds test data: Go tests, testdata and
// the manifests of the test environment.
func isFixture(path string) bool {
	return strings.HasSuffix(path, "_test.go") || strings.Contains("/"+path, "/testdata/") ||
		strings.HasPrefix(path, "test/") && filepath.Ext(path) == ".yaml"
}

func TestFixturesAreInvented(t *testing.T) {
	checked := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if d.IsDir() {
			if name == ".git" || name == "bin" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !isFixture(name) {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		checked++
		for _, p := range problems(name, string(content)) {
			t.Errorf("%s: test data has to be invented; see TESTING.md", p)
		}
		return nil
	})
	require.NoError(t, err)
	assert.Greater(t, checked, 100)
}

// The samples are put together here, so that this file passes the check and no
// scanner takes them for leaked credentials.
func TestProblems(t *testing.T) {
	random := func(n int) string { return strings.Repeat("a8Kq3ZvT7mW2xR9c", 8)[:n] }
	hex := func(n int) string { return strings.Repeat("9f3a7c1e5b8d2046", 4)[:n] }
	quoted := func(key, value string) string { return fmt.Sprintf(`{"%s": "%s"}`, key, value) }

	for name, content := range map[string]string{
		"AWS":                      "AK" + "IA" + "Q3ZVT7MW2XR9CK4B",
		"Datadog API key":          quoted("api_key", hex(32)),
		"Datadog application key":  "DD_APP_KEY=" + hex(40),
		"GitHub":                   "gh" + "p_" + random(36),
		"GitLab":                   "gl" + "pat-" + random(20),
		"Google":                   "AI" + "za" + random(35),
		"incident.io":              "in" + "c_" + random(64),
		"JSON web token":           "ey" + "J" + random(20) + ".ey" + "J" + random(30) + "." + random(43),
		"PagerDuty API key":        "Authorization: Token token=" + random(20),
		"PagerDuty routing key":    quoted("routing_key", random(32)),
		"private key":              "-----BEGIN PRIVATE " + "KEY-----\n" + random(64),
		"private key in JSON":      `-----BEGIN RSA PRIVATE ` + `KEY-----\n` + random(64),
		"Slack bot":                "xo" + "xb-1234567890-" + random(24),
		"Slack webhook":            "https" + "://hooks.slack" + ".com/services/" + random(9) + "/" + random(24),
		"Teams workflow":           "https://a.example.com/workflows/1?sp=run&sig=" + random(43),
		"signing secret":           "wh" + "sec_" + random(32),
		"model provider":           "s" + "k-" + random(48),
		"host of a business":       "https" + "://grafana.acme" + ".io/d/1",
		"address with credentials": "https://me:secret@acme" + ".com/",
		"email":                    quoted("email", "jane.doe@acme"+".com"),
		"GitHub's private email":   "1234+jane" + "@users.noreply.github.com",
		"PagerDuty account":        "see acme.pager" + "duty.com",
		"Slack ID":                 quoted("channel", "C"+"08KQ3ZVT7M"),
		"name of a person":         quoted("real_name", "Jane"+" Doe"),
		"name of a company":        quoted("team_domain", "ac"+"me"),
	} {
		t.Run(name, func(t *testing.T) {
			found := problems("file.txt", "first line\n"+content)
			require.NotEmpty(t, found)
			assert.Contains(t, found[0], "file.txt:2: ")
			assert.NotContains(t, strings.Join(found, "\n"), content, "the value isn't printed")
		})
	}

	for name, content := range map[string]string{
		"counted up":            quoted("channel", "C"+"0123456789"),
		"stand-ins":             "gh" + "p_test " + "xo" + "xb-example",
		"repeated characters":   "gh" + "p_" + strings.Repeat("ab", 18),
		"invented credential":   "xo" + "xb-1234567890-EXAMPLE" + random(24),
		"commit":                `"sha": "` + hex(40) + `"`,
		"example domains":       "https://api.example.com/ https://git.example/ dev@example.org",
		"cluster addresses":     "http://prometheus:9090 http://prometheus.monitoring.svc:9090 http://10.0.0.1:8080 http://[::1]/",
		"public API":            "https://api.pagerduty.com/incidents and app.datadoghq.com and us5.datadoghq.com",
		"example account":       "https://example-team.slack.com/archives/C000000001",
		"repository":            "git@github.com:example/repo.git",
		"label of a Kubernetes": "app.kubernetes.io/name: example",
		"invented names":        `{"real_name": "Example Person", "team_domain": "example"}`,
	} {
		t.Run(name, func(t *testing.T) { assert.Empty(t, problems("file.txt", content)) })
	}

	for _, content := range []string{"see acme.pager" + "duty.com", "https" + "://acme" + ".io/x", "somebody@acme" + ".io"} {
		assert.Empty(t, problems(refused, content))
		assert.Len(t, problems("file.txt", content), 1, "only known in the other file")
	}
	assert.Len(t, problems(refused, "https"+"://other-acme"+".io/x"), 1, "nothing else is known there")

	const incident = `{"event": {"agent": {"summary": "%s"}, "data": {"title": "Disk full", "assignees": [{"name": "%s"}]}}}`
	assert.Len(t, problems("a.json", fmt.Sprintf(incident, "Jane"+" Doe", "John"+" Doe")), 2, "names below agent and assignees")
	assert.Empty(t, problems("a.json", fmt.Sprintf(incident, "Example Person", "Test user")))
	assert.Len(t, problems("a.yaml", "kind: Pod\n---\nteam: {name: Ac"+"me}\n"), 1, "in the second document")
}
