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

package main

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr/testr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/alertlogs"
	"github.com/sartorproj/sartor/internal/database/databasetest"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/safehttp"
	"github.com/sartorproj/sartor/internal/troubleshoot"
)

type working struct{}

func (working) Check(context.Context) error { return nil }

func TestWireIntegrations(t *testing.T) {
	provider := func(id, variable string, err error) integration.Provider {
		return integration.Provider{
			Descriptor: integration.Descriptor{
				ID: id, Name: id, Kinds: []integration.Kind{integration.Messaging}, DocsURL: "https://docs.example.com",
				Settings: []integration.Setting{{Variable: variable, Secret: true, Required: true, Help: "The token"}},
			},
			New: func(_ integration.Env, deps integration.Deps) (integration.Instance, error) {
				assert.NotNil(t, deps.HTTP)
				assert.NotNil(t, deps.Clock)
				return working{}, err
			},
		}
	}
	integration.Register(provider("test-works", "SARTOR_TESTWORKS_TOKEN", nil))
	wrongToken := errors.New("SARTOR_TESTWRONG_TOKEN isn't a token")
	integration.Register(provider("test-wrong", "SARTOR_TESTWRONG_TOKEN", wrongToken))
	integration.Register(provider("test-off", "SARTOR_TESTOFF_TOKEN", nil))
	t.Setenv("SARTOR_TESTWORKS_TOKEN", "x")
	t.Setenv("SARTOR_TESTWRONG_TOKEN", "x")

	c := wireIntegrations(safehttp.Networks{}, nil, testr.New(t))
	_, err := c.Check(t.Context(), "test-works")
	require.NoError(t, err, "what is wrong elsewhere doesn't matter")
	wrong, _ := c.Get("test-wrong")
	require.Error(t, wrong.Err)
	off, _ := c.Get("test-off")
	require.NoError(t, off.Err)
	assert.Nil(t, off.Instance)
}

func TestNewForwarding(t *testing.T) {
	db := databasetest.New(t)
	watcher := troubleshoot.New(troubleshoot.Options{DB: db, Log: testr.New(t)})
	q := newForwarding(db, nil, watcher, nil, testr.New(t))
	assert.Nil(t, q.Logs)
	assert.Len(t, q.Jobs(), 1, "what was forwarded is removed also when no service is set up any more")
	q = newForwarding(db, nil, watcher, alertlogs.New(alertlogs.Options{DB: db, Log: testr.New(t)}), testr.New(t))
	require.NotNil(t, q.Logs)
	s, err := q.Summary(t.Context(), "nothing")
	require.NoError(t, err)
	assert.Nil(t, s)
}
