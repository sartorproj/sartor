package skills

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const topSecret = "xoxb-top-secret"

// fakeTools puts programs into the PATH that write their arguments to one file and their
// standard input to another. It returns both files.
func fakeTools(t *testing.T, tools map[string]string) (arguments, input string) {
	t.Helper()
	dir := t.TempDir()
	arguments, input = filepath.Join(dir, "arguments"), filepath.Join(dir, "input")
	for name, script := range tools {
		content := "#!/usr/bin/env bash\necho \"" + name + " $*\" >>" + arguments + "\n" + strings.ReplaceAll(script, "INPUT", input)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755))
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return arguments, input
}

func scriptPath(name string) string {
	return filepath.Join(skill, "scripts", name)
}

func TestLook_ShowsNoValues(t *testing.T) {
	arguments, _ := fakeTools(t, map[string]string{
		"kubectl": `case "$*" in *can-i*) echo no ;; *"config view"*) echo https://cluster.example.com ;; *) exit 0 ;; esac`,
		"helm": `case "$*" in
*" list "*) printf 'NAME\tNAMESPACE\tREVISION\tUPDATED\tSTATUS\tCHART\nsartor\tsartor-system\t3\tnow\tdeployed\tsartor-0.3.10\n' ;;
*" status "*) echo 'STATUS: deployed' ;;
*" values "*) cat <<'V'
agent:
  token: ` + topSecret + `
  text: |
    ` + topSecret + `: more
      nested: ` + topSecret + `
  wrapped: "` + topSecret + `
    second: ` + topSecret + `"
list:
- name: ` + topSecret + `
  value: ` + topSecret + `
- ` + topSecret + `
mode: controller
ui:
  enabled: true
V
;;
esac`,
	})

	out, err := exec.Command("bash", scriptPath("look.sh"), "--context", "test").CombinedOutput()
	require.NoError(t, err, string(out))
	text := string(out)
	assert.NotContains(t, text, topSecret)
	assert.NotContains(t, text, "second")
	for _, want := range []string{
		"server:  https://cluster.example.com", "Something is missing", "Helm release sartor in sartor-system, revision 3",
		"    agent.token\n", "    agent.text\n", "    agent.wrapped\n", "    list\n", "    mode = controller\n", "    ui.enabled\n",
	} {
		assert.Contains(t, text, want)
	}
	for call := range strings.Lines(read(t, arguments)) {
		assert.NotRegexp(t, ` (create|apply|patch|delete|install|upgrade|use-context)( |$)`, strings.ReplaceAll(call, "can-i create", ""))
		if !strings.HasPrefix(call, "kubectl config") {
			assert.Contains(t, call, "context test", "every call names the cluster")
		}
	}
}

func TestLook_AsksForTheContext(t *testing.T) {
	arguments, _ := fakeTools(t, map[string]string{
		"kubectl": `case "$*" in *current*) echo two ;; *) printf 'one\ntwo\n' ;; esac`, "helm": "",
	})
	out, err := exec.Command("bash", scriptPath("look.sh")).CombinedOutput()
	require.NoError(t, err)
	assert.Contains(t, string(out), "  one ")
	assert.Contains(t, string(out), "* two ")
	assert.NotContains(t, read(t, arguments), "get nodes")
}

func TestSetSecret_OnlyForPeople(t *testing.T) {
	arguments, _ := fakeTools(t, map[string]string{"kubectl": ""})
	run := func(args ...string) string {
		cmd := exec.Command("bash", append([]string{scriptPath("set-secret.sh"), "--context", "test", "-n", "sartor-system"}, args...)...)
		cmd.Stdin = strings.NewReader("yes\n" + topSecret + "\n")
		out, err := cmd.CombinedOutput()
		require.Error(t, err)
		return string(out)
	}
	assert.Contains(t, run("sartor-integrations", "SARTOR_SLACK_BOT_TOKEN"), "Run this yourself in a terminal")

	out := run("sartor-integrations", "SARTOR_SLACK_BOT_TOKEN="+topSecret)
	assert.Contains(t, out, "Give only names here")
	assert.NotContains(t, out, topSecret)
	assert.NoFileExists(t, arguments)
}

func TestSetSecret_KeepsTheValueToItself(t *testing.T) {
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("needs a terminal from script(1)")
	}
	arguments, input := fakeTools(t, map[string]string{
		"kubectl": `case "$*" in *" patch "*) cat >>INPUT ;; *"get secret"*) exit 1 ;; *"config view"*) echo https://cluster.example.com ;; esac`,
	})

	out, code := inTerminal(t, "bash "+scriptPath("set-secret.sh")+" --context test -n sartor-system sartor-integrations SARTOR_SLACK_BOT_TOKEN",
		"yes: ", "yes", "(not shown): ", " "+topSecret+" ")
	require.Zero(t, code, out)
	assert.Contains(t, out, "https://cluster.example.com")
	assert.Contains(t, out, "Done.")
	assert.NotContains(t, out, topSecret)
	assert.NotContains(t, read(t, arguments), topSecret)
	assert.NotContains(t, read(t, arguments), "eG94Yi10b3Atc2VjcmV0")
	assert.Equal(t, "data:\n  SARTOR_SLACK_BOT_TOKEN: eG94Yi10b3Atc2VjcmV0\n", read(t, input), "without the spaces around it")

	t.Run("no", func(t *testing.T) {
		require.NoError(t, os.Remove(input))
		out, code := inTerminal(t, "bash "+scriptPath("set-secret.sh")+" --context test -n sartor-system sartor-integrations SARTOR_SLACK_BOT_TOKEN",
			"yes: ", "no")
		assert.NotZero(t, code)
		assert.Contains(t, out, "Nothing was changed.")
		assert.NoFileExists(t, input)
	})

	t.Run("random, for two Secrets", func(t *testing.T) {
		out, code := inTerminal(t, "bash "+scriptPath("set-secret.sh")+" --context test -n sartor-system --random --copy-to monitoring/other:token sartor-integrations SARTOR_ALERTMANAGER_TOKEN",
			"yes: ", "yes")
		require.Zero(t, code, out)
		first, second, ok := strings.Cut(strings.TrimPrefix(read(t, input), "data:\n"), "data:\n")
		require.True(t, ok)
		value := strings.TrimPrefix(first, "  SARTOR_ALERTMANAGER_TOKEN: ")
		assert.Len(t, strings.TrimSpace(value), 88, "64 characters in Base64")
		assert.Equal(t, "  token: "+value, second)
		assert.NotContains(t, out, strings.TrimSpace(value))
	})
}

// inTerminal runs a command in a terminal, and answers each prompt when it is shown.
func inTerminal(t *testing.T, command string, promptsAndAnswers ...string) (string, int) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "script", "-qefc", command, "/dev/null")
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())

	var out bytes.Buffer
	seen := 0
	chunk := make([]byte, 1024)
	for {
		n, err := stdout.Read(chunk)
		out.Write(chunk[:n])
		if len(promptsAndAnswers) > 0 && strings.Contains(out.String()[seen:], promptsAndAnswers[0]) {
			seen = out.Len()
			time.Sleep(100 * time.Millisecond) // The echo goes off right before the prompt.
			_, writeErr := io.WriteString(stdin, promptsAndAnswers[1]+"\n")
			require.NoError(t, writeErr)
			promptsAndAnswers = promptsAndAnswers[2:]
		}
		if err != nil {
			break
		}
	}
	_ = cmd.Wait()
	return out.String(), cmd.ProcessState.ExitCode()
}

func TestLook_MetricsAndAlertsServices(t *testing.T) {
	fakeTools(t, map[string]string{
		"kubectl": `case "$*" in *can-i*) echo no ;; *"config view"*) echo https://cluster.example.com ;; *"get services"*) printf '%s\n' 'prometheus-alertmanager http://prometheus-alertmanager.monitoring.svc:9093' 'prometheus-alertmanager http://prometheus-alertmanager.monitoring.svc:8080' 'prometheus http://prometheus.monitoring.svc:9090' 'prometheus http://prometheus.monitoring.svc:8080' ;; *) exit 0 ;; esac`,
		"helm":    "",
	})
	out, err := exec.Command("bash", scriptPath("look.sh"), "--context", "test").CombinedOutput()
	require.NoError(t, err, string(out))
	text := string(out)
	assert.Contains(t, text, "alerts:  http://prometheus-alertmanager.monitoring.svc:9093")
	assert.Contains(t, text, "metrics: http://prometheus.monitoring.svc:9090")
	assert.NotContains(t, text, ":8080", "the port of the config reloader is not a metrics or alerts port")
}

// Builds before alerts went to chat answer 501, which says nothing to a user.
func TestIntegration_ServerWithoutMessages(t *testing.T) {
	fakeTools(t, map[string]string{
		"kubectl": `case "$*" in
  *port-forward*) echo "Forwarding from 127.0.0.1:1234 -> 8080"; exec sleep 20 ;;
  *"keys create"*) echo sartor_abc_secret ;;
esac`,
		"curl": `cat >/dev/null; echo '{"title":"Not Implemented","status":501}'; exit 22`,
	})
	out, err := exec.CommandContext(t.Context(), "bash", "sartor-setup/scripts/test-integration.sh", "--context", "test", "slack", "--message", "C0123456789").CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "can't send messages about alerts yet")
	assert.NotContains(t, string(out), "secret")
}
