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
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/integration"
)

// Alerts is what the tests have to know about a Receiver.
type Alerts struct {
	// Sign returns the headers of a delivery at this time, signed with this secret.
	Sign func(secret string, at time.Time, body []byte) http.Header
	// Secret is the variable of the secret, and Previous that of the one before.
	Secret, Previous string
	// SignsBody is false if the headers only have a token.
	SignsBody bool
	// MaxAge is how old a delivery can be, or 0 if the headers have no time.
	MaxAge time.Duration

	// Deliveries are what the service sends, and what they mean.
	Deliveries []Delivery
	// Unknown is a delivery of a type that Sartor doesn't use.
	Unknown []byte
	// Refresh is a signal that the service can be asked for, if the provider is a Refresher.
	Refresh *integration.Signal
}

// Delivery is a delivery and its meaning.
type Delivery struct {
	Name string
	Body []byte
	Want []integration.Signal
}

func (r *run) alerts(t *testing.T, a integration.Receiver) {
	c := r.Alerts
	require.NotEmpty(t, c.Deliveries)
	t.Run("verify", func(t *testing.T) { r.verify(t, a) })
	t.Run("parse", func(t *testing.T) { r.parse(t, a) })
	assert.Empty(t, r.fake.Requests(), "Verify and Parse must not send anything")

	refresher, ok := a.(integration.Refresher)
	require.Equal(t, ok, c.Refresh != nil, "Alerts.Refresh and the interface have to agree")
	if !ok {
		return
	}
	t.Run("refresh", func(t *testing.T) {
		ask := func(ctx context.Context) (integration.Signal, error) {
			return refresher.Refresh(ctx, c.Refresh.Type, c.Refresh.Fingerprint)
		}
		got, err := ask(t.Context())
		require.NoError(t, err)
		assert.Equal(t, *c.Refresh, got)
		usable(t, got)
		r.fails(t, true, func(ctx context.Context) error { _, err := ask(ctx); return err })
		for _, f := range failures {
			r.fake.fail(&f)
			_, err := ask(t.Context())
			assert.Equal(t, f.name == "404", errors.Is(err, integration.ErrGone), "%s: whether the alert is gone", f.name)
		}
		r.fake.fail(nil)
		for _, strange := range append([]string{""}, strangeIDs...) {
			_, err := refresher.Refresh(t.Context(), c.Refresh.Type, strange)
			require.Error(t, err, "%q", strange)
			r.staysInPath(t, strange)
		}
	})
}

func (r *run) verify(t *testing.T, a integration.Receiver) {
	c := r.Alerts
	body := c.Deliveries[0].Body
	secret := r.Settings[c.Secret]
	signed := c.Sign(secret, Now, body)
	require.NoError(t, a.Verify(signed, body, Now))
	if c.Previous != "" {
		require.NoError(t, a.Verify(c.Sign(r.Settings[c.Previous], Now, body), body, Now), "the previous secret is valid too")
	}

	refused := func(name string, h http.Header, body []byte, now time.Time) {
		t.Helper()
		err := a.Verify(h, body, now)
		require.ErrorIs(t, err, integration.ErrUnauthorized, name)
		r.discreet(t, err)
	}
	refused("without headers", http.Header{}, body, Now)
	refused("another secret", c.Sign(another(secret), Now, body), body, Now)
	for name := range signed {
		without := signed.Clone()
		without.Del(name)
		refused("without "+name, without, body, Now)
		for _, value := range []string{"", " ", "x", signed.Get(name) + "x", strings.Repeat("v1=,", 5000)} {
			changed := signed.Clone()
			changed.Set(name, value)
			refused(name+" is "+value[:min(len(value), 20)], changed, body, Now)
		}
	}
	if c.SignsBody {
		refused("another body", signed, append(slices.Clone(body), ' '), Now)
		refused("no body", signed, nil, Now)
	}
	if c.MaxAge > 0 {
		require.NoError(t, a.Verify(signed, body, Now.Add(c.MaxAge-time.Second)))
		refused("too old", signed, body, Now.Add(c.MaxAge+time.Second))
		refused("from the future", signed, body, Now.Add(-c.MaxAge-time.Second))
	}
	// Without the previous secret, an empty one must not be accepted.
	if c.Previous != "" {
		settings := map[string]string{}
		for name, value := range r.Settings {
			if name != c.Previous {
				settings[name] = value
			}
		}
		alone, ok := r.configure(t, settings).Instance.(integration.Receiver)
		require.True(t, ok)
		require.NoError(t, alone.Verify(signed, body, Now))
		require.Error(t, alone.Verify(c.Sign("", Now, body), body, Now))
		require.Error(t, alone.Verify(c.Sign(r.Settings[c.Previous], Now, body), body, Now))
	}
}

// another returns a secret of the same form.
func another(secret string) string {
	b := []byte(secret)
	i := len(b) / 2
	if b[i] == 'a' {
		b[i] = 'b'
	} else {
		b[i] = 'a'
	}
	return string(b)
}

func (r *run) parse(t *testing.T, a integration.Receiver) {
	c := r.Alerts
	ids := map[string]string{}
	for _, d := range c.Deliveries {
		h := c.Sign(r.Settings[c.Secret], Now, d.Body)
		got, err := a.Parse(h, d.Body)
		require.NoError(t, err, d.Name)
		assert.Equal(t, d.Want, got.Signals, d.Name)
		assert.NotEmpty(t, got.ID, d.Name)
		assert.LessOrEqual(t, len(got.ID), 256, d.Name)
		assert.Empty(t, ids[got.ID], "%s has the id of another delivery", d.Name)
		ids[got.ID] = d.Name
		for _, s := range got.Signals {
			usable(t, s)
		}
		again, err := a.Parse(h, d.Body)
		require.NoError(t, err)
		assert.Equal(t, got, again, "a delivery that comes again has the same id")
		more, err := a.Parse(h, extend(d.Body))
		require.NoError(t, err, "%s: fields that are new don't matter", d.Name)
		assert.Equal(t, got.Signals, more.Signals, d.Name)

		for i := range len(d.Body) {
			assert.NotPanics(t, func() { _, _ = a.Parse(h, d.Body[:i]) }, "%s: the first %d bytes", d.Name, i)
		}
		for _, broken := range []string{"", "{", "nonsense", string(d.Body[:len(d.Body)/2])} {
			_, err := a.Parse(h, []byte(broken))
			require.Error(t, err, "%s: %.20q", d.Name, broken)
		}
		for _, strange := range []string{null, "[]", "{}", "0", `"x"`} {
			got, _ := a.Parse(h, []byte(strange))
			assert.Empty(t, got.Signals, strange)
		}
	}
	got, err := a.Parse(c.Sign(r.Settings[c.Secret], Now, c.Unknown), c.Unknown)
	require.NoError(t, err, "a type that isn't known is not an error, because services stop sending after some")
	assert.Empty(t, got.Signals)
}

// usable tests that a signal keeps the promises of its type.
func usable(t *testing.T, s integration.Signal) {
	t.Helper()
	assert.Contains(t, []integration.SignalType{integration.AlertSignal, integration.IncidentSignal}, s.Type)
	states := []integration.State{integration.Firing, integration.Resolved}
	if s.Restricted && s.Type == integration.IncidentSignal {
		states = append(states, integration.UnknownState)
	}
	assert.Contains(t, states, s.State)
	assert.NotEmpty(t, s.Fingerprint)
	assert.LessOrEqual(t, len(s.Fingerprint), 512)
	if s.Restricted {
		assert.Empty(t, s.Title+s.Description+s.SourceURL, "only the id of what is restricted is used")
		assert.Empty(t, s.Labels)
		return
	}
	assert.Contains(t, []integration.Severity{integration.Critical, integration.Warning, integration.Info, integration.UnknownSeverity}, s.Severity)
	assert.NotEmpty(t, s.Title)
	assert.True(t, s.SourceURL == "" || strings.HasPrefix(s.SourceURL, "https://"), s.SourceURL)
}
