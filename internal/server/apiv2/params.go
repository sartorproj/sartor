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

package apiv2

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/history"
	"github.com/sartorproj/sartor/internal/server/auth"
)

const (
	defaultPageSize = 50
	maxPageSize     = 1000
)

// checkParameters refuses what the generated code lets pass: parameters the
// operation doesn't have, and values that aren't in an enumeration.
func checkParameters(next StrictHandlerFunc, operation string) StrictHandlerFunc {
	if operation == "FinishLogin" {
		return next // Identity providers add what they want.
	}
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return nil, invalid("The query can't be read: " + err.Error())
		}
		if !storable(r.URL.Path) {
			return nil, notFound("There is nothing at this path")
		}
		known := map[string]bool{}
		if params := reflect.ValueOf(request).FieldByName("Params"); params.IsValid() {
			for i := range params.NumField() {
				name, _, _ := strings.Cut(params.Type().Field(i).Tag.Get("form"), ",")
				if name == "" {
					continue // It is a header.
				}
				known[name] = true
				if value, ok := unknownValue(params.Field(i)); ok {
					return nil, invalid(fmt.Sprintf("%s: %q is not one of its values", name, value))
				}
			}
		}
		for name, values := range query {
			if !known[name] {
				return nil, invalid(fmt.Sprintf("There is no parameter %q here", name))
			}
			if !storable(strings.Join(values, "")) {
				return nil, invalid(name + " has characters that no name has")
			}
		}
		return next(ctx, w, r, request)
	}
}

// storable tells whether PostgreSQL accepts s as text. No name is anything else.
func storable(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

// unknownValue returns the first value in v that isn't in its enumeration.
func unknownValue(v reflect.Value) (any, bool) {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil, false
		}
		v = v.Elem()
	}
	if v.Kind() == reflect.Slice {
		for i := range v.Len() {
			if value, ok := unknownValue(v.Index(i)); ok {
				return value, true
			}
		}
		return nil, false
	}
	if enum, ok := v.Interface().(interface{ Valid() bool }); ok && !enum.Valid() {
		return v.Interface(), true
	}
	return nil, false
}

// value returns *p, or fallback without one.
func value[T any](p *T, fallback T) T {
	if p == nil {
		return fallback
	}
	return *p
}

// optional returns nil for the zero value, which leaves it out of the answer.
func optional[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

// filled returns nil for an empty list, which leaves it out of the answer.
func filled[T any](list []T) *[]T {
	if len(list) == 0 {
		return nil
	}
	return &list
}

// list returns nil for nil, which leaves it out of the answer, but keeps an empty list.
func list[T any](values []T) *[]T {
	if values == nil {
		return nil
	}
	return &values
}

// readable is where the caller may read.
func readable(ctx context.Context) access.Scope { return auth.CallerOf(ctx).Scope(access.Read) }

// scopeOf returns what the caller may read of these clusters and namespaces. Nil or empty
// stands for all.
func scopeOf(ctx context.Context, clusters, namespaces *[]string) (access.Scope, error) {
	return narrowed(readable(ctx), clusters, namespaces)
}

// narrowed refuses clusters of which nothing is in scope. For a namespace there is only
// nothing to be seen.
func narrowed(scope access.Scope, clusters, namespaces *[]string) (access.Scope, error) {
	if scope.Nowhere() {
		return scope, notForYou("any cluster")
	}
	for _, cluster := range value(clusters, nil) {
		if !scope.Some(cluster) {
			return scope, notForYou(fmt.Sprintf("the cluster %q", cluster))
		}
	}
	asked := func(names *[]string) []string {
		if names == nil || len(*names) == 0 {
			return nil
		}
		return *names
	}
	return scope.Narrow(asked(clusters), asked(namespaces)), nil
}

// notForYou doesn't tell whether the cluster exists.
func notForYou(what string) error {
	return forbidden("You have no rights for " + what)
}

// kindSelector is Kind or Kind.group.
type kindSelector struct {
	kind string
	// group is nil when it isn't given.
	group *string
}

func parseKind(s string) kindSelector {
	kind, group, ok := strings.Cut(s, ".")
	if !ok {
		return kindSelector{kind: kind}
	}
	return kindSelector{kind: kind, group: &group}
}

func (k kindSelector) matches(w history.Workload) bool {
	return k.kind == w.Kind && (k.group == nil || *k.group == w.Group)
}

func pageSize(p *PageSize) (int, error) {
	n := value(p, defaultPageSize)
	if n < 1 || n > maxPageSize {
		return 0, invalid(fmt.Sprintf("pageSize must be from 1 to %d", maxPageSize))
	}
	return n, nil
}

// pageToken says where a page ended. It has the place in the order and not the
// number of items before it, so nothing is skipped or shown twice when items
// come and go in the meantime.
type pageToken[T any] struct {
	// Query is a hash of the other parameters, because a place in one order
	// means nothing in another.
	Query string `json:"q"`
	Last  T      `json:"l"`
}

// queryHash identifies the parameters, without those that pages differ in.
func queryHash(operation string, params any) string {
	encoded, err := json.Marshal(params)
	if err != nil {
		panic(err) // the parameters are strings, numbers and lists of them
	}
	sum := sha256.Sum256(append([]byte(operation+"\n"), encoded...))
	return base64.RawURLEncoding.EncodeToString(sum[:9])
}

func encodePageToken[T any](query string, last T) (*string, error) {
	encoded, err := json.Marshal(pageToken[T]{Query: query, Last: last})
	if err != nil {
		return nil, err
	}
	token := base64.RawURLEncoding.EncodeToString(encoded)
	return &token, nil
}

// decodePageToken returns nil for the first page.
func decodePageToken[T any](token *PageToken, query string) (*T, error) {
	if token == nil {
		return nil, nil
	}
	refuse := func(detail string) error {
		return &auth.Problem{Status: http.StatusBadRequest, Code: auth.CodeInvalidPageToken, Detail: detail}
	}
	var decoded pageToken[T]
	encoded, err := base64.RawURLEncoding.DecodeString(*token)
	if err != nil || strings.Contains(string(encoded), `\u0000`) || json.Unmarshal(encoded, &decoded) != nil {
		return nil, refuse("pageToken is not one that this server gave out")
	}
	if decoded.Query != query {
		return nil, refuse("pageToken is of a list with other parameters")
	}
	return &decoded.Last, nil
}

// pageOf sorts rows and returns those after last, at most size, with the token
// of the next page.
func pageOf[R, P any](rows []R, size int, query string, last *P, place func(R) P, compare func(a, b P) int) ([]R, *string, error) {
	slices.SortFunc(rows, func(a, b R) int { return compare(place(a), place(b)) })
	start := 0
	if last != nil {
		start = sort.Search(len(rows), func(i int) bool { return compare(place(rows[i]), *last) > 0 })
	}
	rows = rows[start:]
	if len(rows) <= size {
		return rows, nil, nil
	}
	rows = rows[:size]
	next, err := encodePageToken(query, place(rows[size-1]))
	return rows, next, err
}
