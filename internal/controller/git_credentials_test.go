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

package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	fakegit "github.com/sartorproj/sartor/internal/gitops/provider/fake"
)

func gitSecret(data map[string]string) *corev1.Secret {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "github-token", Namespace: wbControllerNS}, Data: map[string][]byte{}}
	for k, v := range data {
		s.Data[k] = []byte(v)
	}
	return s
}

func TestAtelierChecksTheConfiguredGitProvider(t *testing.T) {
	atelier := wbAtelier("http://unused", "")
	atelier.Spec.GitProvider.Type = autoscalingv1alpha1.GitProviderGitLab
	atelier.Spec.GitProvider.BaseURL = "https://gitlab.example.com"
	git := fakegit.New("main", nil)
	var got provider.Config
	r := &AtelierReconciler{
		Client:              fake.NewClientBuilder().WithScheme(wbScheme(t)).WithObjects(gitSecret(map[string]string{"token": "example-token"})).Build(),
		ControllerNamespace: wbControllerNS,
		NewGitProvider: func(cfg provider.Config) (provider.Provider, error) {
			got = cfg
			return git, nil
		},
	}

	_, err := r.checkGitProviderConnection(context.Background(), atelier)
	require.NoError(t, err)
	assert.Equal(t, provider.Config{
		Type: provider.TypeGitLab, BaseURL: "https://gitlab.example.com", Secret: map[string][]byte{"token": []byte("example-token")},
	}, got)
	assert.Equal(t, []string{"CheckConnection"}, git.Calls)
}

func TestGitProviderCondition(t *testing.T) {
	at := func(d time.Duration) provider.Connection {
		expiry := time.Now().Add(d)
		return provider.Connection{TokenExpiresAt: &expiry}
	}
	soon := at(tokenExpiryNotice - time.Hour)
	tests := []struct {
		name            string
		connection      provider.Connection
		err             error
		status          metav1.ConditionStatus
		reason, message string
	}{
		{"connected", provider.Connection{}, nil, metav1.ConditionTrue, "Connected", "Git provider connection successful"},
		{"expires later", at(tokenExpiryNotice + time.Hour), nil, metav1.ConditionTrue, "Connected", "Git provider connection successful"},
		{"expires soon", soon, nil, metav1.ConditionTrue, engine.ReasonTokenExpiresSoon, "Git provider connection successful, but the token expires on " +
			soon.TokenExpiresAt.UTC().Format(time.DateOnly) + ": replace it in the Secret before then"},
		{"failed", provider.Connection{}, assert.AnError, metav1.ConditionFalse, "ConnectionFailed",
			"Failed to connect to Git provider: " + assert.AnError.Error()},
		{"credentials", provider.Connection{}, errors.New(`Get "https://user:secret@git.example.com/api?token=secret": EOF`), metav1.ConditionFalse,
			"ConnectionFailed", `Failed to connect to Git provider: Get "https://git.example.com/api": EOF`},
		// A condition longer than 32 KiB would fail the update of the status.
		{"long", provider.Connection{}, errors.New(strings.Repeat("é", 40000)), metav1.ConditionFalse, "ConnectionFailed",
			"Failed to connect to Git provider: " + strings.Repeat("é", 1965) + "..."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			atelier := &autoscalingv1alpha1.Atelier{ObjectMeta: metav1.ObjectMeta{Generation: 3}}
			(&AtelierReconciler{}).updateGitProviderStatus(atelier, tt.connection, tt.err)
			assert.Equal(t, tt.err == nil, atelier.Status.GitProviderConnected)
			c := meta.FindStatusCondition(atelier.Status.Conditions, engine.ConditionTypeGitProviderConnected)
			require.NotNil(t, c)
			assert.Equal(t, []string{string(tt.status), tt.reason, tt.message}, []string{string(c.Status), c.Reason, c.Message})
			assert.Equal(t, int64(3), c.ObservedGeneration)
		})
	}
}

func TestWriteBackLabels(t *testing.T) {
	ctx := context.Background()
	atelier := wbAtelier("http://unused", "")
	atelier.Spec.PRSettings.Labels = []string{"automation", "sartor"}

	t.Run("added when the pull request is opened", func(t *testing.T) {
		f := newWBFixture(t, true, atelier)
		tl := wbTailoring("130m")
		f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
		require.Len(t, f.git.PullRequests(), 1)
		assert.Equal(t, []string{"automation", "sartor"}, f.git.PullRequests()[0].Labels)
		assert.Empty(t, tl.Status.PRMessage)
	})

	t.Run("a failure is reported and does not fail the write-back", func(t *testing.T) {
		f := newWBFixture(t, true, atelier)
		f.git.LabelErr = assert.AnError
		tl := wbTailoring("130m")
		f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
		assert.Equal(t, "Ready", reason(tl, ConditionTypeReady))
		assert.Equal(t, "Created", reason(tl, ConditionTypePRCreated))
		assert.Equal(t, 1, tl.Status.PRNumber)
		want := "Pull request #1 was opened, but Sartor " + assert.AnError.Error()
		assert.Equal(t, want, tl.Status.PRMessage)

		f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
		assert.Equal(t, "Unchanged", reason(tl, ConditionTypePRCreated))
		assert.Equal(t, want, tl.Status.PRMessage, "the labels are still missing")

		f.git.SetPRState(1, "open", false, "Automation", "sartor")
		f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
		assert.Empty(t, tl.Status.PRMessage, "someone added the labels")
	})

	t.Run("a new pull request clears the message", func(t *testing.T) {
		f := newWBFixture(t, true, atelier)
		f.git.LabelErr = assert.AnError
		tl := wbTailoring("130m")
		f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
		require.NotEmpty(t, tl.Status.PRMessage)

		f.git.LabelErr = nil
		f.git.SetPRState(1, "closed", false)
		f.reconciler.reconcileGitOps(ctx, tl, atelier, wbLive(), logr.Discard())
		assert.Equal(t, 2, tl.Status.PRNumber)
		assert.Empty(t, tl.Status.PRMessage)
	})
}
