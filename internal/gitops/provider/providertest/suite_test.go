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

package providertest

import (
	"fmt"
	"testing"
	"time"

	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/gitops/provider/fake"
)

// TestFake keeps the in-memory provider honest, on which most tests rely.
func TestFake(t *testing.T) {
	p := fake.New("main", Files())
	p.ReportCreatedAt = true
	Run(t, &Env{
		Provider: p, Repository: "acme/gitops", Base: "main", Label: "sartor-ignore",
		Branch: func(name string) string { return "sartor/" + name },
		Push: func(_ *testing.T, branch string, files map[string]string) {
			for _, all := range []map[string]string{Files(), files} {
				for path, content := range all {
					if _, ok := p.File(branch, path); !ok || files[path] == content {
						p.SetFile(branch, path, content)
					}
				}
			}
		},
		Close: func(_ *testing.T, number int, labels ...string) {
			p.SetPRState(number, provider.StateClosed, false, labels...)
		},
		Comments: func(_ *testing.T, number int) []string { return p.Comments(number) },
		Merge: func(_ *testing.T, number int) string {
			sha := fmt.Sprintf("merge-%d", number)
			p.MergePR(number, time.Now(), sha)
			return sha
		},
		DeleteBranch: func(_ *testing.T, branch string) { p.DeleteBranch(branch) },
	})
}
