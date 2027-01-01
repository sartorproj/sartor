// Package workflows tests which jobs of .github/workflows a change runs, and the
// scripts that they use.
package workflows

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const (
	root    = "../.."
	scripts = root + "/.github/scripts/"
)

// run runs a script in dir with the programs of bin before those of this machine.
func run(t *testing.T, dir, bin, stdin string, env []string, script string, args ...string) (string, error) {
	t.Helper()
	path, err := filepath.Abs(scripts + script)
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), path, args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	cmd.Env = append(cmd.Env, env...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	t.Log(stderr.String())
	return string(out), err
}

// areas returns what changes.sh turns on for the files.
func areas(t *testing.T, files ...string) string {
	t.Helper()
	out, err := run(t, "", "", strings.Join(files, "\n")+"\n", nil, "changes.sh")
	require.NoError(t, err)
	var on []string
	for line := range strings.Lines(out) {
		name, value, found := strings.Cut(strings.TrimSpace(line), "=")
		require.True(t, found, line)
		if value == "true" {
			on = append(on, name)
		}
	}
	return strings.Join(on, " ")
}

func TestChanges(t *testing.T) {
	const everything = "docs go product real_cluster ui"
	// The unit tests have those of the documentation.
	all := strings.TrimPrefix(everything, "docs ")
	for _, test := range []struct {
		name, want string
		files      []string
	}{
		{"nothing", "", nil},
		{"documentation", "docs", []string{"README.md", "docs/sign-in.md", "SECURITY.md", "hack/crds/README.md"}},
		{"a picture", "docs", []string{"docs/images/overview.png"}},
		{"the skill", "docs", []string{"skills/sartor-setup/SKILL.md", "skills/sartor-setup/scripts/check.sh"}},
		{"the test of the skill", "go", []string{"skills/skills_test.go"}},
		{"settings of GitHub", "docs", []string{".github/dependabot.yml", ".github/PULL_REQUEST_TEMPLATE.md"}},
		{"the UI", "ui", []string{"ui/src/main.tsx", "ui/api/v2.yaml", "ui/Dockerfile", "ui/README.md"}},
		{"the UI and documentation", "docs ui", []string{"ui/src/main.tsx", "README.md"}},
		{"a test", "go", []string{"internal/engine/engine_test.go", "internal/signin/testdata/keycloak-realm.json"}},
		{"a Markdown file that a test reads", "go", []string{"internal/scan/testdata/gpu.md"}},
		{"a test in the real cluster", "go real_cluster", []string{"internal/agent/apply/real_test.go"}},
		{"the real tools", "go product", []string{"test/integration-env/versions.env"}},
		{"the server", "go product", []string{"internal/server/apiv2/forecast.go"}},
		{"the API", "go product", []string{"api/openapi/v2.yaml"}},
		{"an image", "go product", []string{"Dockerfile.agent"}},
		{"changes of pods", "go product real_cluster", []string{"internal/agent/apply/apply.go"}},
		{"modules", "go product real_cluster", []string{"go.mod", "go.sum"}},
		{"manifests", "go product real_cluster", []string{"config/rbac/role.yaml"}},
		{"CRDs of operators", "go product real_cluster", []string{"hack/crds/sources.json"}},
		{"make", "go product real_cluster", []string{"Makefile"}},
		{"a file that no rule knows", "go product real_cluster", []string{"new/thing"}},
		{"the workflow that decides", all, []string{".github/workflows/ci.yml"}},
		{"a new workflow", all, []string{".github/workflows/new.yml"}},
		{"a workflow that doesn't run here", "go", []string{".github/workflows/live.yml", ".github/workflows/release.yml"}},
		{"the workflow of the UI", "go ui", []string{".github/workflows/ui-checks.yml"}},
		{"the workflow of the scans", "go product", []string{".github/workflows/security.yml"}},
		{"an action", all, []string{".github/actions/go/action.yml"}},
		{"a script", all, []string{".github/scripts/changes.sh"}},
		{"everything", all, []string{".github/workflows/"}},

		{"#153", "docs", []string{"CODE_OF_CONDUCT.md", "README.md", "SECURITY.md"}},
		{"#157", "go product real_cluster", []string{
			"internal/agent/podlogs/probes_test.go", "internal/agent/record/record_test.go",
			"internal/metrics/datadog/logs.go", "internal/metrics/source.go", "skills/folder_test.go"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, areas(t, test.files...))
		})
	}
}

// TestRealCluster compares the rules with what the tests in the real cluster import.
func TestRealCluster(t *testing.T) {
	const module = "github.com/sartorproj/sartor/"
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-test", "./internal/agent/apply")
	cmd.Dir = root
	out, err := cmd.Output()
	require.NoError(t, err)
	checked := 0
	for name := range strings.FieldsSeq(string(out)) {
		dir, found := strings.CutPrefix(name, module)
		if !found || strings.HasSuffix(dir, ".test") || strings.HasSuffix(dir, "_test") {
			continue
		}
		checked++
		assert.Contains(t, areas(t, dir+"/file.go"), "real_cluster", dir)
	}
	assert.Greater(t, checked, 10)
}

type workflow struct {
	// The parser reads the key "on" as a boolean.
	On   map[string]any `json:"true"`
	Jobs map[string]struct {
		If    string `json:"if"`
		Needs any    `json:"needs"`
	} `json:"jobs"`
}

func read(t *testing.T, name string) (w workflow, text string) {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, ".github/workflows", name))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(content, &w))
	return w, string(content)
}

// TestResult checks that "CI result" waits for every other job.
func TestResult(t *testing.T) {
	ci, _ := read(t, "ci.yml")
	var want []any
	for name := range ci.Jobs {
		if name != "result" {
			want = append(want, name)
		}
	}
	assert.ElementsMatch(t, want, ci.Jobs["result"].Needs)
	assert.Equal(t, "always()", ci.Jobs["result"].If)
}

// TestKEDA checks that the paths find the files of the forecast and its trigger.
func TestKEDA(t *testing.T) {
	keda, _ := read(t, "keda.yml")
	paths := keda.On["pull_request"].(map[string]any)["paths"].([]any)
	patterns := make([]*regexp.Regexp, 0, len(paths))
	for _, path := range paths {
		expression := regexp.QuoteMeta(path.(string))
		expression = strings.ReplaceAll(expression, `\*\*`, ".*")
		expression = strings.ReplaceAll(expression, `\*`, "[^/]*")
		patterns = append(patterns, regexp.MustCompile("^"+expression+"$"))
	}
	name := regexp.MustCompile(`(?i)(keda|forecast|trigger)[^/]*\.go$`)
	out, err := exec.CommandContext(t.Context(), "git", "-C", root, "ls-files").Output()
	if err != nil {
		t.Skip("not a clone: ", err)
	}
	for file := range strings.Lines(string(out)) {
		file = strings.TrimSpace(file)
		// How the models work doesn't change what KEDA gets.
		if !name.MatchString(file) || strings.HasPrefix(file, "internal/recommender/") || strings.HasSuffix(file, "_test.go") {
			continue
		}
		assert.Condition(t, func() bool {
			for _, pattern := range patterns {
				if pattern.MatchString(file) {
					return true
				}
			}
			return false
		}, "keda.yml doesn't run for %s", file)
	}
}

// TestPinned checks the actions, and that no workflow gives secrets to the code of a fork.
func TestPinned(t *testing.T) {
	files, err := filepath.Glob(root + "/.github/workflows/*.yml")
	require.NoError(t, err)
	actions, err := filepath.Glob(root + "/.github/actions/*/action.yml")
	require.NoError(t, err)
	require.NotEmpty(t, actions)
	uses := regexp.MustCompile(`(?m)^\s*(?:- )?uses: (.*)$`)
	pinned := regexp.MustCompile(`^(\./\S+|\S+@[0-9a-f]{40} # v\d\S*)$`)
	for _, file := range append(files, actions...) {
		content, err := os.ReadFile(file)
		require.NoError(t, err)
		assert.NotContains(t, string(content), "pull_request_target", file)
		for _, match := range uses.FindAllStringSubmatch(string(content), -1) {
			assert.Regexp(t, pinned, match[1], file)
		}
	}
}

func TestLintVersion(t *testing.T) {
	makefile, err := os.ReadFile(root + "/Makefile")
	require.NoError(t, err)
	version := regexp.MustCompile(`GOLANGCI_LINT_VERSION \?= (\S+)`).FindStringSubmatch(string(makefile))
	require.NotNil(t, version)
	_, ci := read(t, "ci.yml")
	assert.Contains(t, ci, "version: "+version[1]+"\n")
}
