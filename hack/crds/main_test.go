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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeGitHub serves the repository acme/op with the releases v1 and v2.
func fakeGitHub(t *testing.T) (*downloader, *[]string) {
	t.Helper()
	var requests []string
	failures := 1
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/acme/op/releases/latest":
			http.Redirect(w, r, "/acme/op/releases/tag/v2", http.StatusFound)
		case "/acme/none/releases/latest":
			http.Redirect(w, r, "/acme/none/releases", http.StatusFound)
		case "/acme/op/v1/crds/a.yaml":
			_, _ = w.Write([]byte("one"))
		case "/acme/op/v2/crds/a.yaml":
			if failures > 0 {
				failures--
				http.Error(w, "busy", http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte("two"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return &downloader{client: server.Client(), github: server.URL, raw: server.URL, backoff: time.Millisecond}, &requests
}

func writeSources(t *testing.T, sources ...source) string {
	t.Helper()
	data, err := json.Marshal(sources)
	require.NoError(t, err)
	name := filepath.Join(t.TempDir(), "sources.json")
	require.NoError(t, os.WriteFile(name, data, 0o600))
	return name
}

func readSources(t *testing.T, name string) []source {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	var out []source
	require.NoError(t, json.Unmarshal(data, &out))
	return out
}

func pinned(ref, sha string) source {
	files := []file{{Path: "crds/a.yaml", SHA256: sha}}
	return source{Preset: "op", Repository: "acme/op", Ref: ref, License: "MIT", Files: files}
}

func TestDownload(t *testing.T) {
	d, requests := fakeGitHub(t)
	dir := t.TempDir()
	sources := writeSources(t, pinned("v1", checksum([]byte("one"))))
	require.NoError(t, d.run(t.Context(), sources, dir, false))
	data, err := os.ReadFile(filepath.Join(dir, "op-v1", "a.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "one", string(data))

	require.NoError(t, d.run(t.Context(), sources, dir, false))
	assert.Equal(t, []string{"GET /acme/op/v1/crds/a.yaml"}, *requests, "a file that is there is not downloaded again")
}

func TestDownload_Refuses(t *testing.T) {
	for name, s := range map[string]source{
		"has the checksum": pinned("v1", checksum([]byte("other"))),
		"want ":            pinned("v1", ""),
		"404 Not Found":    pinned("v3", checksum([]byte("one"))),
	} {
		d, _ := fakeGitHub(t)
		dir := t.TempDir()
		assert.ErrorContains(t, d.run(t.Context(), writeSources(t, s), dir, false), name)
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, files)
	}
}

func TestUpdate(t *testing.T) {
	d, _ := fakeGitHub(t)
	old := pinned("v1", "")
	old.Fixed = true
	sources := writeSources(t, pinned("v1", checksum([]byte("one"))), old)
	require.NoError(t, d.run(t.Context(), sources, t.TempDir(), true))

	got := readSources(t, sources)
	assert.Equal(t, pinned("v2", checksum([]byte("two"))), got[0])
	assert.Equal(t, "v1", got[1].Ref, "a fixed release stays")
	assert.Equal(t, checksum([]byte("one")), got[1].Files[0].SHA256, "but gets a missing checksum")
}

// Without every operator, sources.json stays as it is.
func TestUpdate_Fails(t *testing.T) {
	d, _ := fakeGitHub(t)
	none := pinned("v1", "x")
	none.Repository = "acme/none"
	sources := writeSources(t, pinned("v1", "x"), none)
	assert.ErrorContains(t, d.run(t.Context(), sources, t.TempDir(), true), "acme/none has no newest release")
	assert.Equal(t, "v1", readSources(t, sources)[0].Ref)
}
