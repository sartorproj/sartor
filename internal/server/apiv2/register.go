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
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/server/auth"
)

// AgentAccess is what an agent has to know to connect.
type AgentAccess struct {
	// CAHash is that of the certificate authority.
	CAHash string
	// Servers are the addresses for agents, which ServerAddress accepts.
	Servers []string
}

// ServerAddress is what the address of a server for agents looks like. Those are
// put into commands for a shell.
var ServerAddress = regexp.MustCompile(`^(grpcs://[A-Za-z0-9.:\[\]-]+:[0-9]+|wss://[A-Za-z0-9.:\[\]-]+(/[A-Za-z0-9._~/-]*)?)$`)

const (
	defaultTokenMinutes = 60
	maxTokenMinutes     = 7 * 24 * 60
)

// registrar checks that the caller may add agents. For a new cluster it is "".
func (h *handler) registrar(ctx context.Context, cluster string) error {
	if h.Agents == nil {
		return &auth.Problem{Status: http.StatusNotImplemented, Code: auth.CodeAgentsRequired,
			Detail: "Agents can't connect to this server: it was started without --agent-ca-dir"}
	}
	if _, err := administrator(ctx); err != nil {
		return err
	}
	if !auth.CallerOf(ctx).May(auth.Administer, auth.Object{Cluster: cluster}) {
		if cluster != "" {
			return notFound("There is no such cluster")
		}
		return &auth.Problem{Status: http.StatusForbidden, Code: auth.CodeForbidden, Detail: "This needs an API key for all clusters"}
	}
	return nil
}

func clusterProblem(err error) error {
	if wrong := (*clusters.NameError)(nil); errors.As(err, &wrong) {
		return invalid(strings.ToUpper(err.Error()[:1]) + err.Error()[1:])
	}
	return knownProblem(err, []known{
		{clusters.ErrExists, http.StatusConflict, auth.CodeClusterExists},
		{clusters.ErrUnknown, http.StatusNotFound, auth.CodeNotFound},
	})
}

func lifetimeOf(minutes *int) (time.Duration, error) {
	m := value(minutes, defaultTokenMinutes)
	if m < 1 || m > maxTokenMinutes {
		return 0, invalid(fmt.Sprintf("tokenMinutes must be from 1 to %d", maxTokenMinutes))
	}
	return time.Duration(m) * time.Minute, nil
}

func (h *handler) CreateCluster(ctx context.Context, r CreateClusterRequestObject) (CreateClusterResponseObject, error) {
	if err := h.registrar(ctx, ""); err != nil {
		return nil, err
	}
	if source := r.Body.MetricsSource; source != nil && !source.Valid() {
		return nil, invalid("metricsSource must be auto, agent or central")
	}
	lifetime, err := lifetimeOf(r.Body.TokenMinutes)
	if err != nil {
		return nil, err
	}
	token, expires, err := h.Agents.Add(ctx, clusters.New{
		Name: r.Body.Name, Source: (*clusters.MetricsSource)(r.Body.MetricsSource), Label: value(r.Body.MetricsLabel, ""), TokenLifetime: lifetime,
	}, actor.From(ctx))
	if err != nil {
		return nil, clusterProblem(err)
	}
	return CreateCluster201JSONResponse(h.registration(r.Body.Name, token, expires)), nil
}

func (h *handler) CreateBootstrapToken(ctx context.Context, r CreateBootstrapTokenRequestObject) (CreateBootstrapTokenResponseObject, error) {
	if err := h.registrar(ctx, r.Cluster); err != nil {
		return nil, err
	}
	lifetime, err := lifetimeOf(r.Body.TokenMinutes)
	if err != nil {
		return nil, err
	}
	token, expires, err := h.Agents.CreateToken(ctx, r.Cluster, actor.From(ctx), value(r.Body.Replaces, false), lifetime)
	if err != nil {
		return nil, clusterProblem(err)
	}
	return CreateBootstrapToken201JSONResponse(h.registration(r.Cluster, token, expires)), nil
}

const (
	agentManifests = "https://github.com/sartorproj/sartor/config/agent"
	// exampleServers are the addresses in config/agent/agent.yaml.
	exampleServers = "grpcs://sartor.example.com:8443,wss://sartor.example.com"
)

var released = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$`)

func (h *handler) registration(cluster, token string, expires time.Time) ClusterRegistration {
	ref, image := "main", "main"
	if released.MatchString(h.Version) {
		image = strings.TrimPrefix(h.Version, "v")
		ref = "v" + image
	}
	install, servers := "Install the agent", strings.Join(h.AgentAccess.Servers, ",")
	if servers == "" {
		install += ", with the address of this server instead of the examples"
	}
	return ClusterRegistration{
		Cluster: cluster, Token: token, TokenExpiresAt: expires.UTC(), CaHash: h.AgentAccess.CAHash,
		Servers: append([]string{}, h.AgentAccess.Servers...),
		Commands: []InstallCommand{
			{Description: "Create the namespace", Command: "kubectl create namespace sartor-agent --dry-run=client -o yaml | kubectl apply -f -"},
			{Description: "Store the token for the agent", Command: fmt.Sprintf(
				"kubectl create secret generic sartor-agent-token -n sartor-agent --from-literal=token='%s' --from-literal=ca-hash='%s' "+
					"--dry-run=client -o yaml | kubectl apply -f -", token, h.AgentAccess.CAHash)},
			{Description: install, Command: fmt.Sprintf(
				"kubectl kustomize '%s?ref=%s' | sed -e 's#--server=%s#--server=%s#' -e 's#/sartor-agent:main#/sartor-agent:%s#' | kubectl apply --server-side -f -",
				agentManifests, ref, exampleServers, cmp.Or(servers, exampleServers), image)},
		},
	}
}
