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

// Package logsource has what the readers of logs in a service of one's own share.
package logsource

import (
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	maxAddress    = safehttp.MaxURL / 2
	maxCredential = 4 << 10
	maxCluster    = 253
)

// ParseAddress reads the base address of a service. Its error names the variable, and
// never quotes the value, which can have a password in it by mistake.
func ParseAddress(variable, raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || len(raw) > maxAddress:
		return nil, errors.New(variable + " isn't an address that starts with http:// or https://")
	case u.User != nil:
		return nil, errors.New(variable + " must not have a username or password in it, because they have variables of their own")
	case u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#"):
		return nil, errors.New(variable + " must end with the path, without ? or #")
	}
	return u, nil
}

// CheckLogin returns an error if basic authentication can't send these.
func CheckLogin(usernameVariable, username, passwordVariable, password string) error {
	switch {
	case username == "" && password != "":
		return errors.New(usernameVariable + " must be set too, because there is a " + passwordVariable)
	case strings.Contains(username, ":") || !isText(username) || len(username) > maxCredential:
		return errors.New(usernameVariable + " can't be a username")
	case !isText(password) || len(password) > maxCredential:
		return errors.New(passwordVariable + " can't be a password")
	}
	return nil
}

// IsCluster reports whether this can be the name of a cluster.
func IsCluster(name string) bool {
	return name != "" && len(name) <= maxCluster && isText(name)
}

func isText(s string) bool { return utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl) }

// CheckQuery is a query for a connection test, which looks for what most likely isn't there.
func CheckQuery(now time.Time) integration.LogQuery {
	const nothing = "sartor-check"
	return integration.LogQuery{Cluster: nothing, Namespace: nothing, Pods: []string{nothing}, Container: nothing, From: now.Add(-time.Minute), To: now}
}
