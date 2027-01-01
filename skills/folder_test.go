package skills

import (
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	webPattern = regexp.MustCompile(`https?://[^\s)"'` + "`" + `>]+`)
	// parentPattern is a parent directory, but not three dots.
	parentPattern = regexp.MustCompile(`(?m)(?:^|[^.\w])\.\.(?:[/"'\s)` + "`" + `]|$)`)
	// pathsPattern are paths that don't begin with a slash.
	pathsPattern = regexp.MustCompile(`(?m)(?:^|[^\w./$}-])((?:\./)?[\w.-]+(?:/[\w.*-]+)+)`)
	// varPathPattern is a path after a variable, a command substitution or a tilde.
	varPathPattern = regexp.MustCompile(`(?:\$[\w{}]+|\$\([^)]*\)|~)/((?:[\w.-]+/)*[\w.-]+)`)
	// absolutePattern are paths that begin with a slash.
	absolutePattern = regexp.MustCompile(`(?:^|[^\w./-])((?:/[\w.-]+){2,})`)
	// sourcePattern is a file that a script reads or runs.
	sourcePattern = regexp.MustCompile(`(?:^|[\s;|&])(?:bash|sh|source|\.)\s+"?([^"\s;|&]+)`)
	makePattern   = regexp.MustCompile(`(?:^|[\s` + "`" + `])make\s+([\w-]+)`)
	wordPattern   = regexp.MustCompile(`[\w.-]*\w`)
	// machinePattern are places that only some computers have, or only a checkout.
	machinePattern = regexp.MustCompile(`(?:^|[^\w.])(/(?:home|Users|root|agent|workspaces?|builds|opt|tmp|var|private|mnt)/[^\s"'` + "`" + `)]*|~/[^\s"'` + "`" + `)]*|\$\{?HOME\b|file://[^\s)]*|git (?:clone|rev-parse|archive|submodule)\b|gh\s+(?:repo\s+clone|api)\b)`)
)

// outside returns what a file of the skill refers to that isn't in the folder of the skill.
// People only have that folder. file is the path in the skill. inSkill and inRepo tell what
// exists as a path in the two, inSkillName and inRepoName what exists by file name, and
// isMakeTarget what the Makefile of the repository offers.
func outside(file, content string, inSkill, inRepo, inSkillName, inRepoName, isMakeTarget func(string) bool) []string {
	var found []string
	if path.Ext(file) == ".md" {
		var refs []string
		refs, content = linkRefs(file, content, inSkill)
		found = append(found, refs...)
	}
	content = webPattern.ReplaceAllString(content, "")
	found = append(found, parentPattern.FindAllString(content, -1)...)
	for _, match := range machinePattern.FindAllStringSubmatch(content, -1) {
		found = append(found, match[1])
	}
	found = append(found, pathRefs(content, inSkill, inRepo, inSkillName)...)
	found = append(found, wordRefs(content, inRepo, inSkillName, inRepoName, isMakeTarget)...)
	return found
}

// linkRefs are the links of a page that don't lead into the folder of the skill. It also
// returns the page without its links.
func linkRefs(file, content string, inSkill func(string) bool) ([]string, string) {
	var found []string
	for _, match := range linkPattern.FindAllStringSubmatch(content, -1) {
		target, _, _ := strings.Cut(match[1], "#")
		if target == "" || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "http://") {
			continue
		}
		if path.IsAbs(target) || !inSkill(path.Join(path.Dir(file), target)) {
			found = append(found, match[1])
		}
	}
	return found, linkPattern.ReplaceAllString(content, "]")
}

// pathRefs are paths in a text that lead out of the folder of the skill.
func pathRefs(content string, inSkill, inRepo, inSkillName func(string) bool) []string {
	var found []string
	for _, match := range pathsPattern.FindAllStringSubmatch(content, -1) {
		name := path.Clean(match[1])
		first, _, _ := strings.Cut(name, "/")
		parts := strings.Split(name, "/")
		// A long path to a file that isn't in the skill, such as sartor/docs/alerts.md.
		fileLike := len(parts) >= 3 && strings.Contains(parts[len(parts)-1], ".") && !inSkillName(parts[len(parts)-1])
		if inSkill(first) && !inSkill(name) || !inSkill(first) && inRepo(first) || suffixOutside(name, inSkill, inRepo) || fileLike {
			found = append(found, match[1])
		}
	}
	// A path after a variable counts by the name of its file.
	for _, match := range varPathPattern.FindAllStringSubmatch(content, -1) {
		tail := match[1]
		base := path.Base(tail)
		if (strings.HasSuffix(base, ".sh") || strings.HasSuffix(base, ".md")) && !inSkillName(base) ||
			strings.Contains(tail, ".") && suffixOutside(tail, inSkill, inRepo) {
			found = append(found, match[0])
		}
	}
	for _, match := range absolutePattern.FindAllStringSubmatch(content, -1) {
		if !allowedAbsolute(match[1]) {
			found = append(found, match[1])
		}
	}
	return found
}

// wordRefs are file names and commands in a text that aren't in the folder of the skill.
func wordRefs(content string, inRepo, inSkillName, inRepoName, isMakeTarget func(string) bool) []string {
	var found []string
	for _, match := range sourcePattern.FindAllStringSubmatch(content, -1) {
		target := strings.Trim(match[1], `"'`+"`")
		if (strings.Contains(target, "/") || strings.HasSuffix(target, ".sh")) && !inSkillName(path.Base(target)) {
			found = append(found, match[0])
		}
	}
	for _, match := range makePattern.FindAllStringSubmatch(content, -1) {
		if isMakeTarget(match[1]) {
			found = append(found, match[0])
		}
	}
	for _, loc := range wordPattern.FindAllStringIndex(content, -1) {
		word := content[loc[0]:loc[1]]
		// A word that a slash follows is a domain or a type, such as helm.sh/release.v1.
		followedBySlash := loc[1] < len(content) && content[loc[1]] == '/'
		switch {
		case inSkillName(word):
		case followedBySlash:
		case strings.HasSuffix(word, ".sh"):
			found = append(found, word)
		case len(word) >= 4 && inRepoName(word):
			found = append(found, word)
		case strings.Contains(word, ".") && inRepo(word):
			found = append(found, word)
		}
	}
	return found
}

// suffixOutside is true when the end of a path is in the repository, but not in the skill.
func suffixOutside(name string, inSkill, inRepo func(string) bool) bool {
	parts := strings.Split(name, "/")
	for i := range parts {
		suffix := strings.Join(parts[i:], "/")
		if inRepo(suffix) && !inSkill(suffix) && !inSkill(name) {
			return true
		}
	}
	return false
}

// allowedAbsolute are the absolute paths that a reader of the skill legitimately needs:
// the API of a cluster, devices, the programs of a shell script, and paths in the pods
// of the tools that Sartor connects to.
func allowedAbsolute(name string) bool {
	for _, prefix := range []string{"/api/", "/dev/", "/usr/bin/", "/bin/", "/etc/alertmanager/", "/alert-routes/", "/integrations/", "/data/"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func existsIn(dir string) func(string) bool {
	return func(name string) bool {
		if !filepath.IsLocal(name) {
			return false
		}
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
}

// fileNames are the names of the regular files under a directory.
func fileNames(t *testing.T, root string) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	require.NoError(t, filepath.WalkDir(root, func(p string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() && (entry.Name() == ".git" || entry.Name() == "node_modules" || entry.Name() == "bin") {
			return filepath.SkipDir
		}
		if err == nil && entry.Type().IsRegular() {
			names[entry.Name()] = true
		}
		return err
	}))
	return names
}

func makeTargets(t *testing.T) map[string]bool {
	t.Helper()
	pattern := regexp.MustCompile(`^([A-Za-z0-9][\w-]*)\s*:`)
	targets := map[string]bool{}
	for line := range strings.Lines(read(t, "../Makefile")) {
		if match := pattern.FindStringSubmatch(line); match != nil && !strings.Contains(line, ":=") {
			targets[match[1]] = true
		}
	}
	return targets
}

func outsideOf(t *testing.T, file, content string) []string {
	t.Helper()
	skillNames, repoNames, targets := fileNames(t, skill), fileNames(t, ".."), makeTargets(t)
	return outside(file, content, existsIn(skill), existsIn(".."),
		func(name string) bool { return skillNames[name] },
		func(name string) bool { return repoNames[name] },
		func(name string) bool { return targets[name] })
}

func TestStaysInItsFolder(t *testing.T) {
	require.NoError(t, filepath.WalkDir(skill, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && !entry.Type().IsRegular() {
			t.Errorf("%s is a link or something else that isn't a file", path)
		}
		return err
	}))
	for file, content := range skillFiles(t) {
		name, err := filepath.Rel(skill, file)
		require.NoError(t, err)
		for _, reference := range outsideOf(t, filepath.ToSlash(name), content) {
			t.Errorf("%s refers to %q, which people who only have the folder of the skill don't have", file, reference)
		}
	}
}

// What the test above has to find, and what it has to leave alone.
func TestOutside(t *testing.T) {
	for name, tc := range map[string]struct {
		file, content string
		want          bool
	}{
		"link to the docs of the repository": {"SKILL.md", "[Alerts](../../docs/alerts.md)", true},
		"link out of a subdirectory":         {"references/settings.md", "[x](../../install.sh)", true},
		"link to a file that isn't there":    {"SKILL.md", "[x](references/other.md)", true},
		"absolute link":                      {"SKILL.md", "[x](/docs/alerts.md)", true},
		"link to a file of this computer":    {"SKILL.md", "[x](file:///srv/sartor/README.md)", true},
		"path in the repository":             {"SKILL.md", "Read `docs/alerts.md` first", true},
		"path from the repository":           {"SKILL.md", "bash skills/sartor-setup/scripts/look.sh", true},
		"path with a dot":                    {"scripts/look.sh", "kubectl apply -f ./config/agent", true},
		"file of the repository":             {"SKILL.md", "See go.mod", true},
		"script that isn't there":            {"SKILL.md", "bash scripts/other.sh", true},
		"parent in a script":                 {"scripts/look.sh", `. "$(dirname "$0")/../lib.sh"`, true},
		"parent without a slash":             {"scripts/look.sh", "cd ..", true},
		"parent in a text":                   {"SKILL.md", "`helm install sartor ../chart`", true},
		"home":                               {"scripts/look.sh", "cat ~/sartor/values.yaml", true},
		"variable with the home":             {"scripts/look.sh", `cat "${HOME}/values.yaml"`, true},
		"checkout on this computer":          {"scripts/look.sh", "cd /workspace/sartor", true},
		"a checkout is needed":               {"SKILL.md", "git clone https://github.com/sartorproj/sartor", true},
		"helper after a variable":            {"scripts/look.sh", `. "$here/lib.sh"`, true},
		"helper after a command":             {"scripts/look.sh", `. "$(dirname "$0")/lib.sh"`, true},
		"script with only a name":            {"SKILL.md", "bash other.sh", true},
		"file of the docs with only a name":  {"SKILL.md", "See alertmanager.md in the docs", true},
		"path with a name in front":          {"SKILL.md", "Read sartor/docs/alerts.md", true},
		"file without a dot":                 {"SKILL.md", "See `Makefile`", true},
		"licence file":                       {"SKILL.md", "See LICENSE", true},
		"make in the repository":             {"SKILL.md", "`make manifests`", true},
		"clone with gh":                      {"SKILL.md", "gh repo clone sartorproj/sartor", true},
		"absolute path":                      {"scripts/look.sh", "cat /srv/sartor/values.yaml", true},

		"link in the skill":         {"SKILL.md", "[x](references/settings.md#flags)", false},
		"link back to the skill":    {"references/settings.md", "[x](../SKILL.md#secrets)", false},
		"link in the same file":     {"SKILL.md", "[x](#secrets)", false},
		"web page":                  {"SKILL.md", "[x](https://github.com/sartorproj/sartor/blob/main/docs/alerts.md) https://example.com/docs/x", false},
		"script of the skill":       {"SKILL.md", "`bash scripts/look.sh`", false},
		"resources of a cluster":    {"SKILL.md", "kubectl exec deploy/sartor-server -- /server clusters list; get svc/sartor-ui", false},
		"path of the API":           {"SKILL.md", "http://127.0.0.1:5173/api/v2/integrations/ID and `/api/v2/alerts`", false},
		"devices, and three dots":   {"scripts/look.sh", "echo ... >/dev/null # and so on ...", false},
		"file that the user makes":  {"SKILL.md", "-f sartor-values.yaml", false},
		"script after a variable":   {"scripts/look.sh", `bash "$here/scripts/look.sh"`, false},
		"the word source in a text": {"SKILL.md", "the source in the settings", false},
		"make sure":                 {"SKILL.md", "make sure it runs", false},
	} {
		t.Run(name, func(t *testing.T) {
			found := outsideOf(t, tc.file, tc.content)
			assert.Equal(t, tc.want, len(found) > 0, "%q", found)
		})
	}
}

// No name of a service in the skill may be missing its trailing dot: with the search
// domains of a resolver, that name can go to a server outside the cluster.
func TestServiceAddress(t *testing.T) {
	all := skillFiles(t)
	files := make([]string, 0, len(all)+2)
	files = append(files, "../docs/getting-started.md", "../docs/alertmanager.md")
	for file := range all {
		files = append(files, file)
	}
	for _, file := range files {
		content := read(t, file)
		assert.False(t, strings.Contains(strings.ReplaceAll(content, "svc.cluster.local.", ""), "svc.cluster.local"), file)
	}
}

// Until a release supports these modes, the smallest installation names the builds
// that were tested with the published chart, so that nobody has to ask for one.
func TestSmallestInstallationNamesBuilds(t *testing.T) {
	for _, name := range []string{"server.image.tag", "agent.image.tag", "ui.image.tag"} {
		assert.Contains(t, exampleValues(t), name)
	}
	fence := fencePattern.FindStringSubmatch(section(t, "Smallest installation"))
	require.NotNil(t, fence)
	assert.Contains(t, fence[2], "6d8e6e5")
	assert.Contains(t, fence[2], "96e1dfd")
}

// The scripts run from a copy of the folder alone, from any directory.
func TestRunsFromACopy(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "with a space", skill)
	require.NoError(t, os.CopyFS(dir, os.DirFS(skill)))
	fakeTools(t, map[string]string{
		"kubectl": `case "$*" in *get-contexts*) echo test ;; *"config view"*) echo https://cluster.example.com ;; esac`,
		"helm":    "", "curl": "",
	})
	for script, want := range map[string]string{
		"look.sh":             "test  https://cluster.example.com",
		"set-secret.sh":       "Usage: set-secret.sh",
		"test-integration.sh": "Usage: test-integration.sh",
	} {
		cmd := exec.Command("bash", filepath.Join(dir, "scripts", script))
		cmd.Dir = t.TempDir()
		out, _ := cmd.CombinedOutput()
		assert.Contains(t, string(out), want)
	}
	assert.Len(t, files(t, dir, func(string) bool { return true }), len(skillFiles(t)))
}

func TestInstall(t *testing.T) {
	const root = "sartor-main"
	// archive makes what GitHub sends, with these files.
	archive := func(t *testing.T, contents map[string]string) string {
		dir := t.TempDir()
		for name, content := range contents {
			file := filepath.Join(dir, root, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
			require.NoError(t, os.WriteFile(file, []byte(content), 0o644))
		}
		file := filepath.Join(t.TempDir(), "archive.tar.gz")
		out, err := exec.Command("tar", "-czf", file, "-C", dir, root).CombinedOutput()
		require.NoError(t, err, string(out))
		return file
	}
	newVersion := map[string]string{
		"README.md":                             "not for the skill",
		"skills/sartor-setup/SKILL.md":          "new",
		"skills/sartor-setup/scripts/look.sh":   "new",
		"skills/another-skill/SKILL.md":         "another",
		"skills/sartor-setup/references/a b.md": "new",
	}
	// run runs the installer with a curl that runs a script, where $file is the output.
	runWith := func(t *testing.T, tools map[string]string, curl string, args ...string) (string, error) {
		all := map[string]string{
			"curl": `while [ "$1" != -o ]; do shift; done; file=$2; ` + curl,
		}
		for name, script := range tools {
			all[name] = script
		}
		fakeTools(t, all)
		out, err := exec.Command("sh", append([]string{"install.sh"}, args...)...).CombinedOutput()
		return string(out), err
	}
	run := func(t *testing.T, curl string, args ...string) (string, error) {
		return runWith(t, nil, curl, args...)
	}
	// mvFailing refuses to write the new folder over the target and to put the old
	// folder back. With alsoBackup it also refuses to keep the old folder aside.
	realMv, err := exec.LookPath("mv")
	require.NoError(t, err)
	mvFailing := func(target string, alsoBackup bool) map[string]string {
		script := "last=${!#}\n"
		if alsoBackup {
			script += "case \"$last\" in *backup*) exit 1 ;; esac\n"
		}
		script += "if [ \"$last\" = \"" + target + "\" ]; then case \"$1\" in *\"/old\"|*\"/skills/\"*) exit 1 ;; esac; fi\n"
		script += "exec " + realMv + " \"$@\"\n"
		return map[string]string{"mv": script}
	}
	old := func(t *testing.T, dir string) {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, skill, "scripts"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, skill, "SKILL.md"), []byte("old"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, skill, "scripts", "gone.sh"), []byte("old"), 0o644))
	}
	content := func(t *testing.T, dir string) []string {
		found := files(t, dir, func(string) bool { return true })
		names := make([]string, 0, len(found))
		for name, text := range found {
			relative, err := filepath.Rel(dir, name)
			require.NoError(t, err)
			if relative == ".sartor-setup.manifest" {
				continue
			}
			names = append(names, relative+"="+text)
		}
		slices.Sort(names)
		return names
	}
	installed := []string{"sartor-setup/SKILL.md=new", "sartor-setup/references/a b.md=new", "sartor-setup/scripts/look.sh=new"}
	before := []string{"sartor-setup/SKILL.md=old", "sartor-setup/scripts/gone.sh=old"}
	v1 := archive(t, map[string]string{"skills/sartor-setup/SKILL.md": "one", "skills/sartor-setup/scripts/look.sh": "one"})
	v2 := archive(t, map[string]string{"skills/sartor-setup/SKILL.md": "new", "skills/sartor-setup/scripts/look.sh": "new"})
	readDir := func(t *testing.T, dir string) []os.DirEntry {
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		return entries
	}
	// backups are the entries beside the directory of the skills that begin with a dot.
	backups := func(t *testing.T, beside string) []string {
		entries, err := os.ReadDir(beside)
		require.NoError(t, err)
		var found []string
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".sartor-setup-backup.") {
				found = append(found, filepath.Join(beside, entry.Name()))
			}
		}
		return found
	}

	t.Run("new", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "not there", "skills")
		out, err := run(t, "cp "+archive(t, newVersion)+` "$file"`, dir)
		require.NoError(t, err, out)
		assert.Equal(t, installed, content(t, dir))
	})

	t.Run("in the home by default", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		out, err := run(t, "cp "+archive(t, newVersion)+` "$file"`)
		require.NoError(t, err, out)
		assert.Equal(t, installed, content(t, filepath.Join(home, ".agents", "skills")))
	})

	t.Run("update removes files that are gone", func(t *testing.T) {
		dir := t.TempDir()
		old(t, dir)
		out, err := run(t, "cp "+archive(t, newVersion)+` "$file"`, dir)
		require.NoError(t, err, out)
		assert.Equal(t, installed, content(t, dir))
	})

	good := archive(t, newVersion)
	for name, curl := range map[string]string{
		"no network":                "exit 6",
		"network lost halfway":      "head -c 100 " + good + ` >"$file"; exit 18`,
		"half a file without error": "head -c 100 " + good + ` >"$file"`,
		"not an archive":            `echo "<html>" >"$file"`,
		"a version without it":      "cp " + archive(t, map[string]string{"README.md": "x"}) + ` "$file"`,
		"stopped by the user":       "kill -INT $PPID; sleep 0.1; exit 1",
	} {
		t.Run(name, func(t *testing.T) {
			for _, existing := range []bool{false, true} {
				dir, want := t.TempDir(), []string{}
				if existing {
					old(t, dir)
					want = before
				}
				out, err := run(t, curl, dir)
				require.Error(t, err, out)
				assert.Equal(t, want, content(t, dir))
				entries, err := os.ReadDir(dir)
				require.NoError(t, err)
				assert.Len(t, entries, min(len(want), 1), "nothing else stays there")
			}
		})
	}

	t.Run("a link stays, and what it points to", func(t *testing.T) {
		dir, elsewhere := t.TempDir(), t.TempDir()
		old(t, elsewhere)
		require.NoError(t, os.Symlink(filepath.Join(elsewhere, skill), filepath.Join(dir, skill)))
		out, err := run(t, "cp "+good+` "$file"`, dir)
		require.Error(t, err)
		assert.Contains(t, out, "is a link to "+elsewhere)
		assert.Equal(t, before, content(t, elsewhere))
	})

	t.Run("the directory of the skills is a link", func(t *testing.T) {
		dir, elsewhere := filepath.Join(t.TempDir(), "skills"), t.TempDir()
		old(t, elsewhere)
		require.NoError(t, os.Symlink(elsewhere, dir))
		out, err := run(t, "cp "+good+` "$file"`, dir)
		require.NoError(t, err, out)
		assert.Equal(t, installed, content(t, elsewhere))
	})

	t.Run("something else with the name stays", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, skill), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, skill, "notes.txt"), []byte("mine"), 0o644))
		out, err := run(t, "cp "+good+` "$file"`, dir)
		require.Error(t, err, out)
		assert.Equal(t, []string{"sartor-setup/notes.txt=mine"}, content(t, dir))
	})

	t.Run("a changed old folder is kept beside the skills", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "skills")
		root := filepath.Dir(dir)
		out, err := run(t, "cp "+v1+` "$file"`, dir)
		require.NoError(t, err, out)
		skillmd := filepath.Join(dir, skill, "SKILL.md")
		require.NoError(t, os.WriteFile(skillmd, []byte(read(t, skillmd)+"mine\n"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, skill, "sartor-values.yaml"), []byte("mine"), 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, skill, "notes.txt"), []byte("mine"), 0o644))

		out, err = run(t, "cp "+v2+` "$file"`, dir)
		require.NoError(t, err, out)
		assert.Equal(t, []string{"sartor-setup/SKILL.md=new", "sartor-setup/scripts/look.sh=new"}, content(t, dir))
		kept := backups(t, root)
		require.Len(t, kept, 1)
		assert.Contains(t, out, "kept at "+filepath.Join(kept[0], skill))
		assert.Equal(t, "onemine\n", read(t, filepath.Join(kept[0], skill, "SKILL.md")))
		assert.Equal(t, "mine", read(t, filepath.Join(kept[0], skill, "sartor-values.yaml")))
	})

	t.Run("an unchanged old folder is replaced without a backup", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "skills")
		out, err := run(t, "cp "+v1+` "$file"`, dir)
		require.NoError(t, err, out)
		out, err = run(t, "cp "+v2+` "$file"`, dir)
		require.NoError(t, err, out)
		assert.NotContains(t, out, "kept at")
		assert.Empty(t, backups(t, filepath.Dir(dir)))
		assert.Equal(t, []string{"sartor-setup/SKILL.md=new", "sartor-setup/scripts/look.sh=new"}, content(t, dir))
	})

	t.Run("an old folder without a note that differs is kept", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "skills")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		old(t, dir)
		out, err := run(t, "cp "+v2+` "$file"`, dir)
		require.NoError(t, err, out)
		kept := backups(t, filepath.Dir(dir))
		require.Len(t, kept, 1)
		assert.Equal(t, before, content(t, kept[0]))
		assert.Equal(t, []string{"sartor-setup/SKILL.md=new", "sartor-setup/scripts/look.sh=new"}, content(t, dir))
	})

	t.Run("an old folder survives beside the skills when putting it back fails", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "skills")
		out, err := run(t, "cp "+v1+` "$file"`, dir)
		require.NoError(t, err, out)
		target := filepath.Join(dir, skill)

		out, err = runWith(t, mvFailing(target, false), "cp "+v2+` "$file"`, dir)
		require.Error(t, err, out)
		kept := backups(t, filepath.Dir(dir))
		require.Len(t, kept, 1)
		assert.Contains(t, out, "kept at "+filepath.Join(kept[0], skill))
		assert.Equal(t, "one", read(t, filepath.Join(kept[0], skill, "SKILL.md")))
		_, statErr := os.Stat(target)
		assert.ErrorIs(t, statErr, os.ErrNotExist)
		for _, entry := range readDir(t, dir) {
			assert.False(t, entry.IsDir() && strings.HasPrefix(entry.Name(), ".sartor-setup."), "working folder %s is left", entry.Name())
		}
	})

	t.Run("an interruption between the two moves loses nothing", func(t *testing.T) {
		for _, changed := range []bool{false, true} {
			dir := filepath.Join(t.TempDir(), "skills")
			out, err := run(t, "cp "+v1+` "$file"`, dir)
			require.NoError(t, err, out)
			if changed {
				require.NoError(t, os.WriteFile(filepath.Join(dir, skill, "notes.txt"), []byte("mine"), 0o644))
			}
			interrupt := map[string]string{"mv": realMv + ` "$@"; status=$?; kill -INT $PPID; sleep 0.1; exit $status`}
			out, err = runWith(t, interrupt, "cp "+v2+` "$file"`, dir)
			require.NoError(t, err, out)
			assert.Equal(t, "new", read(t, filepath.Join(dir, skill, "SKILL.md")))
			if changed {
				kept := backups(t, filepath.Dir(dir))
				require.Len(t, kept, 1)
				assert.Equal(t, "mine", read(t, filepath.Join(kept[0], skill, "notes.txt")))
			}
		}
	})

	t.Run("an old folder survives in the working folder when keeping it aside fails", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "skills")
		out, err := run(t, "cp "+v1+` "$file"`, dir)
		require.NoError(t, err, out)
		target := filepath.Join(dir, skill)

		out, err = runWith(t, mvFailing(target, true), "cp "+v2+` "$file"`, dir)
		require.Error(t, err, out)
		var work string
		for _, entry := range readDir(t, dir) {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), ".sartor-setup.") {
				work = filepath.Join(dir, entry.Name())
			}
		}
		require.NotEmpty(t, work, "the working folder with the old skill is gone")
		assert.Contains(t, out, filepath.Join(work, "old"))
		assert.Equal(t, "one", read(t, filepath.Join(work, "old", "SKILL.md")))
	})

	t.Run("a part of the installer does nothing", func(t *testing.T) {
		script := read(t, "install.sh")
		home := t.TempDir()
		t.Setenv("HOME", home)
		fakeTools(t, map[string]string{"curl": "exit 1"})
		for _, end := range []int{len(script) / 3, len(script) / 2, strings.LastIndex(script, "{ main"), strings.LastIndex(script, "{ main") + len("{ main"), strings.LastIndex(script, "; }")} {
			cmd := exec.Command("sh")
			cmd.Stdin = strings.NewReader(script[:end])
			_ = cmd.Run()
			entries, err := os.ReadDir(home)
			require.NoError(t, err)
			assert.Empty(t, entries)
		}
	})

	t.Run("wrong arguments", func(t *testing.T) {
		for _, args := range [][]string{{"--ref"}, {"--ref", "a b"}, {"--ref", "../other"}, {"--unknown"}, {"a", "b"}, {""}} {
			out, err := run(t, "exit 1", args...)
			require.Error(t, err)
			assert.NotContains(t, out, "download", "%q", args)
		}
	})
}

// The commands in the docs get files from main, which have to be there.
func TestCommandsInTheDocs(t *testing.T) {
	pattern := regexp.MustCompile(`https://raw\.githubusercontent\.com/sartorproj/sartor/main/(skills/\S+)`)
	matches := pattern.FindAllStringSubmatch(read(t, "../docs/getting-started.md"), -1)
	require.NotEmpty(t, matches)
	for _, match := range matches {
		assert.FileExists(t, filepath.Join("..", filepath.FromSlash(match[1])))
	}
	add := "npx skills add sartorproj/sartor --skill " + skill + " -g"
	assert.Contains(t, read(t, "../docs/getting-started.md"), add+"\n")
	assert.Contains(t, read(t, "../README.md"), add+"\n")
	assert.Contains(t, read(t, "../README.md"), "-a claude-code -y")
	assert.Contains(t, read(t, "../docs/getting-started.md"), "curl -fsSLo install.sh https://raw.githubusercontent.com/sartorproj/sartor/main/skills/install.sh && sh install.sh")
}
