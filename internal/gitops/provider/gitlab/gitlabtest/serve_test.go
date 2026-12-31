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

package gitlabtest

import (
	"io/fs"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestServe serves the fake GitLab until it is stopped, to try Sartor in a real
// cluster:
//
//	CGO_ENABLED=0 go test -c -o fake-gitlab ./internal/gitops/provider/gitlab/gitlabtest
//	FAKE_GITLAB_ADDR=127.0.0.1:9900 FAKE_GITLAB_PROJECT=team/apps FAKE_GITLAB_FILES=./files ./fake-gitlab -test.run '^TestServe$' -test.v
//
// Sartor only sends a token over http to the same host, so it has to run in the
// pod of Sartor, with http://127.0.0.1:9900 as gitProvider.baseURL. The token
// is "example-token". Everything is lost when it stops.
func TestServe(t *testing.T) {
	addr := os.Getenv("FAKE_GITLAB_ADDR")
	if addr == "" {
		t.Skip("FAKE_GITLAB_ADDR isn't set")
	}
	files := map[string]string{}
	if dir := os.Getenv("FAKE_GITLAB_FILES"); dir != "" {
		root := os.DirFS(dir)
		require.NoError(t, fs.WalkDir(root, ".", func(name string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return err
			case d.IsDir() && strings.HasPrefix(d.Name(), ".."):
				return fs.SkipDir // of a mounted ConfigMap, whose files are links to here
			}
			if info, err := fs.Stat(root, name); err != nil || info.IsDir() {
				return err
			}
			content, err := fs.ReadFile(root, name)
			files[name] = string(content)
			return err
		}))
	}
	s := NewUnstarted(t, "", os.Getenv("FAKE_GITLAB_PROJECT"), files)
	require.NoError(t, s.Listener.Close())
	var err error
	s.Listener, err = net.Listen("tcp", addr)
	require.NoError(t, err)
	s.Start()
	t.Logf("serving %d files at %s", len(files), s.URL)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
}
