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
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The hosts of services are part of what they send. Only those that everybody has are
// here, and never that of a customer.
var hosts = []string{
	"api.incident.io", "api.pagerduty.com", "events.pagerduty.com", "events.eu.pagerduty.com", "slack.com", "api.datadoghq.com", "api.datadoghq.eu",
	"adaptivecards.io", "www.w3.org", "localhost", "127.0.0.1",
}

var (
	hostRE   = regexp.MustCompile(`(?i)\bhttps?:(?:\\?/){2}(?:[^\s"'/@]*@)?([a-z0-9.-]+)`)
	emailRE  = regexp.MustCompile(`(?i)[\w.+-]+@([a-z0-9-]+(?:\.[a-z0-9-]+)+)`)
	secretRE = regexp.MustCompile(`\bxox[a-z]-\w|\bxapp-\w|\bgh[a-z]_\w{8}|\bgithub_pat_|\bglpat-|\bAKIA[0-9A-Z]{12}|\beyJ[\w-]{8,}\.` +
		`|-----BEGIN |\bwhsec_\w|\bsk-\w{16}|(?i)\bbearer [\w.~+/=-]{16}`)
	reservedRE = regexp.MustCompile(`(?i)(^|\.)(example\.(com|org|net)|example|test|invalid|localhost|svc|cluster\.local)$`)
)

// Real returns what in a fixture looks as if it wasn't invented: tokens, and hosts and
// email addresses outside the names that are reserved for examples.
func Real(content string) (found []string) {
	for _, m := range secretRE.FindAllStringIndex(content, -1) {
		found = append(found, fmt.Sprintf("a credential at byte %d", m[0]))
	}
	for _, m := range hostRE.FindAllStringSubmatch(content, -1) {
		host := strings.ToLower(m[1])
		// Names without a dot are those of services in a cluster.
		if strings.Contains(host, ".") && !reservedRE.MatchString(host) && !slices.Contains(hosts, host) {
			found = append(found, "the host "+host)
		}
	}
	for _, m := range emailRE.FindAllStringSubmatch(content, -1) {
		if !reservedRE.MatchString(m[1]) {
			found = append(found, "an email address at "+m[1])
		}
	}
	return found
}
