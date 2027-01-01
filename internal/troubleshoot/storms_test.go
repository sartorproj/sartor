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

package troubleshoot

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/alerts"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/alertmanager"
	"github.com/sartorproj/sartor/internal/integration/integrationtest"
	"github.com/sartorproj/sartor/internal/integration/slack"
	"github.com/sartorproj/sartor/internal/integration/teams"
	"github.com/sartorproj/sartor/internal/metrics"
)

// A rollout that doesn't come to an end is a failure, and not what caused it.
func TestCause_DeadlineIsNoCause(t *testing.T) {
	const deadline = "ProgressDeadlineExceeded"
	for name, c := range map[string]struct {
		before func(w *world)
		likely bool
	}{
		"nothing but the deadline": {func(w *world) {
			w.change(clusterchanges.Rollout, 12*time.Minute, deadline, "has timed out progressing", "[]")
		}, false},
		"the deadline, then a failure": {func(w *world) {
			w.change(clusterchanges.Rollout, 15*time.Minute, deadline, "has timed out progressing", "[]")
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "Back-off", "[]")
		}, false},
		"a bad image, that fails until the deadline and after": {func(w *world) {
			w.change(clusterchanges.Spec, 30*time.Minute, "", "", image)
			w.change(clusterchanges.Rollout, 30*time.Minute, "Started", "", "[]")
			w.change(clusterchanges.KubernetesEvent, 28*time.Minute, "BackOff", "Back-off", "[]")
			w.change(clusterchanges.Rollout, 20*time.Minute, deadline, "has timed out progressing", "[]")
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "Unhealthy", "Readiness probe failed", "[]")
		}, true},
		"a bad image, that fails until the deadline": {func(w *world) {
			w.change(clusterchanges.Spec, 30*time.Minute, "", "", image)
			w.change(clusterchanges.KubernetesEvent, 28*time.Minute, "BackOff", "Back-off", "[]")
			w.change(clusterchanges.Rollout, 20*time.Minute, deadline, "has timed out progressing", "[]")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.signals(quiet())
			c.before(w)
			e := w.investigated()
			t.Log(causeText(&e.Cause))
			assert.Equal(t, c.likely, e.Cause.Confidence == Likely)
		})
	}
}

// All critical alerts are named in what Slack and Teams really get.
func TestStorm_LastWordsAreComplete(t *testing.T) {
	slackFake := integrationtest.NewFake(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok": true, "channel": "C1", "ts": "1503435956.000247"}`)
	}))
	teamsFake := integrationtest.NewFake(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) }))
	settings := map[string]string{"SARTOR_SLACK_BOT_TOKEN": "xoxb-" + "invented-token", "SARTOR_TEAMS_WEBHOOK_URL": "https://flows.example.com/invoke"}
	client := func(p integration.Provider, fake *integrationtest.Fake) integration.Messenger {
		i, err := p.New(variables(settings), fake.Deps())
		require.NoError(t, err)
		return i.(integration.Messenger)
	}
	toSlack, toTeams := client(slack.Provider, slackFake), client(teams.Provider, teamsFake)
	for name, c := range map[string]struct {
		title string
		pages int
	}{
		"short":            {"down", 2},
		"long":             {"KubePodCrashLooping: payments-settlement-worker in production-eu-west-1 is waiting to start", 3},
		"escaped by chats": {strings.Repeat("&", 140), 0},
		"quotes":           {strings.Repeat(`"`, 140), 0},
		"backslashes":      {strings.Repeat(`\\`, 140), 0},
		"four bytes each":  {strings.Repeat("\U0001F525", 140), 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := &storm{total: 43, severities: map[string]int{}}
			for i := range 40 {
				s.alerts = append(s.alerts, heldAlert{name: oneLine(fmt.Sprintf("a%02d %s", i, c.title), 150) + " (east/shop/web)", severity: severityCritical, state: "resolved"})
			}
			for i := range 3 {
				s.alerts = append(s.alerts, heldAlert{name: fmt.Sprintf("w%d", i), severity: "warning", state: "resolved"})
			}
			pages := (&Troubleshooter{}).lastWords(s)
			if c.pages > 0 {
				assert.Len(t, pages, c.pages)
			}
			before, beforeTeams := len(slackFake.Requests()), len(teamsFake.Requests())
			for _, m := range pages {
				_, err := toSlack.Post(t.Context(), integration.Destination{Channel: "C1"}, m)
				require.NoError(t, err)
				_, err = toTeams.Post(t.Context(), integration.Destination{}, m)
				require.NoError(t, err)
			}
			for _, sent := range [][]integrationtest.Request{slackFake.Requests()[before:], teamsFake.Requests()[beforeTeams:]} {
				require.Len(t, sent, len(pages))
				all := ""
				for _, r := range sent {
					all += string(r.Body)
				}
				assert.NotContains(t, all, "Left out here")
				for i := range 40 {
					assert.Contains(t, all, fmt.Sprintf("• a%02d ", i))
				}
			}
		})
	}
}

type variables map[string]string

func (v variables) Get(name string) string { return v[name] }

// It ends after the router looked and before the summary is closed.
func TestStorm_AlertEndsWhileItCloses(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		t.Run(chat, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.route("r", 1, to(chat, "ops"))
			for i := range 21 {
				w.alert(fmt.Sprintf("a%02d", i), time.Minute)
			}
			w.told()
			w.refresh()
			w.waiting()
			w.exec("UPDATE alert_storms SET started_at = now() - interval '3 hours', refresh_at = now()")
			w.resolve("a20")
			require.NoError(t, w.storms(t.Context()))
			heard := strings.Join(w.waiting(), "\n")
			require.Contains(t, heard, "still fires")
			require.Zero(t, w.number("SELECT count(*) FROM alert_storms WHERE refresh_at IS NOT NULL"))
			w.look()
			w.look()
			assert.Contains(t, strings.Join(w.waiting(), "\n"), "resolved a20", "people were told that it still fires")
		})
	}
}

// It ended in a storm, fires again while another channel has it, and comes back.
func TestStorm_MovedFiresAndComesBack(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("bank", 1, Content{Match: Match{Namespaces: []string{"bank"}}, Destinations: []Destination{{Integration: "threads", Channel: "bank"}}})
	w.route("r", 2, to("threads", "ops"))
	for i := range 21 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute)
	}
	w.told()
	w.refresh()
	w.waiting()
	w.exec("UPDATE alerts SET state = 'resolved', ended_at = now()")
	w.look()
	w.exec("UPDATE alert_notices SET counted_at = now() - interval '11 minutes'")
	w.refresh()
	require.Zero(t, w.number("SELECT count(*) FROM alert_storms WHERE refresh_at IS NOT NULL"))
	w.waiting()
	w.exec("UPDATE alerts SET namespace = 'bank' WHERE id = 'a20'")
	w.fireAgain("a20")
	w.told()
	t.Log(w.waiting())
	w.exec("UPDATE alerts SET namespace = 'shop', last_seen_at = now() WHERE id = 'a20'")
	w.told()
	assert.Contains(t, strings.Join(w.waiting(), "\n"), "alert/a20/threads/ops: firing")
}

// The route changes after an alert in the summary is over.
func TestStorm_RouteChangesAfterAlertEnds(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("r", 1, to("threads", "everybody"))
	for i := range 23 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute)
	}
	w.told()
	w.refresh()
	w.exec("UPDATE alerts SET name = 'vault' WHERE id = 'a20'")
	w.look()
	w.resolve("a20")
	w.look()
	w.waiting()
	require.NoError(t, w.routes.Delete(t.Context(), "r", nil))
	w.route("r2", 1, to("threads", "private"))
	w.look()
	w.exec("UPDATE alert_storms SET started_at = now() - interval '3 hours'")
	w.refresh()
	text := w.content("storm/1/threads/everybody/over/1").Text
	t.Log(text)
	assert.NotContains(t, text, "vault")
	assert.NotContains(t, text, "a21", "for comparison: this one fires")
}

// It is about another workload now, and the router didn't look at it yet.
func TestStorm_AlertMovesBeforeRouterLooks(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("bank", 1, Content{Match: Match{Namespaces: []string{"bank"}}, Destinations: []Destination{{Integration: "threads", Channel: "bank"}}})
	w.route("r", 2, to("plain", "everybody"))
	for i := range 21 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute)
	}
	w.told()
	w.exec("UPDATE alerts SET namespace = 'bank', name = 'vault' WHERE id = 'a20'")
	w.exec("UPDATE alert_storms SET refresh_at = now()")
	require.NoError(t, w.storms(t.Context()))
	text := w.content("storm/1/plain/everybody").Text
	assert.NotContains(t, text, "vault", text)
}

// It was critical and over before the router looked.
func TestRouter_CriticalBetweenLooks(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		t.Run(chat, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.route("r", 1, to(chat, "ops"))
			w.alert("a", time.Minute, "severity = 'warning'")
			w.told()
			for range 5 {
				w.resolve("a")
				w.look()
				w.fireAgain("a")
				w.look()
			}
			w.waiting()
			w.exec("UPDATE alerts SET severity = 'critical'")
			w.resolve("a")
			w.look()
			t.Log(w.waiting())
			w.fireAgain("a")
			w.look()
			assert.Contains(t, strings.Join(w.waiting(), "\n"), "severity")
		})
	}
}

// Critical in every state that a destination can be in.
func TestRouter_BecomesCritical(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		for name, prepare := range map[string]func(w *world){
			"told": func(*world) {},
			"over, and fires again as critical": func(w *world) {
				w.resolve("x")
				w.look()
				w.fireAgain("x")
			},
			"flapping and over": func(w *world) {
				for range 6 {
					w.resolve("x")
					w.look()
					w.fireAgain("x")
					w.look()
				}
				w.resolve("x")
				w.look()
				w.fireAgain("x")
			},
			"exactly the limit": func(w *world) {
				for range flapping - 1 {
					w.resolve("x")
					w.look()
					w.fireAgain("x")
				}
			},
			"while many others are critical": func(w *world) {
				for i := range 30 {
					w.alert(fmt.Sprintf("c%02d", i), time.Minute)
				}
				w.told()
				w.refresh()
			},
			"in a summary of warnings": func(w *world) {
				for i := range 30 {
					w.alert(fmt.Sprintf("b%02d", i), time.Hour, "severity = 'warning'")
				}
				w.exec("DELETE FROM alert_notices WHERE alert_id = 'x'")
				w.exec("DELETE FROM alert_watches WHERE alert_id = 'x'")
				w.exec("DELETE FROM messages")
				w.told()
				w.refresh()
				require.Equal(w, 1, w.number("SELECT count(*) FROM alert_notices WHERE alert_id = 'x' AND told_at IS NULL"))
			},
			"after a restart with the same routes": func(w *world) {
				require.NoError(w, w.DB.InTx(w.Context(), func(tx pgx.Tx) error { return lookAgain(w.Context(), tx) }))
			},
		} {
			t.Run(chat+"/"+name, func(t *testing.T) {
				w := newWorld(t)
				w.cluster()
				w.route("r", 1, to(chat, "ops"))
				w.alert("x", time.Minute, "severity = 'warning'")
				w.told()
				w.waiting()
				prepare(w)
				w.waiting()
				w.exec("UPDATE alerts SET severity = 'critical' WHERE id = 'x'")
				w.look()
				heard := w.waiting()
				t.Log(heard)
				own := ""
				for _, m := range heard {
					if strings.HasPrefix(m, "alert/x/") && (chat == "plain" || strings.Contains(m, "/reply/") || name == "in a summary of warnings") {
						own = m
					}
				}
				assert.NotEmpty(t, own)
				assert.Equal(t, 1, w.number("SELECT count(*) FROM alert_notices WHERE alert_id = 'x' AND severity = 'critical' AND told_at IS NOT NULL"))
			})
		}
	}
}

// While alerts wait for the router, the last words wait too, but not forever, and they never
// name one of those.
func TestStorm_LastWordsWaitForRouter(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("bank", 1, Content{Match: Match{Namespaces: []string{"bank"}}, Destinations: []Destination{{Integration: "threads", Channel: "bank"}}})
	w.route("r", 2, to("plain", "everybody"))
	for i := range 22 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute)
	}
	w.told()
	w.refresh()
	w.waiting()
	w.exec("UPDATE alerts SET namespace = 'bank', name = 'vault' WHERE id = 'a20'")
	w.exec("UPDATE alert_storms SET started_at = now() - interval '3 hours', refresh_at = now() - interval '10 seconds'")
	require.NoError(t, w.storms(t.Context()))
	assert.Empty(t, w.waiting())

	w.exec("UPDATE alert_storms SET refresh_at = now() - interval '2 minutes'")
	require.NoError(t, w.storms(t.Context()))
	text := w.content("storm/1/plain/everybody/over/1").Text
	assert.Contains(t, text, "a21")
	assert.NotContains(t, text, "vault")
	assert.NotContains(t, text, "a20")
	assert.Contains(t, text, "1 more: 1 still firing")
}

// It was over again before it came back, so there is nothing to hear.
func TestStorm_MovedFiresAndEndsBeforeItComesBack(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.route("bank", 1, Content{Match: Match{Namespaces: []string{"bank"}}, Destinations: []Destination{{Integration: "threads", Channel: "bank"}}})
	w.route("r", 2, to("threads", "ops"))
	for i := range 21 {
		w.alert(fmt.Sprintf("a%02d", i), time.Minute)
	}
	w.told()
	w.refresh()
	w.exec("UPDATE alerts SET state = 'resolved', ended_at = now()")
	w.look()
	w.exec("UPDATE alert_notices SET counted_at = now() - interval '11 minutes'")
	w.refresh()
	w.exec("UPDATE alerts SET namespace = 'bank' WHERE id = 'a20'")
	w.fireAgain("a20")
	w.told()
	w.resolve("a20")
	w.look()
	w.waiting()
	w.exec("UPDATE alerts SET namespace = 'shop', last_seen_at = now() WHERE id = 'a20'")
	w.told()
	assert.NotContains(t, strings.Join(w.waiting(), "\n"), "threads/ops: firing")
}

// ConfigMaps aren't recorded unless an agent is told to, and that alone doesn't make a change
// of the workload itself less likely.
func TestCause_ConfigMapsAreNotRecorded(t *testing.T) {
	const (
		memory    = `[{"path": "spec.template.spec.containers[name=app].resources.limits.memory", "before": "64Mi", "after": "24Mi"}]`
		restart   = `[{"path": "spec.template.metadata.annotations[kubectl.kubernetes.io/restartedAt]", "before": "a", "after": "b"}]`
		unchanged = `[{"path": "spec.template.spec.containers[name=app].image", "before": "web:v1", "after": "web:v1"}]`
		unknown   = `[{"path": "spec.template.spec.containers[name=app].image", "after": "web:v1"}]`
	)
	broken := func(fields string) func(w *world) {
		return func(w *world) {
			w.change(clusterchanges.Spec, 12*time.Minute, "", "", fields)
			w.change(clusterchanges.Rollout, 12*time.Minute, "Started", "", "[]")
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute-time.Second, "BackOff", "Back-off", "[]")
		}
	}
	only := func(fields string) func(w *world) {
		return func(w *world) {
			w.change(clusterchanges.Rollout, 12*time.Minute, "Started", "", fields)
			w.change(clusterchanges.KubernetesEvent, 11*time.Minute, "BackOff", "Back-off", "[]")
		}
	}
	for name, c := range map[string]struct {
		before        func(w *world)
		reason, kinds string
		confidence    Confidence
	}{
		"off, and the memory was lowered":              {broken(memory), "off", "{config}", Likely},
		"off, and only the rollout with another image": {only(image), "off", "{config}", Likely},
		"off, and a mere restart":                      {broken(restart), "off", "{config}", Possible},
		"off, and a rollout of the same image":         {only(unchanged), "off", "{config}", Possible},
		"off, and what was before isn't known":         {only(unknown), "off", "{config}", Possible},
		"off, and it failed long after the rollout": {func(w *world) {
			w.change(clusterchanges.Spec, 25*time.Minute, "", "", memory)
			w.change(clusterchanges.Rollout, 25*time.Minute, "Started", "", "[]")
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "Back-off", "[]")
		}, "off", "{config}", Possible},
		"off, and no rollout": {func(w *world) {
			w.change(clusterchanges.Spec, 12*time.Minute, "", "", memory)
			w.change(clusterchanges.KubernetesEvent, 11*time.Minute, "BackOff", "Back-off", "[]")
		}, "off", "{config}", Possible},
		"off, and another object was changed": {func(w *world) {
			broken(memory)(w)
			w.exec("UPDATE cluster_changes SET object_name = 'other' WHERE kind <> 'kubernetesEvent'")
		}, "off", "{config}", Possible},
		"all recording is off":    {broken(memory), "off", "{}", Possible},
		"others are off as well":  {broken(memory), "off", "{config,spec}", Possible},
		"the watch was lost":      {broken(memory), "watchFailed", "{config}", Possible},
		"they can't be read":      {broken(memory), "forbidden", "{config}", Possible},
		"the server refused some": {broken(memory), "refused", "{config}", Possible},
		"the agent was away":      {broken(memory), "agentAway", "{}", Possible},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.signals(quiet())
			c.before(w)
			w.exec("INSERT INTO recorder_gaps (cluster_id, from_at, reason, kinds) SELECT id, now() - interval '3 hours', '" + c.reason + "', '" + c.kinds + "' FROM clusters")
			e := w.investigated()
			text := causeText(&e.Cause)
			assert.Equal(t, c.confidence, e.Cause.Confidence, text)
			assert.Contains(t, text, "Not everything is known:")
			if c.kinds == "{config}" {
				assert.Contains(t, text, "ConfigMap", "it is still named")
			}
			if c.confidence == Possible && c.reason != "off" {
				assert.Contains(t, text, "something else can have changed, which wasn't recorded")
			}
		})
	}
}

// Alertmanager can send alerts that are over together with one that fires.
func TestRouter_CountsAlertsThatFire(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	receivers := integration.Load([]integration.Provider{alertmanager.Provider}, func(name string) (string, bool) {
		v, ok := map[string]string{"SARTOR_ALERTMANAGER_TOKEN": strings.Repeat("invented", 5), "SARTOR_ALERTMANAGER_CLUSTER": "east"}[name]
		return v, ok
	}, integration.Deps{})
	w.Alerts = alerts.New(alerts.Options{DB: w.db, Integrations: receivers, Log: logr.Discard()})
	w.route("r", 1, to("threads", "ops"))
	w.alert("a", time.Minute)
	w.told()
	w.waiting()
	count := func() string {
		for _, f := range w.content("alert/a/threads/ops").Facts {
			if f.Label == alertsLabel {
				return f.Value
			}
		}
		return ""
	}
	for _, old := range []string{"old1", "old2"} {
		w.signal("a", old, time.Hour)
		w.exec(`UPDATE alert_signals SET state = 'resolved', ends_at = now(), labels = '{"namespace": "shop"}' WHERE fingerprint = $1`, old)
	}
	w.look()
	assert.NotContains(t, strings.Join(w.waiting(), "\n"), "/reply/")
	assert.Equal(t, "3, of which 1 fires", count())

	w.signal("a", "second", time.Minute)
	w.look()
	assert.Contains(t, strings.Join(w.waiting(), "\n"), "2 alerts in this group fire now")
	assert.Equal(t, "4, of which 2 fire", count())

	// It isn't news when the same number fires again.
	w.exec("UPDATE alert_signals SET state = 'resolved', ends_at = now() WHERE fingerprint = 'second'")
	w.look()
	w.exec("UPDATE alert_signals SET state = 'firing', ends_at = NULL WHERE fingerprint = 'second'")
	w.look()
	assert.NotContains(t, strings.Join(w.waiting(), "\n"), "/reply/")
}

// ConfigMaps that aren't recorded are in the message, however many gaps there were before.
func TestCause_ManyGaps(t *testing.T) {
	w := newWorld(t)
	w.cluster()
	w.signals(quiet())
	for i := range 6 {
		w.exec(`INSERT INTO recorder_gaps (cluster_id, from_at, to_at, reason) SELECT id, now() - $1::interval, now() - $1::interval + interval '1 minute', 'agentAway' FROM clusters`,
			time.Duration(100-10*i)*time.Minute)
	}
	w.exec("INSERT INTO recorder_gaps (cluster_id, from_at, reason, kinds) SELECT id, now() - interval '30 minutes', 'off', '{config}' FROM clusters")
	w.investigated()
	assert.Contains(t, w.content("alert/a/threads/").Text, "Changes in the cluster: Changes of ConfigMaps since")
}

const configOff = "INSERT INTO recorder_gaps (cluster_id, from_at, reason, kinds) SELECT id, now() - interval '3 hours', 'off', '{config}' FROM clusters"

// Changes that must not be likely while ConfigMaps aren't recorded.
func TestCause_RestartIsNotItsRollout(t *testing.T) {
	const restart = `[{"path": "spec.template.metadata.annotations[kubectl.kubernetes.io/restartedAt]", "before": "a", "after": "b"}]`
	for name, before := range map[string]func(w *world){
		"it ran well for 15 minutes, failed, and was restarted at once": func(w *world) {
			w.change(clusterchanges.Spec, 27*time.Minute, "", "", image)
			w.change(clusterchanges.Rollout, 27*time.Minute, "Started", "", "[]")
			w.change(clusterchanges.Rollout, 26*time.Minute, "Completed", "", "[]")
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "Back-off", "[]")
			w.change(clusterchanges.Spec, 11*time.Minute+30*time.Second, "", "", restart)
			w.change(clusterchanges.Rollout, 11*time.Minute+30*time.Second, "Started", "", "[]")
		},
		"a restart 10 minutes after the change": func(w *world) {
			w.change(clusterchanges.Spec, 25*time.Minute, "", "", image)
			w.change(clusterchanges.Rollout, 25*time.Minute, "Started", "", "[]")
			w.change(clusterchanges.Rollout, 24*time.Minute, "Completed", "", "[]")
			w.change(clusterchanges.Spec, 14*time.Minute, "", "", restart)
			w.change(clusterchanges.Rollout, 14*time.Minute, "Started", "", image)
			w.change(clusterchanges.Rollout, 14*time.Minute, "Started", "", "[]")
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "Back-off", "[]")
		},
		"a restart with the rollout first": func(w *world) {
			w.change(clusterchanges.Spec, 25*time.Minute, "", "", image)
			w.change(clusterchanges.Rollout, 25*time.Minute, "Started", "", "[]")
			w.change(clusterchanges.Rollout, 14*time.Minute, "Started", "", "[]")
			w.change(clusterchanges.Spec, 14*time.Minute, "", "", restart)
			w.change(clusterchanges.KubernetesEvent, 12*time.Minute, "BackOff", "Back-off", "[]")
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.signals(quiet())
			before(w)
			w.exec(configOff)
			e := w.investigated()
			t.Log(causeText(&e.Cause))
			assert.NotEqual(t, Likely, e.Cause.Confidence)
		})
	}
}

// A critical alert that the router has to look at again while a summary is posted.
func TestStorm_NamesAlertThatRouterHadToLookAt(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		t.Run(chat, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.route("r", 1, to(chat, "ops"))
			for i := range 22 {
				w.alert(fmt.Sprintf("a%02d", i), time.Minute)
			}
			w.told()
			// Its evidence was just collected.
			w.exec("UPDATE alert_watches SET due_at = now() WHERE alert_id = 'a20'")
			w.exec("UPDATE alert_storms SET refresh_at = now()")
			require.NoError(t, w.storms(t.Context()))
			first := ""
			for range 3 {
				w.exec("UPDATE alert_storms SET told_at = now() - interval '1 hour'")
				w.refresh()
				for _, k := range w.waiting() {
					first += k + "\n"
				}
			}
			t.Log(first)
			all := ""
			for _, key := range []string{"storm/1/" + chat + "/ops", "storm/1/" + chat + "/ops/2"} {
				all += w.content(key).Text
			}
			assert.Contains(t, all, "a20", "it is only a number for up to 3 hours")
		})
	}
}

// Every critical alert is named at the end, whatever happened to it in between.
func TestStorm_AllCriticalAreNamed(t *testing.T) {
	for _, chat := range []string{"threads", "plain"} {
		t.Run(chat, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.route("r", 1, to(chat, "ops"))
			for i := range 150 {
				w.alert(fmt.Sprintf("a%03d", i), time.Minute, "title = repeat('&', 100) || id")
			}
			w.told()
			w.refresh()
			w.exec("UPDATE alerts SET state = 'resolved', ended_at = now() WHERE id >= 'a040' AND id < 'a120'")
			w.exec("UPDATE alerts SET state = 'lost', ended_at = now() WHERE id >= 'a120' AND id < 'a130'")
			w.exec("UPDATE alerts SET severity = 'warning' WHERE id >= 'a130' AND id < 'a135'")
			w.look()
			w.fireAgain("a050")
			w.exec("UPDATE alert_storms SET started_at = now() - interval '3 hours', refresh_at = now() - interval '5 minutes'")
			more, err := w.Troubleshooter.route(t.Context())
			require.NoError(t, err)
			t.Log("more", more)
			w.look()
			w.look()
			for _, m := range w.waiting() {
				if strings.HasPrefix(m, "storm") {
					t.Log(m)
				}
			}
			t.Log(w.number("SELECT count(*) FROM alert_storms"), w.number("SELECT count(*) FROM alert_storms WHERE refresh_at IS NOT NULL"))
			var text strings.Builder
			for i := 1; i < 40; i++ {
				text.WriteString(w.content(fmt.Sprintf("storm/1/%s/ops/over/%d", chat, i)).Text)
				text.WriteString(w.content(fmt.Sprintf("storm/1/%s/ops/2/over/%d", chat, i)).Text)
			}
			for i := 20; i < 150; i++ {
				id := fmt.Sprintf("a%03d", i)
				own := w.number("SELECT count(*) FROM messages WHERE alert_id = $1", id)
				if !strings.Contains(text.String(), id) && own == 0 && (i < 130 || i >= 135) {
					t.Errorf("%s is nowhere", id)
				}
			}
		})
	}
}

// The metrics don't always have the kill that an alert is about.
func TestCause_AlertSaysKill(t *testing.T) {
	const oom = "ContainerOOMKilled"
	unknown := metrics.SafetySignals{Restarts: new(int32(2)), ThrottledPercent: new(0.0)}
	backOff := func(w *world) {
		w.change(clusterchanges.KubernetesEvent, 10*time.Minute+30*time.Second, "BackOff", "Back-off restarting failed container app", "[]")
	}
	for name, c := range map[string]struct {
		rule, title string
		signals     metrics.SafetySignals
		before      func(w *world)
		confidence  Confidence
		kind        CauseKind
		says, not   string
	}{
		"and containers fail": {oom, "", unknown, backOff, Likely, OutOfMemory, "The container app needed more memory|" + saysKill + "|Containers fail again and again|restarted at least 2 times|tell this of every container: OOM kills", "restarts,"},
		"by its title":        {"Memory", "Container app ran out of memory", unknown, backOff, Likely, OutOfMemory, saysKill, ""},
		"and nothing else":    {oom, "", unknown, nil, Possible, OutOfMemory, saysKill + "|It isn't known when that was", ""},
		"but there was none":  {oom, "", quiet(), backOff, Possible, OutOfMemory, "it can be older", ""},
		"after a rollout": {oom, "", unknown, func(w *world) {
			w.change(clusterchanges.Spec, 12*time.Minute, "", "", image)
			backOff(w)
		}, Likely, OutOfMemory, "Deployment web was changed (image of app web:v1 → web:v2) 2 minutes before the alert", ""},
		"but the rollout is sure": {oom, "", quiet(), func(w *world) {
			w.change(clusterchanges.Spec, 12*time.Minute, "", "", image)
			backOff(w)
		}, Likely, Rollout, saysKill, ""},
		"and the metrics have a later one": {oom, "", metrics.SafetySignals{OOMKills: new(int32(4)), LastOOMKill: new(time.Now().Add(-time.Minute))}, backOff, Likely, OutOfMemory, saysKill + "|Containers fail again and again|The metrics have 4 such kills around the alert", "after the alert"},
		"and there can be more": {oom, "", metrics.SafetySignals{OOMKills: new(int32(1)), OOMKillsAtLeast: true, LastOOMKill: new(time.Now().Add(-11 * time.Minute))}, nil, Likely, OutOfMemory,
			"The metrics have at least 1 such kill around the alert", ""},
		"and the metrics too": {oom, "", metrics.SafetySignals{OOMKills: new(int32(1)), LastOOMKill: new(time.Now().Add(-11 * time.Minute))}, nil, Likely, OutOfMemory, "It was killed 1 minute before the alert|" + saysKill, "known when"},
		"or a warning does": {"Memory", "", unknown, func(w *world) {
			w.change(clusterchanges.KubernetesEvent, 10*time.Minute, "OOMKilling", "Memory cgroup out of memory", "[]")
		}, Likely, OutOfMemory, "Kubernetes warned about it: OOMKilling", saysKill},
		"it is only near its limit": {"ContainerMemoryNearLimit", "Memory is almost used up", unknown, nil, Unknown, "", "nothing that explains it", saysKill},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			w.signals(c.signals)
			if c.before != nil {
				c.before(w)
			}
			w.alert("a", 10*time.Minute)
			w.exec("UPDATE alerts SET title = coalesce(nullif($1, ''), title)", c.title)
			w.exec(`UPDATE alert_signals SET labels = jsonb_build_object('alertname', $1::text, 'container', 'app')`, c.rule)
			w.look()
			w.collect()
			w.look()
			cause := w.evidence("a").Cause
			text := strings.Join(append(append([]string{cause.Summary}, cause.Reasons...), cause.Missing...), "\n")
			assert.Equal(t, c.confidence, cause.Confidence, text)
			assert.Equal(t, c.kind, cause.Kind, text)
			for want := range strings.SplitSeq(c.says, "|") {
				assert.Contains(t, text, want)
			}
			if c.not != "" {
				assert.NotContains(t, text, c.not)
			}
		})
	}
}

// Labels can name the container of an exporter, and that isn't one of the workload.
func TestCause_ContainerOfExporter(t *testing.T) {
	r := &rules{a: &subject{containers: []string{"kube-state-metrics"}}, e: &Evidence{Usage: Usage{Containers: []ContainerUsage{{Container: "app"}, {Container: "proxy"}}}}}
	assert.Empty(t, r.container())
	r.a.containers = append(r.a.containers, "app")
	assert.Equal(t, "app", r.container())
	r.a.containers = append(r.a.containers, "proxy")
	assert.Empty(t, r.container(), "it is about both")
}

// Metrics can have the time of a kill up to 5 minutes too late, and warnings have it exactly.
func TestCause_TimeOfKill(t *testing.T) {
	at := time.Now().Truncate(rounded).Add(-3 * rounded)
	for name, c := range map[string]struct {
		metrics    time.Duration // How long after the start.
		warned     *time.Duration
		confidence Confidence
		says, not  string
	}{
		"just before":                      {3*time.Minute - 3*time.Second, nil, Likely, "It was killed around the start of the alert. The metrics know the time only to within 5 minutes", "after the"},
		"just before, by the warning":      {3 * time.Minute, new(-90 * time.Second), Likely, "It was killed 1 minute before the alert", "to within"},
		"just after":                       {5*time.Minute + 30*time.Second, nil, Likely, "It was killed around the start of the alert", "after the"},
		"just after, by the warning":       {3 * time.Minute, new(30 * time.Second), Likely, "It was killed within a minute of the alert", "to within"},
		"too late, by the warning":         {4 * time.Minute, new(3*time.Minute + 20*time.Second), Possible, "It was killed 3 minutes after the alert", "to within"},
		"a warning of another kill":        {3 * time.Minute, new(12 * time.Minute), Likely, "around the start of the alert", "12 minutes"},
		"more than 1 minute after":         {6*time.Minute + 30*time.Second, nil, Possible, "It was killed about 1 to 6 minutes after the alert|That is after the start", ""},
		"10 minutes after":                 {10*time.Minute + 30*time.Second, nil, Possible, "It was killed about 5 to 10 minutes after the alert|That is after the start", ""},
		"10 minutes after, by the warning": {13 * time.Minute, new(10*time.Minute + 30*time.Second), Possible, "It was killed 10 minutes after the alert", ""},
		"some minutes before":              {-3*time.Minute - 30*time.Second, nil, Likely, "It was killed about 3 to 8 minutes before the alert", ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.cluster()
			s := quiet()
			s.OOMKills, s.LastOOMKill = new(int32(1)), &at
			w.signals(s)
			if c.warned != nil {
				w.change(clusterchanges.KubernetesEvent, time.Since(at)+c.metrics-*c.warned, "OOMKilling", "Memory cgroup out of memory", "[]")
			}
			w.alert("a", time.Since(at)+c.metrics)
			w.look()
			w.collect()
			w.look()
			cause := w.evidence("a").Cause
			text := strings.Join(append([]string{cause.Summary}, cause.Reasons...), "\n")
			assert.Equal(t, c.confidence, cause.Confidence, text)
			assert.Equal(t, OutOfMemory, cause.Kind, text)
			for want := range strings.SplitSeq(c.says, "|") {
				assert.Contains(t, text, want)
			}
			if c.not != "" {
				assert.NotContains(t, text, c.not)
			}
		})
	}
}

// Some metrics know the exact time.
func TestCause_ExactTimeOfKill(t *testing.T) {
	at := time.Now().Truncate(rounded).Add(-2*rounded - 77*time.Second)
	for after, want := range map[time.Duration]struct {
		confidence Confidence
		says       string
	}{
		-3 * time.Second:                {Likely, "It was killed within a minute of the alert"},
		-90 * time.Second:               {Likely, "It was killed 1 minute before the alert"},
		30 * time.Second:                {Likely, "It was killed within a minute of the alert"},
		3*time.Minute + 20*time.Second:  {Possible, "It was killed 3 minutes after the alert"},
		10*time.Minute + 20*time.Second: {Possible, "It was killed 10 minutes after the alert"},
	} {
		r := &rules{a: &subject{started: at.Add(-after)}, e: &Evidence{Usage: Usage{Containers: []ContainerUsage{{Container: "app", LastOOMKill: &at}}}}}
		c := r.memory()
		assert.Equal(t, want.confidence, c.Confidence, after)
		assert.Contains(t, c.Reasons, want.says)
	}
}
