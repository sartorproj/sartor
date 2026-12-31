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

package datadog

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/integration"
)

// The settings of the server.
const (
	variableSite       = "SARTOR_DATADOG_SITE"
	variableAPIKey     = "SARTOR_DATADOG_API_KEY"
	variableAppKey     = "SARTOR_DATADOG_APP_KEY"
	variableClusterTag = "SARTOR_DATADOG_CLUSTER_TAG"
)

// Provider reads logs. The Atelier says whether metrics come from Datadog too, and they
// can use the same keys.
var Provider = integration.Provider{
	Descriptor: integration.Descriptor{
		ID: "datadog", Name: "Datadog", Kinds: []integration.Kind{integration.Logs, integration.Metrics},
		DocsURL: "https://github.com/sartorproj/sartor/blob/main/docs/datadog.md",
		Settings: []integration.Setting{
			{Variable: variableSite, Required: true, Help: "The site of the organization, such as datadoghq.eu"},
			{Variable: variableAPIKey, Secret: true, Required: true, Help: "An API key"},
			{Variable: variableAppKey, Secret: true, Required: true, Help: "An application key with the scopes " + metricsScope + " and " + logsScope},
			{Variable: variableClusterTag, Default: tagCluster, Help: "The tag with the name of the cluster"},
		},
		Rights: []string{metricsScope, logsScope},
	},
	New: func(env integration.Env, deps integration.Deps) (integration.Instance, error) {
		return newInstance(env, deps)
	},
}

type instance struct {
	logReader
	metrics *Client
	now     func() time.Time
}

var _ integration.LogReader = (*instance)(nil)

func newInstance(env integration.Env, deps integration.Deps) (*instance, error) {
	site, keys, tag := env.Get(variableSite), Keys{API: env.Get(variableAPIKey), Application: env.Get(variableAppKey)}, env.Get(variableClusterTag)
	switch {
	case !slices.Contains(Sites, site):
		return nil, fmt.Errorf("%s must be one of %s", variableSite, strings.Join(Sites, ", "))
	case !keyRE.MatchString(keys.API):
		return nil, errors.New(variableAPIKey + " isn't an API key")
	case !keyRE.MatchString(keys.Application):
		return nil, errors.New(variableAppKey + " isn't an application key")
	case !tagNameRE.MatchString(tag):
		return nil, errors.New(variableClusterTag + " can't be the name of a tag")
	}
	client, err := NewClient(deps.HTTP, Config{Site: site, Keys: keys, ClusterTag: tag})
	if err != nil {
		return nil, err
	}
	client.now = deps.Clock
	return &instance{logReader: logReader{api: client.api, clusterTag: tag}, metrics: client, now: deps.Clock}, nil
}

// Check implements integration.Instance. It needs one request for each scope.
func (i *instance) Check(ctx context.Context) error {
	now := i.now()
	if _, err := i.search(ctx, "*", now.Add(-time.Minute), now, 1, ""); err != nil {
		return err
	}
	return i.metrics.CheckConnection(ctx)
}

// ErrNoKeys means that this process has no keys in its environment.
var ErrNoKeys = errors.New("without metricsSource.datadog.secretRef, " + variableSite + ", " + variableAPIKey + " and " + variableAppKey + " are needed")

// EnvironmentKeys returns the keys of the server for a site. Those of another site are
// refused, because they would only be shown to somebody who has nothing to do with them.
func EnvironmentKeys(lookup func(string) (string, bool), site string) (Keys, error) {
	switch c := Provider.Configure(lookup, integration.Deps{}); {
	case c.Err != nil:
		return Keys{}, c.Err
	case c.Instance == nil:
		return Keys{}, ErrNoKeys
	default:
		a := c.Instance.(*instance).api
		if a.site != site {
			return Keys{}, fmt.Errorf("the keys in %s and %s are for the site %s, and not for %s", variableAPIKey, variableAppKey, a.site, site)
		}
		return a.keys, nil
	}
}
