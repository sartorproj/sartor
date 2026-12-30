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

// Package makefile tests targets of the Makefile.
package makefile

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuildxFails has a container tool that can do everything but build.
func TestBuildxFails(t *testing.T) {
	for _, target := range []string{"docker-buildx", "docker-buildx-server", "docker-buildx-agent"} {
		for _, broken := range []string{"build", "rm"} {
			t.Run(target+"/"+broken, func(t *testing.T) {
				dir := t.TempDir()
				tool, calls := filepath.Join(dir, "tool"), filepath.Join(dir, "calls")
				script := "#!/bin/sh\necho \"$2\" >> " + calls + "\n[ \"$2\" != " + broken + " ]\n"
				require.NoError(t, os.WriteFile(tool, []byte(script), 0o700))
				cmd := exec.CommandContext(t.Context(), "make", target, "CONTAINER_TOOL="+tool)
				cmd.Dir = "../.."
				out, err := cmd.CombinedOutput()
				if broken == "build" {
					assert.Error(t, err, string(out))
				} else {
					assert.NoError(t, err, string(out))
				}
				called, err := os.ReadFile(calls)
				require.NoError(t, err)
				assert.Equal(t, "create\nuse\nbuild\nrm\n", string(called), "the builder is removed in any case")
			})
		}
	}
}
