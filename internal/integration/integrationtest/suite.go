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

package integrationtest

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
)

// Case is a provider and what the tests have to know about it.
type Case struct {
	Provider integration.Provider
	// Settings has a value for every setting. The credentials are invented, and at least
	// eight characters long.
	Settings map[string]string
	// Instead has values for those that can't be set together with others in Settings.
	Instead map[string]string
	// Service answers like the real one, and refuses other credentials than those in
	// Settings the way the real one does.
	Service http.Handler
	// WrongAnswer is an answer of the service that says with the status 200 that the
	// credential is refused, or empty if it uses the status.
	WrongAnswer string

	// These are for the kinds of the provider.
	Messaging  *Messaging
	Alerts     *Alerts
	Logs       *Logs
	Forwarding *Forwarding
}

// run is a Case with a fake and an instance that uses it.
type run struct {
	Case
	fake     *Fake
	instance integration.Instance
}

// Run tests a provider.
func Run(t *testing.T, c Case) {
	r := &run{Case: c, fake: NewFake(t, c.Service)}
	t.Run("descriptor", r.descriptor)
	t.Run("settings", r.settings)
	r.instance = r.configure(t, c.Settings).Instance
	require.NotNil(t, r.instance)
	assert.Empty(t, r.fake.Requests(), "New must not send anything")
	t.Run("kinds", r.kinds)
	if integration.CanCheck(r.instance) {
		t.Run("check", r.check)
	}
	if m, ok := r.instance.(integration.Messenger); ok && c.Messaging != nil {
		t.Run("messaging", func(t *testing.T) { r.messaging(t, m) })
	}
	if a, ok := r.instance.(integration.Receiver); ok && c.Alerts != nil {
		t.Run("alerts", func(t *testing.T) { r.alerts(t, a) })
	}
	if l, ok := r.instance.(integration.LogReader); ok && c.Logs != nil {
		t.Run("logs", func(t *testing.T) { r.logs(t, l) })
	}
	if f, ok := r.instance.(integration.Forwarder); ok && c.Forwarding != nil {
		t.Run("forwarding", func(t *testing.T) { r.forwarding(t, f) })
	}
}

func (r *run) configure(t *testing.T, settings map[string]string) integration.Configured {
	t.Helper()
	return r.Provider.Configure(func(name string) (string, bool) { v, ok := settings[name]; return v, ok }, r.fake.Deps())
}

func (r *run) descriptor(t *testing.T) {
	require.NoError(t, integration.Validate(r.Provider))
	for _, s := range r.Provider.Descriptor.Settings {
		value := r.value(s.Variable)
		require.NotEmpty(t, value, "Case.Settings needs %s", s.Variable)
		if s.Secret {
			require.GreaterOrEqual(t, len(value), 8, "%s is too short to be found in a text", s.Variable)
		}
	}
	assert.Len(t, r.Settings, len(r.Provider.Descriptor.Settings)-len(r.Instead), "Case.Settings has something that is no setting, or that is in Instead too")
	for variable, value := range r.Instead {
		both := maps.Clone(r.Settings)
		both[variable] = value
		err := r.configure(t, both).Err
		require.ErrorContains(t, err, variable, "it can't be set together with the others")
		r.discreet(t, err)
	}
}

func (r *run) value(variable string) string {
	if value, ok := r.Instead[variable]; ok {
		return value
	}
	return r.Settings[variable]
}

func (r *run) settings(t *testing.T) {
	off := r.configure(t, nil)
	require.NoError(t, off.Err)
	assert.Nil(t, off.Instance, "it must be off without settings")

	required := map[string]string{}
	for _, s := range r.Provider.Descriptor.Settings {
		if !s.Required {
			continue
		}
		required[s.Variable] = r.Settings[s.Variable]
		without := maps.Clone(r.Settings)
		delete(without, s.Variable)
		got := r.configure(t, without)
		assert.Nil(t, got.Instance, "it must be off without %s", s.Variable)
		r.discreet(t, got.Err)
	}
	// Without alternatives, this is only what is required.
	enough := []map[string]string{required}
	for _, s := range r.Provider.Descriptor.Settings {
		if s.Alternative {
			one := maps.Clone(required)
			one[s.Variable] = r.Settings[s.Variable]
			enough = append(enough, one)
		}
	}
	if len(enough) > 1 {
		got := r.configure(t, required)
		assert.Nil(t, got.Instance, "it must be off without any of the alternatives")
		enough = enough[1:]
	}
	for _, settings := range enough {
		got := r.configure(t, settings)
		require.NoError(t, got.Err, "only what is required is needed")
		assert.NotNil(t, got.Instance)
	}

	for _, s := range r.Provider.Descriptor.Settings {
		wrong := maps.Clone(r.Settings)
		wrong[s.Variable] = "wrong value\x01 of-a-setting"
		if err := r.configure(t, wrong).Err; err != nil {
			require.ErrorContains(t, err, s.Variable, "the error has to name the variable")
			assert.NotContains(t, err.Error(), "of-a-setting", "the error must not quote the value")
			r.discreet(t, err)
		}
	}
	assert.Empty(t, r.fake.Requests(), "New must not send anything")
}

func (r *run) kinds(t *testing.T) {
	_, messaging := r.instance.(integration.Messenger)
	_, alerts := r.instance.(integration.Receiver)
	_, logs := r.instance.(integration.LogReader)
	_, forwarding := r.instance.(integration.Forwarder)
	for kind, has := range map[integration.Kind]struct{ implemented, tested bool }{
		integration.Messaging:  {messaging, r.Messaging != nil},
		integration.Alerts:     {alerts, r.Alerts != nil},
		integration.Logs:       {logs, r.Logs != nil},
		integration.Forwarding: {forwarding, r.Forwarding != nil},
	} {
		says := slices.Contains(r.Provider.Descriptor.Kinds, kind)
		assert.Equal(t, says, has.implemented, "the kind %s and the interface have to agree", kind)
		assert.Equal(t, says, has.tested, "the kind %s and Case have to agree", kind)
	}
}

func (r *run) check(t *testing.T) {
	require.NoError(t, r.instance.Check(t.Context()))
	assert.NotEmpty(t, r.fake.Requests(), "it has to ask the service")
	r.fails(t, true, r.instance.Check)

	var wait sync.WaitGroup
	for range 8 {
		wait.Go(func() { assert.NoError(t, r.instance.Check(t.Context())) })
	}
	wait.Wait()
	r.fake.Requests()
}

// fails tests that call reports everything that can go wrong with the right error. reads
// is true if the answer matters.
func (r *run) fails(t *testing.T, reads bool, call func(context.Context) error) {
	t.Helper()
	defer r.fake.fail(nil)
	r.fake.Requests()
	for _, f := range failures {
		r.fake.fail(&f)
		err := call(t.Context())
		require.Error(t, err, f.name)
		assert.Equal(t, f.code, integration.CodeOf(err), "%s: %v", f.name, err)
		r.discreet(t, err)
		var limited *integration.RateLimited
		if f.name == "429" && assert.ErrorAs(t, err, &limited) {
			assert.Equal(t, retryAfter, limited.After, "how long the service asks to wait")
		}
		assert.Len(t, r.fake.Requests(), 1, "%s: who calls it decides when to try again", f.name)
	}
	if r.WrongAnswer != "" {
		r.fake.fail(answerWith(r.WrongAnswer))
		assert.Equal(t, integration.CodeUnauthorized, integration.CodeOf(call(t.Context())))
	}
	if reads {
		for name, body := range unreadable {
			r.fake.fail(answerWith(body))
			err := call(t.Context())
			if assert.Error(t, err, "an answer that is %s", name) {
				r.discreet(t, err)
			}
		}
	}
	r.fake.fail(extended)
	require.NoError(t, call(t.Context()), "fields that are new don't matter")

	hangs := make(chan struct{})
	defer close(hangs)
	r.fake.fail(&failure{answer: func(http.ResponseWriter, *http.Request, http.Handler) { <-hangs }})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := call(ctx)
	assert.Equal(t, integration.CodeUnavailable, integration.CodeOf(err))
	r.discreet(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "it has to stop when the context ends")
	r.fake.Requests()
}

// discreet tests that an error has no secret and no part of an answer.
const null = "null"

// strangeIDs would lead to another address if they were put into one as they are.
var strangeIDs = []string{"../../x", "a/../b", "a?b=c", "a#b"}

// staysInPath checks that an id from outside didn't change where a request went.
func (r *run) staysInPath(t *testing.T, id string) {
	t.Helper()
	for _, sent := range r.fake.Requests() {
		assert.NotContains(t, sent.URL.EscapedPath(), "..", id)
		assert.NotEqual(t, "b=c", sent.URL.RawQuery, id)
	}
}

func (r *run) discreet(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	r.withoutSecrets(t, err.Error())
	assert.NotContains(t, err.Error(), leaked, "an error must not quote the answer")
}

func (r *run) withoutSecrets(t *testing.T, text string) {
	t.Helper()
	for _, s := range r.Provider.Descriptor.Settings {
		if s.Secret {
			assert.False(t, strings.Contains(text, r.value(s.Variable)), "%s is in %q", s.Variable, text)
		}
	}
}
