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

package provider

import (
	"fmt"
	"strings"
)

// Wording is what the users of a provider call a pull request.
type Wording struct {
	// Name is "pull request" or "merge request".
	Name string
	// Short is "PR" or "MR".
	Short string
	sign  string
}

// WordingFor returns the wording of a provider type. Anything but GitLab is
// worded as on GitHub, also records without a provider.
func WordingFor(providerType string) Wording {
	if providerType == TypeGitLab {
		return Wording{Name: "merge request", Short: "MR", sign: "!"}
	}
	return Wording{Name: "pull request", Short: "PR", sign: "#"}
}

// Numbered returns for example "pull request #12" or "merge request !12".
func (w Wording) Numbered(number int) string {
	return fmt.Sprintf("%s %s%d", w.Name, w.sign, number)
}

// Sentence returns s with an upper case first letter.
func Sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
