// Package skills checks that the skills for coding agents only name what exists.
package skills

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const (
	skill = "sartor-setup"

	// chartDirEnv is a checkout of github.com/sartorproj/sartorproj-helm. Without it, what
	// is about the chart isn't checked.
	chartDirEnv = "SARTOR_CHART_DIR"

	docsPrefix  = "https://github.com/sartorproj/sartor/blob/main/"
	chartPrefix = "https://github.com/sartorproj/sartorproj-helm#"
)

var (
	variablePattern = regexp.MustCompile(`SARTOR_[A-Z0-9_]*[A-Z0-9]`)
	flagPattern     = regexp.MustCompile(`--([a-z][a-z-]*[a-z])`)
	serverPattern   = regexp.MustCompile(`/server ([a-z-]+ [a-z]+)([^|\n` + "`" + `]*)`)
	linkPattern     = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	fencePattern    = regexp.MustCompile("(?ms)^\\s*```(\\w*)\n(.*?)^\\s*```$")
	pathPattern     = regexp.MustCompile(`/api/v2(/[a-z][A-Za-z/-]*[A-Za-z])`)
	callPattern     = regexp.MustCompile(`call [A-Z]+ "(/[^"?]+)`)
	firstCell       = regexp.MustCompile("(?m)^\\| `([^`]+)` \\|")
	headingPattern  = regexp.MustCompile(`(?m)^#{1,6} (.+)$`)
)

// problems are names that don't exist, each with what is wrong. Those of the pending file
// may be missing, until they exist.
type problems map[string]string

func (p problems) check(name string, exists bool, what string) {
	if _, known := p[name]; !exists {
		p[name] = what
	} else if !known {
		p[name] = ""
	}
}

func (p problems) report(t *testing.T, pending map[string]string) {
	t.Helper()
	for name, problem := range p {
		reason, isPending := pending[name]
		switch {
		case problem != "" && !isPending:
			t.Errorf("%s: %s. Correct the skill, or add it to pending.txt if it comes with another change", name, problem)
		case problem == "" && isPending:
			t.Errorf("%s exists now (%s). Remove it from pending.txt", name, reason)
		}
	}
}

func TestFormat(t *testing.T) {
	content := read(t, filepath.Join(skill, "SKILL.md"))
	parts := strings.SplitN(content, "---\n", 3)
	require.Len(t, parts, 3, "SKILL.md begins with front matter")
	require.Empty(t, parts[0])

	var meta struct {
		Name          string `json:"name"`
		Description   string `json:"description"`
		License       string `json:"license"`
		Compatibility string `json:"compatibility"`
	}
	require.NoError(t, yaml.UnmarshalStrict([]byte(parts[1]), &meta))
	assert.Equal(t, skill, meta.Name, "the name is that of the directory")
	assert.Regexp(t, `^[a-z0-9]+(-[a-z0-9]+)*$`, meta.Name)
	assert.LessOrEqual(t, len(meta.Name), 64)
	assert.NotEmpty(t, meta.Description)
	assert.LessOrEqual(t, len(meta.Description), 1024)
	assert.LessOrEqual(t, len(meta.Compatibility), 500)
	assert.Less(t, strings.Count(content, "\n"), 500, "agents load all of it at once")
}

func TestVariables(t *testing.T) {
	code, docs := goCode(t), allDocs(t)
	found := problems{}
	for file, content := range skillFiles(t) {
		for _, name := range variablePattern.FindAllString(content, -1) {
			found.check(name, strings.Contains(code, `"`+name+`"`), "no variable in the code, but in "+file)
			found.check(name, strings.Contains(docs, name), "not in the docs, but in "+file)
		}
	}
	found.report(t, pendingNames(t))
	require.NotEmpty(t, found)
}

func TestFlags(t *testing.T) {
	code, docs := goCode(t), allDocs(t)
	found := problems{}
	check := func(flag, file string) {
		found.check("--"+flag, strings.Contains(code, `"`+flag+`"`), "no flag in the code, but in "+file)
		found.check("--"+flag, strings.Contains(docs, "--"+flag), "not in the docs, but in "+file)
	}
	for file, content := range skillFiles(t) {
		for _, call := range serverPattern.FindAllStringSubmatch(content, -1) {
			found.check("/server "+call[1], strings.Contains(docs, "server "+call[1]), "no such command in the docs, but in "+file)
			for _, flag := range flagPattern.FindAllStringSubmatch(call[2], -1) {
				check(flag[1], file)
			}
		}
	}
	for _, cell := range cells(section(t, "Flags")) {
		check(strings.TrimPrefix(cell, "--"), "settings.md")
	}
	found.report(t, pendingNames(t))
	require.NotEmpty(t, found)
}

func TestPathsOfTheAPI(t *testing.T) {
	var spec struct {
		Paths map[string]any `json:"paths"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(read(t, "../api/openapi/v2.yaml")), &spec))
	found := problems{}
	for file, content := range skillFiles(t) {
		for _, match := range slices.Concat(pathPattern.FindAllStringSubmatch(content, -1), callPattern.FindAllStringSubmatch(content, -1)) {
			path := strings.TrimSuffix(match[1], "/")
			found.check("/api/v2"+path, hasPath(spec.Paths, path), "not in the API, but in "+file)
		}
	}
	found.report(t, pendingNames(t))
	require.NotEmpty(t, found)
}

// hasPath tells whether the API has the path, or one that begins with it. A segment that is
// a parameter matches everything.
func hasPath[V any](paths map[string]V, path string) bool {
	want := strings.Split(path, "/")
	for candidate := range paths {
		have := strings.Split(candidate, "/")
		if len(have) >= len(want) && fits(have, want) {
			return true
		}
	}
	return false
}

func fits(have, want []string) bool {
	for i, segment := range want {
		if have[i] != segment && !strings.HasPrefix(have[i], "{") {
			return false
		}
	}
	return true
}

func TestLinks(t *testing.T) {
	chart := os.Getenv(chartDirEnv)
	found := problems{}
	for file, content := range skillFiles(t) {
		if filepath.Ext(file) != ".md" {
			continue
		}
		for _, match := range linkPattern.FindAllStringSubmatch(content, -1) {
			link := match[1]
			if anchor, ok := strings.CutPrefix(link, chartPrefix); ok {
				if chart != "" {
					found.check(link, hasAnchor(t, filepath.Join(chart, "README.md"), anchor), "no such heading, but in "+file)
				}
				continue
			}
			target, anchor, _ := strings.Cut(link, "#")
			if path, ok := strings.CutPrefix(target, docsPrefix); ok {
				target = filepath.Join("..", filepath.FromSlash(path))
			} else if strings.Contains(target, "://") {
				continue
			} else if target == "" {
				target = file
			} else {
				target = filepath.Join(filepath.Dir(file), target)
			}
			_, err := os.Stat(target)
			found.check(link, err == nil && hasAnchor(t, target, anchor), "no such page or heading, but in "+file)
		}
	}
	found.report(t, pendingNames(t))
	require.NotEmpty(t, found)
}

func TestValuesOfTheChart(t *testing.T) {
	names := cells(section(t, "Chart values"))
	require.NotEmpty(t, names)

	t.Run("only in one place", func(t *testing.T) {
		for file, content := range skillFiles(t) {
			if filepath.Ext(file) != ".md" || filepath.Base(file) == "settings.md" {
				continue
			}
			for _, name := range names {
				if strings.Contains(name, ".") && strings.Contains(content, name) {
					t.Errorf("%s names the value %s of the chart. Link to settings.md", file, name)
				}
			}
		}
	})

	t.Run("in the example", func(t *testing.T) {
		for _, name := range exampleValues(t) {
			assert.Contains(t, names, name, "the smallest installation uses a value that isn't in the table")
		}
	})

	t.Run("in the chart", func(t *testing.T) {
		chart := os.Getenv(chartDirEnv)
		if chart == "" {
			t.Skip("needs " + chartDirEnv)
		}
		var values map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(read(t, filepath.Join(chart, "values.yaml"))), &values))
		found := problems{}
		for _, name := range names {
			if field, ok := strings.CutPrefix(name, "atelier.spec."); ok {
				found.check(name, atelierHas(t, field), "no such field of an Atelier")
				continue
			}
			found.check(name, hasValue(values, strings.Split(name, ".")), "not in the values of the chart")
		}
		found.report(t, pendingNames(t))
	})
}

// Every name in the pending file is still in the skill, so that the file gets empty.
func TestPending(t *testing.T) {
	var all strings.Builder
	for _, content := range skillFiles(t) {
		all.WriteString(content)
	}
	for name := range pendingNames(t) {
		assert.Contains(t, all.String(), strings.TrimPrefix(name, "/api/v2"), "remove it from pending.txt")
	}
}

func hasValue(values map[string]any, path []string) bool {
	value, ok := values[path[0]]
	if !ok || len(path) == 1 {
		return ok
	}
	children, ok := value.(map[string]any)
	return ok && hasValue(children, path[1:])
}

func atelierHas(t *testing.T, field string) bool {
	t.Helper()
	var crd map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(read(t, "../config/crd/bases/autoscaling.sartorproj.io_ateliers.yaml")), &crd))
	versions := crd["spec"].(map[string]any)["versions"].([]any)
	schema := versions[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"]
	for _, name := range strings.Split("spec."+field, ".") {
		properties, _ := schema.(map[string]any)["properties"].(map[string]any)
		var ok bool
		if schema, ok = properties[name]; !ok {
			return false
		}
	}
	return true
}

// exampleValues are the values that the smallest installation sets.
func exampleValues(t *testing.T) []string {
	t.Helper()
	fence := fencePattern.FindStringSubmatch(section(t, "Smallest installation"))
	require.NotNil(t, fence)
	var values map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(fence[2]), &values))
	var names []string
	var walk func(prefix string, values map[string]any)
	walk = func(prefix string, values map[string]any) {
		for key, value := range values {
			if children, ok := value.(map[string]any); ok {
				walk(prefix+key+".", children)
			} else {
				names = append(names, prefix+key)
			}
		}
	}
	walk("", values)
	return names
}

// section returns a section of settings.md.
func section(t *testing.T, heading string) string {
	t.Helper()
	_, rest, ok := strings.Cut(read(t, filepath.Join(skill, "references", "settings.md")), "\n## "+heading+"\n")
	require.True(t, ok, "settings.md has no section %q", heading)
	text, _, _ := strings.Cut(rest, "\n## ")
	return text
}

// cells returns the names in the first column of a table.
func cells(table string) []string {
	matches := firstCell.FindAllStringSubmatch(table, -1)
	names := make([]string, 0, len(matches))
	for _, match := range matches {
		names = append(names, match[1])
	}
	return names
}

func hasAnchor(t *testing.T, file, anchor string) bool {
	t.Helper()
	if anchor == "" {
		return true
	}
	text := fencePattern.ReplaceAllString(read(t, file), "")
	return slices.ContainsFunc(headingPattern.FindAllStringSubmatch(text, -1), func(match []string) bool {
		return anchorOf(match[1]) == anchor
	})
}

// anchorOf returns the anchor that GitHub gives a heading.
func anchorOf(heading string) string {
	var anchor strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(heading)) {
		switch {
		case r == ' ':
			anchor.WriteRune('-')
		case r == '-', r == '_', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			anchor.WriteRune(r)
		}
	}
	return anchor.String()
}

// pendingNames are names that come with changes that aren't merged yet, each with the change.
func pendingNames(t *testing.T) map[string]string {
	t.Helper()
	pending := map[string]string{}
	for line := range strings.Lines(read(t, "pending.txt")) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, reason, ok := strings.Cut(line, "\t")
		require.True(t, ok, "pending.txt needs a tab between the name and the change: %q", line)
		pending[name] = strings.TrimSpace(reason)
	}
	return pending
}

func skillFiles(t *testing.T) map[string]string {
	t.Helper()
	return files(t, skill, func(string) bool { return true })
}

func goCode(t *testing.T) string {
	t.Helper()
	var all strings.Builder
	for _, dir := range []string{"../cmd", "../internal"} {
		for _, content := range files(t, dir, func(path string) bool {
			return strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go")
		}) {
			all.WriteString(content)
		}
	}
	return all.String()
}

func allDocs(t *testing.T) string {
	t.Helper()
	var all strings.Builder
	all.WriteString(read(t, "../README.md"))
	for _, content := range files(t, "../docs", func(path string) bool { return strings.HasSuffix(path, ".md") }) {
		all.WriteString(content)
	}
	return all.String()
}

func files(t *testing.T, dir string, wanted func(string) bool) map[string]string {
	t.Helper()
	found := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() && wanted(path) {
			found[path] = read(t, path)
		}
		return err
	}))
	return found
}

func read(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(content)
}
