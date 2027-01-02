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

package checks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
)

type service struct {
	asked   atomic.Int32
	answer  func(context.Context) error
	passive bool
}

func (s *service) Check(ctx context.Context) error { s.asked.Add(1); return s.answer(ctx) }

func (s *service) CanCheck() bool { return !s.passive }

func set(services map[string]*service) *integration.Set {
	providers := make([]integration.Provider, 0, len(services))
	for id, s := range services {
		providers = append(providers, integration.Provider{
			Descriptor: integration.Descriptor{ID: id, Settings: []integration.Setting{{Variable: "TOKEN", Required: true}}},
			New:        func(integration.Env, integration.Deps) (integration.Instance, error) { return s, nil },
		})
	}
	return integration.Load(providers, func(string) (string, bool) { return "x", true }, integration.Deps{})
}

func works(context.Context) error { return nil }

func TestCheck(t *testing.T) {
	db := databasetest.New(t)
	for name, c := range map[string]func(*integration.Set) *Checks{
		"database": func(s *integration.Set) *Checks { return New(s, db, logr.Discard()) },
		"memory":   func(s *integration.Set) *Checks { return New(s, nil, logr.Discard()) },
	} {
		t.Run(name, func(t *testing.T) {
			s := &service{answer: works}
			c := c(set(map[string]*service{"a": s, "passive": {passive: true}}))
			results, err := c.Results(t.Context())
			require.NoError(t, err)
			assert.Empty(t, results)
			for _, id := range []string{"passive", "unknown"} {
				_, err = c.Check(t.Context(), id)
				require.ErrorIs(t, err, ErrNotTestable, id)
			}

			r, err := c.Check(t.Context(), "a")
			require.NoError(t, err)
			assert.Empty(t, r.Code)
			s.answer = func(context.Context) error {
				return fmt.Errorf("%w at https://user:hunter2@example.com %s", integration.ErrUnauthorized, strings.Repeat("ü", 1000))
			}
			r, err = c.Check(t.Context(), "a")
			require.NoError(t, err, "that is the result")
			assert.Equal(t, integration.CodeUnauthorized, r.Code)
			assert.NotContains(t, r.Message, "hunter2")
			assert.LessOrEqual(t, len([]rune(r.Message)), maxMessage+1)
			results, err = c.Results(t.Context())
			require.NoError(t, err)
			assert.Equal(t, r.Message, results["a"].Message)
			assert.True(t, r.CheckedAt.Equal(*results["a"].CheckedAt))

			gone, cancel := context.WithCancel(t.Context())
			s.answer = func(context.Context) error { cancel(); return errors.New("x") }
			_, err = c.Check(gone, "a")
			require.ErrorIs(t, err, context.Canceled, "it says nothing about the service")
			again, err := c.Results(t.Context())
			require.NoError(t, err)
			assert.Equal(t, results, again)
		})
	}
}

func TestSignal(t *testing.T) {
	db := databasetest.New(t)
	c := New(set(map[string]*service{"a": {answer: works}}), db, logr.Discard())
	signal := func() time.Time {
		t.Helper()
		require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error { return Signal(t.Context(), tx, "a") }))
		results, err := c.Results(t.Context())
		require.NoError(t, err)
		assert.Nil(t, results["b"].LastSignalAt)
		return *results["a"].LastSignalAt
	}
	first := signal()
	assert.Equal(t, first, signal(), "once a minute is enough")
	r, err := c.Check(t.Context(), "a")
	require.NoError(t, err)
	assert.True(t, first.Equal(*r.LastSignalAt), "a check keeps it")
	_, err = db.Exec(t.Context(), "UPDATE integration_checks SET last_signal_at = now() - interval '2 minutes'")
	require.NoError(t, err)
	assert.False(t, signal().Before(first))
}

func TestDelivered(t *testing.T) {
	db := databasetest.New(t)
	c := New(set(nil), db, logr.Discard())
	deliver := func(problem error) Result {
		t.Helper()
		require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error { return Delivered(t.Context(), tx, "a", problem) }))
		results, err := c.Results(t.Context())
		require.NoError(t, err)
		return results["a"]
	}
	assert.Nil(t, deliver(&integration.RateLimited{}).CheckedAt)
	assert.Nil(t, deliver(context.Canceled).CheckedAt)
	require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error { return Signal(t.Context(), tx, "a") }))

	first := deliver(nil)
	assert.Empty(t, first.Code)
	assert.NotNil(t, first.LastSignalAt)
	assert.Equal(t, first, deliver(nil), "once a minute is enough")
	failed := deliver(fmt.Errorf("%w by https://user:hunter2@example.com", integration.ErrRejected))
	assert.Equal(t, integration.CodeRejected, failed.Code)
	assert.NotContains(t, failed.Message, "hunter2")
	assert.Equal(t, failed, deliver(&integration.RateLimited{}), "it doesn't hide a failure")
	assert.Equal(t, integration.CodeUnauthorized, deliver(integration.ErrUnauthorized).Code)
	again := deliver(nil)
	assert.Empty(t, again.Code+integration.Code(again.Message))
	_, err := db.Exec(t.Context(), "UPDATE integration_checks SET checked_at = now() - interval '2 minutes'")
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), *deliver(nil).CheckedAt, time.Minute)
}

func TestRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		good := &service{answer: works}
		bad := &service{answer: func(context.Context) error { return integration.ErrUnavailable }}
		quiet := &service{passive: true}
		c := New(set(map[string]*service{"good": good, "bad": bad, "quiet": quiet}), nil, logr.Discard())
		go c.Run(t.Context())
		synctest.Wait()
		assert.EqualValues(t, 1, good.asked.Load())
		time.Sleep(every + time.Minute)
		synctest.Wait()
		assert.EqualValues(t, 2, good.asked.Load())
		assert.Greater(t, bad.asked.Load(), int32(8), "what doesn't work is asked more often")
		assert.Zero(t, quiet.asked.Load())
	})
	New(&integration.Set{}, nil, logr.Discard()).Run(t.Context()) // ends at once
}

// poller is a service that is polled, unless every is 0.
type poller struct {
	service
	every time.Duration
}

func (p *poller) Polling() integration.Polling { return integration.Polling{Every: p.every} }

func (p *poller) Poll(context.Context, integration.PollFrom) (integration.PollPage, error) {
	return integration.PollPage{}, nil
}

func TestPolled(t *testing.T) {
	db := databasetest.New(t)
	p := &poller{service: service{answer: works}, every: time.Minute}
	c := New(integration.Load([]integration.Provider{{
		Descriptor: integration.Descriptor{ID: "a", Settings: []integration.Setting{{Variable: "TOKEN", Required: true}}},
		New:        func(integration.Env, integration.Deps) (integration.Instance, error) { return p, nil },
	}}, func(string) (string, bool) { return "x", true }, integration.Deps{}), db, logr.Discard())
	polled := func(problem error) Result {
		t.Helper()
		require.NoError(t, db.InTx(t.Context(), func(tx pgx.Tx) error { return Polled(t.Context(), tx, "a", "", problem) }))
		all, err := c.Results(t.Context())
		require.NoError(t, err)
		return all["a"]
	}
	r := polled(fmt.Errorf("%w at https://user:hunter2@example.com %s", integration.ErrUnauthorized, strings.Repeat("ü", 1000)))
	assert.Equal(t, integration.CodeUnauthorized, r.PollCode)
	assert.Contains(t, r.PollMessage, "The incidents can't be read: ")
	assert.NotContains(t, r.PollMessage, "hunter2")
	assert.LessOrEqual(t, len([]rune(r.PollMessage)), maxMessage+1)
	assert.Nil(t, r.LastPollAt)
	assert.Nil(t, r.CheckedAt)

	checked, err := c.Check(t.Context(), "a")
	require.NoError(t, err)
	assert.Empty(t, checked.Code)
	assert.Equal(t, integration.CodeUnauthorized, checked.PollCode, "a check doesn't hide it")

	r = polled(nil)
	assert.Empty(t, r.PollCode)
	assert.Empty(t, r.PollMessage)
	require.NotNil(t, r.LastPollAt)
	assert.NotNil(t, r.CheckedAt)
	assert.Equal(t, r.LastPollAt, polled(integration.ErrUnavailable).LastPollAt, "it stays")

	p.every = 0
	all, err := c.Results(t.Context())
	require.NoError(t, err)
	assert.Nil(t, all["a"].LastPollAt)
	assert.Empty(t, all["a"].PollCode)
}
