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

// Package loki reads the logs of containers from Grafana Loki.
package loki

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/integration/logsource"
	"github.com/sartorproj/sartor/internal/safehttp"
)

// The settings of the server.
const (
	variableURL       = "SARTOR_LOKI_URL"
	variableUsername  = "SARTOR_LOKI_USERNAME"
	variablePassword  = "SARTOR_LOKI_PASSWORD"
	variableToken     = "SARTOR_LOKI_TOKEN"
	variableTenant    = "SARTOR_LOKI_TENANT"
	variableNamespace = "SARTOR_LOKI_NAMESPACE_LABEL"
	variablePod       = "SARTOR_LOKI_POD_LABEL"
	variableContainer = "SARTOR_LOKI_CONTAINER_LABEL"
	variableLabel     = "SARTOR_LOKI_CLUSTER_LABEL"
	variableCluster   = "SARTOR_LOKI_CLUSTER"
)

// Provider reads logs.
var Provider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "loki", Name: "Loki", Kinds: []integration.Kind{integration.Logs},
		DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/loki.md",
		Settings: []integration.Setting{
			{Variable: variableURL, Required: true, Help: "The address of Loki without /loki/api, such as https://loki.example.com"},
			{Variable: variableUsername, Help: "The username for basic authentication"},
			{Variable: variablePassword, Secret: true, Help: "The password for basic authentication"},
			{Variable: variableToken, Secret: true, Help: "A bearer token, instead of a username and password"},
			{Variable: variableTenant, Help: "The tenant, which is sent as X-Scope-OrgID"},
			{Variable: variableNamespace, Default: "namespace", Help: "The label with the namespace. It has to be a label of the streams"},
			{Variable: variablePod, Default: "pod", Help: "The label with the name of the pod"},
			{Variable: variableContainer, Default: "container", Help: "The label with the name of the container"},
			{Variable: variableLabel, Default: "cluster", Help: "The label with the name of the cluster"},
			{Variable: variableCluster, Help: "The cluster of all logs that have no label with one"},
		},
		Rights: []string{"Read logs"},
	},
	New: func(env integration.Env, deps integration.Deps) (integration.Instance, error) {
		return newReader(env, deps)
	},
}

var (
	labelRE  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,127}$`)
	tokenRE  = regexp.MustCompile(`^[!-~]+$`)
	tenantRE = regexp.MustCompile(`^[a-zA-Z0-9!_.*'()|-]{1,512}$`)
)

// maxToken is more than any token has.
const maxToken = 8 << 10

// reader reads the logs of containers. It keeps nothing.
type reader struct {
	http   *safehttp.Client
	base   *url.URL
	header http.Header
	now    func() time.Time

	namespace, pod, container, label string
	// cluster is the one of logs without the label, or empty if nobody knows it.
	cluster string
}

var _ integration.LogReader = (*reader)(nil)

func newReader(env integration.Env, deps integration.Deps) (*reader, error) {
	base, err := logsource.ParseAddress(variableURL, env.Get(variableURL))
	if err != nil {
		return nil, err
	}
	r := &reader{
		http: deps.HTTP, base: base, header: http.Header{}, now: deps.Clock, cluster: env.Get(variableCluster),
		namespace: env.Get(variableNamespace), pod: env.Get(variablePod), container: env.Get(variableContainer), label: env.Get(variableLabel),
	}
	var seen []string
	for _, variable := range []string{variableNamespace, variablePod, variableContainer, variableLabel} {
		name := env.Get(variable)
		if !labelRE.MatchString(name) {
			return nil, errors.New(variable + " can't be the name of a label. Loki has _ for every other character, such as k8s_pod_name")
		}
		if slices.Contains(seen, name) {
			return nil, errors.New(variable + " is the same label as another one")
		}
		seen = append(seen, name)
	}
	if r.cluster != "" && !logsource.IsCluster(r.cluster) {
		return nil, errors.New(variableCluster + " can't be the name of a cluster")
	}
	username, password, token, tenant := env.Get(variableUsername), env.Get(variablePassword), env.Get(variableToken), env.Get(variableTenant)
	if err := logsource.CheckLogin(variableUsername, username, variablePassword, password); err != nil {
		return nil, err
	}
	switch {
	case token != "" && username != "":
		return nil, errors.New("only one of " + variableToken + " and " + variableUsername + " can be set")
	case len(token) > maxToken || token != "" && !tokenRE.MatchString(token):
		return nil, errors.New(variableToken + " can't be a token")
	case tenant != "" && !tenantRE.MatchString(tenant):
		return nil, errors.New(variableTenant + " can't be the name of a tenant")
	case token != "":
		r.header.Set("Authorization", "Bearer "+token)
	case username != "":
		basic := http.Request{Header: r.header}
		basic.SetBasicAuth(username, password)
	}
	if tenant != "" {
		r.header.Set("X-Scope-OrgID", tenant)
	}
	return r, nil
}

// errAnswer is for answers that aren't what Loki documents.
var errAnswer = fmt.Errorf("%w: its answer can't be read, so it may not be Loki", integration.ErrUnavailable)

func rejected(what string) error { return fmt.Errorf("%w: %s", integration.ErrRejected, what) }

// ask sends a request, and returns the data in the answer and whether it is partial.
func ask[T any](ctx context.Context, r *reader, path string, form url.Values) (*T, bool, error) {
	// In the body, the names can have any length, and aren't in the logs of proxies.
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.base.JoinPath("loki/api/v1", path).String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, false, rejected(variableURL + " isn't an address")
	}
	request.Header = r.header.Clone()
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	got, err := r.http.Do(request)
	if err := integration.Answered(got, err); err != nil {
		switch {
		case errors.Is(err, integration.ErrUnauthorized) && r.header.Get("X-Scope-OrgID") == "":
			return nil, false, fmt.Errorf("%w. If this Loki has tenants, set %s", err, variableTenant)
		case errors.Is(err, integration.ErrGone):
			return nil, false, fmt.Errorf("%w. %s has to be the address without /loki/api", err, variableURL)
		}
		return nil, false, err
	}
	var answer struct {
		Status   string            `json:"status"`
		Data     *T                `json:"data"`
		Warnings []json.RawMessage `json:"warnings"`
	}
	// The error of json can quote the answer.
	if json.Unmarshal(got.Body, &answer) != nil || answer.Status != "success" {
		return nil, false, errAnswer
	}
	return answer.Data, len(answer.Warnings) > 0, nil
}

func timeOf(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

// labels returns the labels of the streams in a time.
func (r *reader) labels(ctx context.Context, from, to time.Time) ([]string, error) {
	names, _, err := ask[[]string](ctx, r, "labels", url.Values{"start": {timeOf(from)}, "end": {timeOf(to)}})
	if err != nil || names == nil {
		return nil, err // Without any, Loki leaves them out.
	}
	return *names, nil
}

// Check implements integration.Instance. It also reads as for an alert, because an old
// Loki or a login with few rights may only refuse that.
func (r *reader) Check(ctx context.Context) error {
	now := r.now()
	q := logsource.CheckQuery(now)
	if _, err := r.last(ctx, r.where(q).selector(), q, 1); err != nil {
		return err
	}
	names, err := r.labels(ctx, now.Add(-time.Hour), now)
	if err != nil {
		return err
	}
	return r.hasNamespace(names)
}

// hasNamespace returns an error if no stream has the label with the namespace, although
// there are some.
func (r *reader) hasNamespace(names []string) error {
	if len(names) == 0 || slices.Contains(names, r.namespace) {
		return nil
	}
	return rejected("no log in Loki has the label " + r.namespace + ". Set " + variableNamespace + " to the one with the namespace")
}
