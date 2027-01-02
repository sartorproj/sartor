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

package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sartorproj/sartor/internal/metrics"
	"github.com/sartorproj/sartor/internal/safehttp"
)

type instance struct{ token, channel string }

func (instance) Check(context.Context) error { return nil }

func example(change ...func(*Provider)) Provider {
	p := Provider{
		Descriptor: Descriptor{
			ID: "example", Name: "Example", Kinds: []Kind{Messaging}, DocsURL: "https://example.com",
			Settings: []Setting{
				{Variable: "SARTOR_EXAMPLE_TOKEN", Secret: true, Required: true, Help: "A token"},
				{Variable: "SARTOR_EXAMPLE_CHANNEL", Default: "general", Help: "A channel"},
			},
		},
		New: func(env Env, _ Deps) (Instance, error) {
			if env.Get("SARTOR_EXAMPLE_TOKEN") == "bad" {
				return nil, errors.New("SARTOR_EXAMPLE_TOKEN isn't a token")
			}
			return instance{env.Get("SARTOR_EXAMPLE_TOKEN"), env.Get("SARTOR_EXAMPLE_CHANNEL")}, nil
		},
	}
	for _, f := range change {
		f(&p)
	}
	return p
}

func TestRegister_RefusesMistakes(t *testing.T) {
	others := map[string]Provider{"example": example()}
	require.NoError(t, check(example(), nil))
	other := func(p *Provider) {
		p.Descriptor.ID = "other"
		p.Descriptor.Settings = []Setting{{Variable: "SARTOR_OTHER_TOKEN", Required: true, Help: "x"}}
	}
	require.NoError(t, check(example(other), others))
	setting := func(s Setting) func(*Provider) {
		return func(p *Provider) { p.Descriptor.Settings = append(p.Descriptor.Settings, s) }
	}
	for problem, p := range map[string]Provider{
		"registered twice":              example(),
		"already a setting of":          example(func(p *Provider) { p.Descriptor.ID = "other" }),
		"id can't be used":              example(other, func(p *Provider) { p.Descriptor.ID = "routes" }),
		"needs a name":                  example(other, func(p *Provider) { p.New = nil }),
		"documentation":                 example(other, func(p *Provider) { p.Descriptor.DocsURL = "http://example.com" }),
		"a required setting":            example(other, func(p *Provider) { p.Descriptor.Settings[0].Required = false }),
		"the name of a variable":        example(other, setting(Setting{Variable: "SARTOR_OTHER_KEY_FILE", Help: "x"})),
		"needs a help text":             example(other, setting(Setting{Variable: "SARTOR_OTHER_KEY"})),
		"can't have a default":          example(other, setting(Setting{Variable: "SARTOR_OTHER_KEY", Help: "x", Secret: true, Default: "x"})),
		"can't be both":                 example(other, setting(Setting{Variable: "SARTOR_OTHER_KEY", Help: "x", Required: true, Alternative: true})),
		"is already a setting of other": example(other, setting(Setting{Variable: "SARTOR_OTHER_TOKEN", Help: "x"})),
	} {
		require.ErrorContains(t, check(p, others), problem)
	}
}

func TestConfigure(t *testing.T) {
	dir := t.TempDir()
	file := func(name, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	for name, test := range map[string]struct {
		env     map[string]string
		want    Instance
		problem string
	}{
		"nothing":      {},
		"empty":        {env: map[string]string{"SARTOR_EXAMPLE_TOKEN": " "}},
		"token":        {env: map[string]string{"SARTOR_EXAMPLE_TOKEN": "hunter2\n"}, want: instance{"hunter2", "general"}},
		"both":         {env: map[string]string{"SARTOR_EXAMPLE_TOKEN": "hunter2", "SARTOR_EXAMPLE_CHANNEL": "c"}, want: instance{"hunter2", "c"}},
		"file":         {env: map[string]string{"SARTOR_EXAMPLE_TOKEN_FILE": file("token", "hunter2\n")}, want: instance{"hunter2", "general"}},
		"incomplete":   {env: map[string]string{"SARTOR_EXAMPLE_CHANNEL": "c"}, problem: "SARTOR_EXAMPLE_TOKEN must be set too"},
		"no file":      {env: map[string]string{"SARTOR_EXAMPLE_TOKEN_FILE": dir + "/hunter2"}, problem: "can't be read"},
		"directory":    {env: map[string]string{"SARTOR_EXAMPLE_TOKEN_FILE": dir}, problem: "can't be read"},
		"empty file":   {env: map[string]string{"SARTOR_EXAMPLE_TOKEN_FILE": file("empty", "\n")}, problem: "is empty"},
		"twice":        {env: map[string]string{"SARTOR_EXAMPLE_TOKEN": "hunter2", "SARTOR_EXAMPLE_TOKEN_FILE": dir}, problem: "are both set"},
		"wrong":        {env: map[string]string{"SARTOR_EXAMPLE_TOKEN": "bad"}, problem: "isn't a token"},
		"only secrets": {env: map[string]string{"SARTOR_EXAMPLE_TOKEN": "x", "SARTOR_EXAMPLE_CHANNEL_FILE": "x"}, want: instance{"x", "general"}},
	} {
		got := example().Configure(func(name string) (string, bool) { v, ok := test.env[name]; return v, ok }, Deps{})
		assert.Equal(t, test.want, got.Instance, name)
		if test.problem == "" {
			require.NoError(t, got.Err, name)
		} else {
			require.ErrorContains(t, got.Err, test.problem, name)
			assert.NotContains(t, got.Err.Error(), "hunter2", name)
		}
	}
	p := example(func(p *Provider) {
		p.New = func(env Env, _ Deps) (Instance, error) { env.Get("SARTOR_SLACK_BOT_TOKEN"); return nil, nil }
	})
	assert.Panics(t, func() {
		p.Configure(func(name string) (string, bool) { return map[string]string{"SARTOR_EXAMPLE_TOKEN": "x"}[name], true }, Deps{})
	}, "it can't read others")
}

func TestConfigure_Alternatives(t *testing.T) {
	p := example(func(p *Provider) {
		p.Descriptor.Settings[0] = Setting{Variable: "SARTOR_EXAMPLE_TOKEN", Secret: true, Alternative: true, Help: "A token"}
		p.Descriptor.Settings = append(p.Descriptor.Settings, Setting{Variable: "SARTOR_EXAMPLE_KEY", Secret: true, Alternative: true, Help: "A key"})
	})
	require.NoError(t, check(p, nil))
	for name, c := range map[string]struct {
		env     map[string]string
		on      bool
		problem string
	}{
		"nothing": {},
		"one":     {env: map[string]string{"SARTOR_EXAMPLE_KEY": "x"}, on: true},
		"both":    {env: map[string]string{"SARTOR_EXAMPLE_KEY": "x", "SARTOR_EXAMPLE_TOKEN": "x"}, on: true},
		"none":    {env: map[string]string{"SARTOR_EXAMPLE_CHANNEL": "x"}, problem: "SARTOR_EXAMPLE_TOKEN or SARTOR_EXAMPLE_KEY must be set too"},
	} {
		got := p.Configure(func(name string) (string, bool) { v, ok := c.env[name]; return v, ok }, Deps{})
		assert.Equal(t, c.on, got.Instance != nil, name)
		if c.problem == "" {
			require.NoError(t, got.Err, name)
		} else {
			require.EqualError(t, got.Err, c.problem, name)
		}
	}
}

func TestAnswered(t *testing.T) {
	require.NoError(t, Answered(&safehttp.Response{Status: http.StatusAccepted}, nil))
	require.ErrorIs(t, ErrNotSupported, metrics.ErrNotSupported)
	for status, code := range map[int]Code{
		302: CodeRejected, 400: CodeRejected, 401: CodeUnauthorized, 403: CodeUnauthorized, 404: CodeRejected, 410: CodeRejected,
		408: CodeUnavailable, 429: CodeRateLimited, 500: CodeUnavailable, 503: CodeUnavailable,
	} {
		err := Answered(&safehttp.Response{Status: status}, nil)
		assert.Equal(t, code, CodeOf(err), status)
		assert.Equal(t, status == 404 || status == 410, errors.Is(err, ErrGone), status)
	}
	var limited *RateLimited
	require.ErrorAs(t, Answered(&safehttp.Response{Status: 429, RetryAfter: time.Minute}, nil), &limited)
	assert.Equal(t, time.Minute, limited.After)
	assert.Contains(t, limited.Error(), "1m0s")
	tooLarge := Answered(nil, fmt.Errorf("x: %w", safehttp.ErrTooLarge))
	assert.Equal(t, CodeRejected, CodeOf(tooLarge))
	require.NotErrorIs(t, tooLarge, ErrGone)
	assert.Equal(t, CodeUnavailable, CodeOf(Answered(nil, errors.New("x"))))
	assert.Equal(t, CodeNotSupported, CodeOf(fmt.Errorf("x: %w", metrics.ErrNotSupported)))
	assert.Empty(t, CodeOf(nil))
}
