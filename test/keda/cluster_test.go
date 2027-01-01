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

package keda

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/agentlink"
)

const (
	agentNamespace = "sartor-agent"
	shop           = "shop"
	// clockAhead is how much the clock of the image agentWrongClock is ahead.
	clockAhead = 20 * time.Minute

	agentNew        = "keda-test/agent:new"
	agentOld        = "keda-test/agent:old"
	agentWrongClock = "keda-test/agent:wrong-clock"
	appImage        = "keda-test/app:latest"
)

// cluster is a test cluster of kind with KEDA and a metrics server; see up.sh.
type cluster struct {
	t                *testing.T
	name, kubeconfig string
	// host is the address under which pods reach the machine that runs the tests.
	host, node string
	// keda is the version of KEDA.
	keda string
}

// noFallback is true for a KEDA that scales to a fallback after one failed read, so
// Sartor adds none, and no trigger next to one.
func (c *cluster) noFallback() bool { return !agentlink.FallsBackLate(c.keda) }

func openCluster(t *testing.T, name, env string) *cluster {
	t.Helper()
	path := os.Getenv(env)
	if path == "" {
		t.Skipf("%s is not set; see TESTING.md", env)
	}
	c := &cluster{t: t, name: name, kubeconfig: path}
	c.node = c.kubectl("get", "nodes", "-o", "jsonpath={.items[0].metadata.name}")
	c.keda = c.kubectl("-n", "keda", "get", "deployment", "keda-operator", "-o", `jsonpath={.metadata.labels.app\.kubernetes\.io/version}`)
	require.NotEmpty(t, c.keda)
	c.host = run(t, "", "docker", "network", "inspect", "kind", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}")
	for _, address := range strings.Fields(c.host) {
		if strings.Contains(address, ".") {
			c.host = address
		}
	}
	return c
}

// run returns what a command prints, without the space around it.
func run(t *testing.T, stdin, name string, args ...string) string {
	t.Helper()
	out, err := try(stdin, name, args...)
	require.NoError(t, err)
	return out
}

func try(stdin, name string, args ...string) (string, error) {
	return tryIn("", nil, stdin, name, args...)
}

func tryIn(dir string, env []string, stdin, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	var out, problems bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &problems
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, problems.String())
	}
	return strings.TrimSpace(out.String()), nil
}

func (c *cluster) try(args ...string) (string, error) {
	return try("", "kubectl", append([]string{"--kubeconfig", c.kubeconfig, "--request-timeout=20s"}, args...)...)
}

func (c *cluster) kubectl(args ...string) string {
	c.t.Helper()
	out, err := c.try(args...)
	require.NoError(c.t, err)
	return out
}

func (c *cluster) apply(manifests string) {
	c.t.Helper()
	run(c.t, manifests, "kubectl", "--kubeconfig", c.kubeconfig, "apply", "--server-side", "--force-conflicts", "-f", "-")
}

func (c *cluster) rollout(namespace, name string) {
	c.t.Helper()
	c.kubectl("-n", namespace, "rollout", "status", "deployment/"+name, "--timeout=3m", "--request-timeout=0")
}

// replicas returns how many pods the autoscaler wants, and how many are ready.
func (c *cluster) replicas() (map[string]pods, error) {
	text, err := c.try("-n", shop, "get", "deployments", "-o", "json")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct{ Name string }
			Spec     struct{ Replicas int }
			Status   struct{ ReadyReplicas int }
		}
	}
	if err := json.Unmarshal([]byte(text), &list); err != nil {
		return nil, err
	}
	out := map[string]pods{}
	for _, d := range list.Items {
		out[d.Metadata.Name] = pods{d.Spec.Replicas, d.Status.ReadyReplicas}
	}
	return out, nil
}

type pods struct{ wanted, ready int }

// answer is what the agent tells KEDA, read through the API server.
type answer struct {
	Pods       int
	Reason     string
	ValidUntil *time.Time
}

func (c *cluster) answer(workload string) (a answer, err error) {
	text, err := c.try("get", "--raw", fmt.Sprintf("/api/v1/namespaces/%s/services/sartor-forecast:8082/proxy/v1/%s/%s",
		agentNamespace, shop, workload))
	if err != nil {
		return a, err
	}
	return a, json.Unmarshal([]byte(text), &a)
}

// wantAnswer waits until every workload with the trigger gets this answer.
func (c *cluster) wantAnswer(reason string, pods int, workloads ...string) {
	c.t.Helper()
	c.wantAnswerWithin(3*time.Minute, reason, pods, workloads...)
}

func (c *cluster) wantAnswerWithin(timeout time.Duration, reason string, pods int, workloads ...string) {
	c.t.Helper()
	for _, name := range workloads {
		eventually(c.t, fmt.Sprintf("%s: the agent answers %d pods (%s) for %s", c.name, pods, reason, name), timeout, func() error {
			a, err := c.answer(name)
			if err == nil && (a.Reason != reason || a.Pods != pods) {
				err = fmt.Errorf("it answers %+v", a)
			}
			return err
		})
	}
}

func eventually(t *testing.T, what string, timeout time.Duration, check func() error) {
	t.Helper()
	start := time.Now()
	for {
		err := check()
		if err == nil {
			t.Logf("%s | %s, after %s", time.Now().UTC().Format(time.TimeOnly), what, time.Since(start).Round(time.Second))
			return
		}
		if time.Since(start) > timeout {
			require.NoError(t, err, "%s: not within %s", what, timeout)
		}
		time.Sleep(2 * time.Second)
	}
}

// binaries are built once for all tests.
var binaries struct {
	once              sync.Once
	dir               string
	server, serverOld string
	err               error
}

// oldRevision is the last one without forecasts, for tests with an older version.
const oldRevision = "15dc93fd5ad3537e48ed66d325af59c5489b09ad"

func build(t *testing.T, clusters ...*cluster) {
	t.Helper()
	binaries.once.Do(func() { binaries.err = buildAll() })
	require.NoError(t, binaries.err)
	for _, c := range clusters {
		run(t, "", "kind", "load", "docker-image", agentNew, agentOld, agentWrongClock, appImage,
			"--name", strings.TrimSuffix(c.node, "-control-plane"))
	}
}

func buildAll() error {
	dir, err := os.MkdirTemp("", "keda-test")
	if err != nil {
		return err
	}
	binaries.dir, binaries.server, binaries.serverOld = dir, filepath.Join(dir, "server"), filepath.Join(dir, "server-old")
	root, err := filepath.Abs("../..")
	if err != nil {
		return err
	}
	old := filepath.Join(dir, "old")
	overlay, err := wrongClock(dir)
	if err != nil {
		return err
	}
	if _, err := tryIn(root, nil, "", "git", "cat-file", "-e", oldRevision+"^{commit}"); err != nil {
		if _, err := tryIn(root, nil, "", "git", "fetch", "--depth=1", "origin", oldRevision); err != nil {
			return err
		}
	}
	if err := os.Mkdir(old, 0o750); err != nil {
		return err
	}
	if _, err := tryIn(root, nil, "", "sh", "-c", "git archive "+oldRevision+" | tar -x -C "+old); err != nil {
		return err
	}
	image := func(tag, source, pkg string, flags ...string) error {
		at := filepath.Join(dir, "image", strings.NewReplacer("/", "-", ":", "-").Replace(tag))
		if err := os.MkdirAll(at, 0o750); err != nil {
			return err
		}
		if err := compile(source, filepath.Join(at, "program"), pkg, flags...); err != nil {
			return err
		}
		_, err := try("FROM gcr.io/distroless/static:nonroot\nCOPY program /program\nUSER 65532:65532\nENTRYPOINT [\"/program\"]\n",
			"docker", "build", "-q", "-t", tag, "-f", "-", at)
		return err
	}
	return errors.Join(
		compile(root, binaries.server, "./cmd/server"), compile(old, binaries.serverOld, "./cmd/server"),
		image(agentNew, root, "./cmd/agent"), image(agentOld, old, "./cmd/agent"),
		image(agentWrongClock, root, "./cmd/agent", "-overlay="+overlay), image(appImage, root, "./test/keda/app"),
	)
}

func compile(dir, out, pkg string, flags ...string) error {
	args := append(append([]string{"build", "-trimpath"}, flags...), "-o", out, pkg)
	_, err := tryIn(dir, []string{"CGO_ENABLED=0", "GOOS=linux"}, "", "go", args...)
	return err
}

// wrongClock returns an overlay for go build with which time.Now is ahead. All of kind
// shares the clock of the machine, so the clock of a node can't be changed.
func wrongClock(dir string) (string, error) {
	root, err := try("", "go", "env", "GOROOT")
	if err != nil {
		return "", err
	}
	source := filepath.Join(root, "src/time/time.go")
	text, err := os.ReadFile(source)
	if err != nil {
		return "", err
	}
	const now = "\tsec, nsec, mono := runtimeNow()\n"
	if strings.Count(string(text), now) != 1 {
		return "", errors.New("time.Now has changed, so the test can't have a wrong clock")
	}
	changed := strings.Replace(string(text), now, now+fmt.Sprintf("\tsec += %d\n", int(clockAhead.Seconds())), 1)
	file, overlay := filepath.Join(dir, "time.go"), filepath.Join(dir, "overlay.json")
	list, err := json.Marshal(map[string]any{"Replace": map[string]string{source: file}})
	if err != nil {
		return "", err
	}
	return overlay, errors.Join(os.WriteFile(file, []byte(changed), 0o600), os.WriteFile(overlay, list, 0o600))
}
