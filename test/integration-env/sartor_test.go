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

package integrationenv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/messages"
)

const serverName = "sartor-server"

// sartor is the server in the cluster.
type sartor struct {
	t                        *testing.T
	c                        client.Client
	address, key, alertToken string
	token, workflow, run     string

	// Only with openStore.
	db    *database.DB
	store *messages.Store
}

func newSartor(t *testing.T, c client.Client) *sartor {
	t.Helper()
	rolledOut(t, c, client.ObjectKey{Namespace: namespace, Name: serverName})
	return &sartor{
		t: t, c: c, address: nodePort(t, c, 30080), key: secretValue(t, c, "sartor-api-keys", "api-key"),
		alertToken: credential(t, c, "alertmanager-token"),
		token:      secretValue(t, c, "sartor", "slack-token"), workflow: secretValue(t, c, "sartor", "teams-url"),
		run: time.Now().UTC().Format("150405"),
	}
}

func (s *sartor) request(ctx context.Context, method, path string, into any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, method, s.address+path, nil)
	if err != nil {
		return err
	}
	r.Header.Set("Authorization", "Bearer "+s.key)
	answer, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer func() { _ = answer.Body.Close() }()
	body, err := io.ReadAll(answer.Body)
	if err != nil {
		return err
	}
	if answer.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %s: %s", method, path, answer.Status, body)
	}
	return json.Unmarshal(body, into)
}

func (s *sartor) pods(ctx context.Context) ([]corev1.Pod, error) {
	var list corev1.PodList
	err := s.c.List(ctx, &list, client.InNamespace(namespace), client.MatchingLabels{"app": serverName})
	return list.Items, err
}

// replace rolls out a new pod, as a new version of Sartor does, and waits until
// the old one is gone.
func (s *sartor) replace(t *testing.T) {
	t.Helper()
	old, err := s.pods(t.Context())
	require.NoError(t, err)
	require.Len(t, old, 1)
	key := client.ObjectKey{Namespace: namespace, Name: serverName}
	var d appsv1.Deployment
	require.NoError(t, s.c.Get(t.Context(), key, &d))
	d.Spec.Template.Annotations = map[string]string{"example.com/restarted": time.Now().Format(time.RFC3339Nano)}
	require.NoError(t, s.c.Update(t.Context(), &d))
	rolledOut(t, s.c, key)
	eventually(t, "the old server is gone", time.Minute, func(ctx context.Context) error {
		pods, err := s.pods(ctx)
		if err == nil && (len(pods) != 1 || pods[0].Name == old[0].Name) {
			err = fmt.Errorf("there are %d pods", len(pods))
		}
		return err
	})
}

// scale changes how many servers there are and waits for it.
func (s *sartor) scale(t *testing.T, replicas int32) {
	t.Helper()
	key := client.ObjectKey{Namespace: namespace, Name: serverName}
	var d appsv1.Deployment
	require.NoError(t, s.c.Get(t.Context(), key, &d))
	d.Spec.Replicas = &replicas
	require.NoError(t, s.c.Update(t.Context(), &d))
	rolledOut(t, s.c, key)
	eventually(t, fmt.Sprintf("there are %d servers", replicas), time.Minute, func(ctx context.Context) error {
		pods, err := s.pods(ctx)
		if err == nil && len(pods) != int(replicas) {
			err = fmt.Errorf("there are %d pods", len(pods))
		}
		return err
	})
}

// checkLogs makes sure that the server never wrote a secret.
func (s *sartor) checkLogs() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pods, err := s.pods(ctx)
	require.NoError(s.t, err)
	signature := s.workflow[strings.LastIndex(s.workflow, "sig=")+len("sig="):]
	for _, pod := range pods {
		logs := s.kubectl(ctx, "logs", pod.Name, "--container=server")
		for _, container := range pod.Status.ContainerStatuses {
			if container.Name == "server" && container.RestartCount > 0 {
				logs += s.kubectl(ctx, "logs", pod.Name, "--container=server", "--previous")
			}
		}
		assert.Contains(s.t, logs, "Integration enabled")
		for name, secret := range map[string]string{"token": s.token, "signature": signature, "API key": s.key, "token of Alertmanager": s.alertToken} {
			assert.False(s.t, strings.Contains(logs, secret), "the %s is in the log of %s", name, pod.Name)
		}
	}
}

func (s *sartor) kubectl(ctx context.Context, args ...string) string {
	s.t.Helper()
	cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", os.Getenv(kubeconfigEnv), "--namespace", namespace}, args...)...)
	out, err := cmd.CombinedOutput()
	require.NoError(s.t, err, "kubectl %v: %s", args[0], out)
	return string(out)
}
