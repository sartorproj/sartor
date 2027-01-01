package workflows

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// program writes a stand-in for a program into bin.
func program(t *testing.T, bin, name, script string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/usr/bin/env bash\n"+script), 0o755)) //nolint:gosec
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

func commit(t *testing.T, dir string, files ...string) string {
	t.Helper()
	for _, file := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(t.Name()), 0o600))
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "-m", "change")
	return git(t, dir, "rev-parse", "HEAD")
}

func TestChangedFiles(t *testing.T) {
	origin, clone, bin := t.TempDir(), filepath.Join(t.TempDir(), "clone"), t.TempDir()
	git(t, origin, "init", "-q", "-b", "main")
	git(t, origin, "config", "uploadpack.allowAnySHA1InWant", "true")
	passed := commit(t, origin, "first")
	commit(t, origin, "replaced.go")
	commit(t, origin, "last.md", "größe.md")
	git(t, origin, "clone", "-q", "--depth=2", "file://"+origin, clone)
	program(t, bin, "gh", `[ "$2" = "repos/o/r/actions/workflows/ci.yml/runs?branch=main&event=push&status=success&per_page=1" ] || exit 1
echo "$PASSED"`)
	const everything = ".github/workflows/\n"

	for _, test := range []struct{ name, event, ref, passed, want string }{
		{"a pull request", "pull_request", "refs/pull/1/merge", "", "größe.md\nlast.md\n"},
		{"main since the last commit that passed", "push", "refs/heads/main", passed, "größe.md\nlast.md\nreplaced.go\n"},
		{"main without one", "push", "refs/heads/main", "", everything},
		{"main with one that is gone", "push", "refs/heads/main", strings.Repeat("1", 40), everything},
		{"a release", "push", "refs/tags/v1.0.0", passed, everything},
		{"by hand", "workflow_dispatch", "refs/heads/main", passed, everything},
		{"every week", "schedule", "refs/heads/main", passed, everything},
	} {
		t.Run(test.name, func(t *testing.T) {
			out, err := run(t, clone, bin, "", []string{"GITHUB_EVENT_NAME=" + test.event, "GITHUB_REF=" + test.ref,
				"GITHUB_REPOSITORY=o/r", "GITHUB_WORKFLOW_REF=o/r/.github/workflows/ci.yml@" + test.ref, "PASSED=" + test.passed},
				"changed-files.sh")
			require.NoError(t, err)
			assert.ElementsMatch(t, strings.SplitAfter(test.want, "\n"), strings.SplitAfter(out, "\n"))
		})
	}

	t.Run("a pull request without its base fails", func(t *testing.T) {
		shallow := filepath.Join(t.TempDir(), "shallow")
		git(t, origin, "clone", "-q", "--depth=1", "file://"+origin, shallow)
		_, err := run(t, shallow, bin, "", []string{"GITHUB_EVENT_NAME=pull_request"}, "changed-files.sh")
		assert.Error(t, err)
	})
}

func TestMoveTags(t *testing.T) {
	const image = "registry.example.com/sartor"
	const source = image + "@sha256:1"
	// The stand-in for the registry keeps the commit of the tag main in a file.
	const docker = `case "$3" in
  inspect)
    [ -s "$STATE/main" ] || exit 1
    echo "{\"linux/amd64\":{\"config\":{\"Labels\":{\"org.opencontainers.image.revision\":\"$(cat "$STATE/main")\"}}}}" ;;
  create)
    echo "${5##*:}" >>"$STATE/moved"
    [ "${5##*:}" != main ] || echo "$GITHUB_SHA" >"$STATE/main" ;;
esac`
	for _, test := range []struct {
		name, ref, tags, releases string
		main, status              string
		fixed, moved              []string
		fails                     bool
	}{
		{name: "the first image of main", ref: "refs/heads/main", tags: "main 0123456 sha-0123456",
			fixed: []string{"0123456", "sha-0123456"}, moved: []string{"main"}},
		{name: "a newer commit of main", ref: "refs/heads/main", tags: "main 0123456", main: "old", status: "ahead",
			fixed: []string{"0123456"}, moved: []string{"main"}},
		{name: "a late run of an older commit", ref: "refs/heads/main", tags: "main 0123456", main: "new", status: "behind",
			fixed: []string{"0123456"}},
		{name: "the same commit again", ref: "refs/heads/main", tags: "main 0123456", main: "this",
			fixed: []string{"0123456"}},
		{name: "main from another repository", ref: "refs/heads/main", tags: "main 0123456", main: "other", status: "gh: Not Found (HTTP 404)",
			fixed: []string{"0123456"}, moved: []string{"main"}},
		{name: "no comparison", ref: "refs/heads/main", tags: "main 0123456", main: "old", status: "gh: Server Error (HTTP 502)",
			fixed: []string{"0123456"}, fails: true},
		{name: "the newest release", ref: "refs/tags/v1.10.0", tags: "1.10.0 1.10 1 v1.10.0 sha-0123456 latest",
			releases: "v1.9.0 v1.10.0 v2.0.0-rc.1", fixed: []string{"1.10.0", "v1.10.0", "sha-0123456"}, moved: []string{"1.10", "1", "latest"}},
		{name: "a fix of an older release", ref: "refs/tags/v1.2.4", tags: "1.2.4 1.2 1 v1.2.4 latest",
			releases: "v1.2.3 v1.2.4 v1.3.0 v2.0.0", fixed: []string{"1.2.4", "v1.2.4"}, moved: []string{"1.2"}},
		{name: "an older release again", ref: "refs/tags/v0.2.0", tags: "0.2.0 0.2 v0.2.0 latest",
			releases: "v0.2.0 v0.2.1", fixed: []string{"0.2.0", "v0.2.0"}},
		{name: "a release candidate", ref: "refs/tags/v2.0.0-rc.1", tags: "2.0.0-rc.1 v2.0.0-rc.1",
			releases: "v1.0.0 v2.0.0-rc.1", fixed: []string{"2.0.0-rc.1", "v2.0.0-rc.1"}},
		{name: "a commit whose short name has only digits", ref: "refs/heads/main", tags: "1234567",
			fixed: []string{"1234567"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			state, bin := t.TempDir(), t.TempDir()
			program(t, bin, "docker", docker)
			program(t, bin, "sleep", "")
			program(t, bin, "gh", `echo "$STATUS"; case "$STATUS" in gh:*) exit 1 ;; esac`)
			program(t, bin, "git", `for tag in $RELEASES; do echo "0000 refs/tags/$tag"; done`)
			require.NoError(t, os.WriteFile(filepath.Join(state, "main"), []byte(test.main), 0o600))
			env := []string{"STATE=" + state, "STATUS=" + test.status, "RELEASES=" + test.releases,
				"GITHUB_REF=" + test.ref, "GITHUB_SHA=this", "GITHUB_REPOSITORY=o/r"}
			var tags strings.Builder
			for tag := range strings.FieldsSeq(test.tags) {
				tags.WriteString(image + ":" + tag + "\n")
			}

			fixed, err := run(t, "", bin, tags.String(), env, "move-tags.sh", "--fixed")
			require.NoError(t, err)
			assert.Equal(t, test.fixed, strings.Fields(strings.ReplaceAll(fixed, image+":", "")))

			_, err = run(t, "", bin, tags.String(), env, "move-tags.sh", source)
			if test.fails {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			moved, err := os.ReadFile(filepath.Join(state, "moved"))
			if !os.IsNotExist(err) {
				require.NoError(t, err)
			}
			assert.ElementsMatch(t, test.moved, strings.Fields(string(moved)))
		})
	}
}
