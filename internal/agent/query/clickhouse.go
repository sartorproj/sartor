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

package query

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/go-logr/logr"
	"sigs.k8s.io/yaml"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/metrics/clickhouse"
	"github.com/sartorproj/sartor/internal/metrics/factory"
)

// clickHouseFile is the content of the file for NewClickHouse: the settings of an
// Atelier, and which cluster the agent is in.
type clickHouseFile struct {
	autoscalingv1alpha1.ClickHouseConfig `json:",inline"`

	// Cluster is the value of clusterAttribute.
	Cluster string `json:"cluster,omitempty"`
}

// NewClickHouse returns a Proxy for the ClickHouse that a file describes.
func NewClickHouse(file, credentialsDir string, log logr.Logger) (*Proxy, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var f clickHouseFile
	if err := yaml.UnmarshalStrict(data, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if f.SecretRef != nil {
		return nil, fmt.Errorf("%s: an agent reads no Secret, so secretRef can't be used: mount it and set --clickhouse-credentials-dir", file)
	}
	cfg, err := factory.ClickHouseConfig(&f.ClickHouseConfig)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if credentialsDir != "" {
		cfg.Credentials = func() (string, string, error) {
			username, password, _, err := readCredentials(credentialsDir)
			if err == nil && username == "" {
				err = errors.New("there are no credentials for the metrics: a username is missing")
			}
			return username, password, err
		}
	}
	executor, err := clickhouse.NewExecutor(cfg, f.Cluster)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return &Proxy{clickhouse: executor, Log: log, maxResult: agentlink.MaxQueryResult}, nil
}

// Capability is what the agent can do with p.
func (p *Proxy) Capability() string {
	if p.clickhouse != nil {
		return agentlink.CapabilityClickHouse
	}
	return agentlink.CapabilityPromQL
}

func (p *Proxy) askClickHouse(ctx context.Context, m *agentv1.ClickHouseQuery) (status int, body io.ReadCloser, err error) {
	if m == nil {
		return 0, nil, fail(agentv1.QueryError_QUERY_ERROR_UNSUPPORTED, "the metrics of this agent are in ClickHouse")
	}
	q, err := clickhouse.QueryOf(m)
	if err == nil {
		status, body, err = p.clickhouse.Run(ctx, q)
	}
	if e := (*clickhouse.UnsupportedError)(nil); errors.As(err, &e) {
		err = fail(agentv1.QueryError_QUERY_ERROR_UNSUPPORTED, "%s", e.Error())
	}
	return status, body, err
}
