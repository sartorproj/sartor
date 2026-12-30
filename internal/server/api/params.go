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

package api

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// listParam returns the values of a filter parameter that may be repeated
// and may hold comma-separated values; empty values are dropped.
func listParam(query url.Values, name string) []string {
	var out []string
	for _, raw := range query[name] {
		for v := range strings.SplitSeq(raw, ",") {
			if v = strings.TrimSpace(v); v != "" {
				out = append(out, v)
			}
		}
	}
	return out
}

// setParam reads a list parameter whose values all pass check, keyed by
// the value check returns; nil when the parameter has no values.
func setParam(query url.Values, name string, check func(string) (string, bool), want string) (map[string]bool, error) {
	values := listParam(query, name)
	if len(values) == 0 {
		return nil, nil
	}
	set := make(map[string]bool, len(values))
	for _, v := range values {
		key, ok := check(v)
		if !ok {
			return nil, fmt.Errorf("invalid %s %q: must be %s", name, v, want)
		}
		set[key] = true
	}
	return set, nil
}

// enumParam reads a list parameter whose values are among allowed, ignoring
// case; the set holds the allowed spelling.
func enumParam(query url.Values, name string, allowed []string) (map[string]bool, error) {
	return setParam(query, name, func(v string) (string, bool) {
		i := slices.IndexFunc(allowed, func(a string) bool { return strings.EqualFold(a, v) })
		if i < 0 {
			return "", false
		}
		return allowed[i], true
	}, "one of "+strings.Join(allowed, ", "))
}

// singleParam reads a parameter that may be given at most once.
func singleParam(query url.Values, name string) (string, bool, error) {
	values, ok := query[name]
	if !ok {
		return "", false, nil
	}
	if len(values) > 1 {
		return "", false, fmt.Errorf("%s must be given at most once", name)
	}
	return values[0], true, nil
}

// boolParam reads an optional true or false parameter, ignoring case.
func boolParam(query url.Values, name string) (*bool, error) {
	raw, ok, err := singleParam(query, name)
	if err != nil || !ok {
		return nil, err
	}
	var v bool
	switch strings.ToLower(raw) {
	case "true":
		v = true
	case "false":
	default:
		return nil, fmt.Errorf("invalid %s %q: must be true or false", name, raw)
	}
	return &v, nil
}

// intParam reads an optional integer parameter from lo to hi.
func intParam(query url.Values, name string, lo, hi, def int) (int, error) {
	raw, ok, err := singleParam(query, name)
	if err != nil {
		return 0, err
	}
	if !ok {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("invalid %s %q: must be an integer from %d to %d", name, raw, lo, hi)
	}
	return n, nil
}
