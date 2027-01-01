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
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
)

const limitStays = "The memory limit of container app stays at 2Gi in Git and isn't lowered to 780Mi, because Git is ahead of the 1Gi that is running"

// higherInGit has a memory limit of 2Gi in Git and 1Gi running. The recommendation is lower.
func higherInGit(t *testing.T) *mmFixture {
	t.Helper()
	fx := newMetricsModeFixture(t, mmTailoring("web"))
	fx.git.SetFile("main", mmPath, strings.Replace(mmManifest, "memory: 1Gi", "memory: 2Gi", 1))
	return fx
}

func (fx *mmFixture) keepHigher(t *testing.T, keep *bool) {
	t.Helper()
	atelier := &autoscalingv1alpha1.Atelier{}
	require.NoError(t, fx.client.Get(fx.ctx, types.NamespacedName{Name: "default"}, atelier))
	if atelier.Spec.PRSettings == nil {
		atelier.Spec.PRSettings = &autoscalingv1alpha1.PRSettingsConfig{}
	}
	atelier.Spec.PRSettings.KeepHigherGitValues = keep
	require.NoError(t, fx.client.Update(fx.ctx, atelier))
}

func (fx *mmFixture) later(t *testing.T) *autoscalingv1alpha1.Tailoring {
	t.Helper()
	fx.now = fx.now.Add(7 * time.Hour)
	_, tl := fx.reconcile(t, "web")
	return tl
}

func TestReconcile_KeepsHigherGitValues(t *testing.T) {
	fx := higherInGit(t)
	_, tl := fx.reconcile(t, "web")
	require.Len(t, fx.git.PullRequests(), 1)
	assert.Contains(t, fx.openFile(), "memory: 2Gi")
	assert.NotContains(t, fx.openFile(), "cpu: 250m", "other values change")
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, limitStays)
	assert.Equal(t, limitStays, condition(tl, engine.ConditionTypeHigherInGit).Message)
	assert.Contains(t, fx.git.Body(1), "- "+limitStays+".")
	assert.Nil(t, tl.Status.Changes[0].Written[0].Limits)

	commits := fx.git.Commits()
	for range 2 {
		tl = fx.later(t)
		assert.Equal(t, "CooldownActive", reason(tl, ConditionTypeReady))
		assert.Contains(t, condition(tl, ConditionTypeReady).Message, limitStays, "the reason stays visible")
	}
	tl = fx.nextWriteBack(t)
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, limitStays)
	assert.Equal(t, commits, fx.git.Commits(), "nothing goes back and forth")

	working := fx.reconciler.NewGitProvider
	fx.reconciler.NewGitProvider = func(provider.Config) (provider.Provider, error) { return nil, errors.New("502 Bad Gateway") }
	fx.editStatus(t, func(s *autoscalingv1alpha1.TailoringStatus) { s.LastPRUpdateTime.Time = fx.now })
	tl = fx.later(t)
	assert.Contains(t, condition(tl, ConditionTypeReady).Message, limitStays, "what was known last")
	assert.Equal(t, commits, fx.git.Commits())
	fx.reconciler.NewGitProvider = working

	fx.edit(t, func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Paused = true })
	assert.Nil(t, condition(fx.later(t), engine.ConditionTypeHigherInGit))
	fx.edit(t, func(tl *autoscalingv1alpha1.Tailoring) { tl.Spec.Paused = false })

	// Git has what is running again.
	fx.git.SetFile("main", mmPath, mmManifest)
	tl = fx.nextWriteBack(t)
	assert.Nil(t, condition(tl, engine.ConditionTypeHigherInGit))
	assert.NotContains(t, condition(tl, ConditionTypeReady).Message, "stays at")
	assert.Equal(t, "780Mi", tl.Status.Changes[0].Written[0].Limits.Memory.String())
}

func TestReconcile_NothingButHigherGitValues(t *testing.T) {
	fx := higherInGit(t)
	fx.git.SetFile("main", mmPath, strings.NewReplacer("cpu: 250m", "cpu: 1", "memory: 512Mi", "memory: 1Gi", "memory: 1Gi", "memory: 2Gi").Replace(mmManifest))
	_, tl := fx.reconcile(t, "web")
	assert.Empty(t, fx.git.PullRequests())
	assert.Zero(t, tl.Status.PRNumber)
	ready := condition(tl, ConditionTypeReady)
	assert.Equal(t, ReasonWriteBackSkipped, ready.Reason)
	for _, what := range []string{"cpu request", "memory request", "memory limit"} {
		assert.Contains(t, ready.Message, "The "+what+" of container app stays at")
	}
}

// An open pull request that lowers such a value sets it back at the next analysis, in the cooldown too.
func TestReconcile_SetsBackHigherGitValues(t *testing.T) {
	for name, next := range map[string]func(*mmFixture, *testing.T) *autoscalingv1alpha1.Tailoring{
		"during the cooldown": (*mmFixture).later, "after it": (*mmFixture).nextWriteBack,
	} {
		t.Run(name, func(t *testing.T) {
			fx := higherInGit(t)
			fx.keepHigher(t, new(false))
			_, tl := fx.reconcile(t, "web")
			require.NotContains(t, fx.openFile(), "memory: 2Gi", "the setting is off")
			assert.Nil(t, condition(tl, engine.ConditionTypeHigherInGit))
			was := tl.Status.Changes[0].Written[0]
			require.NotNil(t, was.Limits)
			commits := fx.git.Commits()
			fx.later(t)
			assert.Equal(t, commits, fx.git.Commits())

			fx.keepHigher(t, nil)
			tl = next(fx, t)
			assert.Equal(t, commits+1, fx.git.Commits())
			assert.Contains(t, fx.openFile(), "memory: 2Gi")
			now := tl.Status.Changes[0].Written[0]
			assert.Nil(t, now.Limits, "it isn't a value of this change any more")
			assert.Equal(t, was.Requests.CPU.String(), now.Requests.CPU.String())
			message := condition(tl, ConditionTypeReady).Message
			assert.Contains(t, message, "The memory limit of container app stays at 2Gi in Git")
			assert.Contains(t, fx.git.Body(1), "isn't running yet")
			for range 2 {
				fx.later(t)
			}
			fx.nextWriteBack(t)
			assert.Equal(t, commits+1, fx.git.Commits())
			assert.Len(t, fx.git.PullRequests(), 1)
		})
	}
}

// What is left next to the values that stay has to be worth a pull request on its own.
func TestReconcile_LittleLeftNextToHigherGitValues(t *testing.T) {
	for name, tt := range map[string]struct {
		cpu  float64
		open int
	}{"little": {0.21, 0}, "enough": {0.3, 1}} {
		t.Run(name, func(t *testing.T) {
			fx := higherInGit(t)
			fx.git.SetFile("main", mmPath, strings.NewReplacer("memory: 512Mi", "memory: 1Gi", "memory: 1Gi", "memory: 2Gi").Replace(mmManifest))
			fx.backend.set(func(b *metricsBackend) { b.cpuUsage = tt.cpu })
			_, tl := fx.reconcile(t, "web")
			require.Len(t, fx.git.PullRequests(), tt.open)
			ready := condition(tl, ConditionTypeReady)
			assert.Contains(t, ready.Message, "The memory request of container app stays at 1Gi in Git")
			if tt.open == 0 {
				assert.Equal(t, ReasonWriteBackSkipped, ready.Reason)
				assert.Contains(t, ready.Message, engine.SmallText)
				assert.Zero(t, fx.git.Commits())
			}
		})
	}
}
