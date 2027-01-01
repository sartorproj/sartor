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

package writer

import (
	"fmt"
	"slices"
	"strings"

	"github.com/sartorproj/sartor/internal/gitops/provider"
)

const (
	changesHeading = "### Changes"

	// The markers let Sartor find the warning in a description that people may
	// have edited.
	throttlingWarningStart = "<!-- sartor:throttling-not-detected -->"
	throttlingWarningEnd   = "<!-- /sartor:throttling-not-detected -->"
)

// throttlingWarning says that the throttling of containers is unknown; empty
// without containers.
func throttlingWarning(containers []string, wording provider.Wording) string {
	if len(containers) == 0 {
		return ""
	}
	noun, their := "container", "its"
	if len(containers) > 1 {
		noun, their = "containers", "their"
	}
	return fmt.Sprintf("%s\n> [!WARNING]\n> **CPU throttling was not detected due to lack of signal** for %s `%s`: the metrics source has no usable throttling counters. "+
		"If %s CPU limit throttles the %s, the measured CPU usage is too low and so are the CPU values in this %s. Check this before merging.\n\n%s\n\n",
		throttlingWarningStart, noun, strings.Join(containers, "`, `"), their, noun, wording.Name, throttlingWarningEnd)
}

// WithThrottlingWarning returns body, the description of a pull request, with the
// warning for containers in place of the one it has, or without a warning when
// there are none. Everything else stays as it is.
func WithThrottlingWarning(body string, containers []string, providerType string) string {
	want := throttlingWarning(containers, provider.WordingFor(providerType))
	start := strings.Index(body, throttlingWarningStart)
	if start < 0 {
		if want == "" {
			return body
		}
		at := max(strings.Index(body, changesHeading), 0)
		return body[:at] + want + body[at:]
	}
	rest := body[start:]
	end := strings.Index(rest, throttlingWarningEnd)
	if end < 0 {
		// Somebody removed a part of it.
		end = len(throttlingWarningStart)
	} else {
		end += len(throttlingWarningEnd)
	}
	// GitHub returns descriptions edited in the browser with CRLF line ends.
	for strings.HasPrefix(rest[end:], "\n") || strings.HasPrefix(rest[end:], "\r\n") {
		end += strings.Index(rest[end:], "\n") + 1
	}
	if strings.TrimSpace(strings.ReplaceAll(rest[:end], "\r\n", "\n")) == strings.TrimSpace(want) {
		return body
	}
	return body[:start] + want + rest[end:]
}

// GitValue is a change of a value in Git that isn't the one that is running.
type GitValue struct {
	Text  string
	Lower bool
}

// WithGitValues returns body, a new description of a pull request, with what it does to all in front of
// its tables, which compare with what is running.
func WithGitValues(body string, all []GitValue, providerType string) string {
	if len(all) == 0 {
		return body
	}
	name := provider.WordingFor(providerType).Name
	kind, title := "NOTE", "Git has other values than what is running"
	if slices.ContainsFunc(all, func(v GitValue) bool { return v.Lower }) {
		kind, title = "WARNING", "This "+name+" lowers values in Git"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "> [!%s]\n> **%s.** The tables compare with what is running, and these values are others in Git:\n", kind, title)
	for _, v := range all {
		fmt.Fprintf(&b, "> - %s\n", v.Text)
	}
	b.WriteString("\n")
	at := max(strings.Index(body, changesHeading), 0)
	return body[:at] + b.String() + body[at:]
}
