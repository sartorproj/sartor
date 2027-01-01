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

package agent

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/encoding/gzip"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/tunnel"
)

const (
	schemeGRPC = "grpcs"
	schemeWSS  = "wss"
	schemeWS   = "ws"
)

// ParseServers reads addresses of the server that are separated by commas.
func ParseServers(list string) ([]*url.URL, error) {
	var out []*url.URL
	for raw := range strings.SplitSeq(list, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			return nil, errors.New("one of the addresses can't be read")
		}
		if u.User != nil {
			return nil, errors.New("the addresses must not have a user or password")
		}
		if u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
			return nil, fmt.Errorf("the address %q must look like grpcs://host:port or wss://host", raw)
		}
		switch u.Scheme {
		case schemeGRPC:
			if u.Port() == "" || strings.Trim(u.Path, "/") != "" {
				return nil, fmt.Errorf("the address %q must have a port and no path", raw)
			}
		case schemeWSS, schemeWS:
			if strings.Trim(u.Path, "/") == "" {
				u.Path = tunnel.Path
			}
		default:
			return nil, fmt.Errorf("the address %q must begin with grpcs://, wss:// or ws://", raw)
		}
		out = append(out, u)
	}
	if len(out) == 0 {
		return nil, errors.New("there is no address of a server")
	}
	return out, nil
}

// eachServer calls fn with a client for each address until one can be reached.
func (a *Agent) eachServer(
	ctx context.Context, config *tls.Config, fn func(context.Context, agentv1.AgentServiceClient, *url.URL) error,
) error {
	var failures []error
	for _, server := range a.options.Servers {
		err := a.withServer(ctx, server, config, fn)
		if err == nil || ctx.Err() != nil {
			return err
		}
		if !unreachable(err) {
			return answer(err)
		}
		failures = append(failures, fmt.Errorf("%s: %w", server, answer(err)))
	}
	return errors.Join(failures...)
}

func (a *Agent) withServer(
	ctx context.Context, server *url.URL, config *tls.Config, fn func(context.Context, agentv1.AgentServiceClient, *url.URL) error,
) error {
	options := []grpc.DialOption{
		grpc.WithTransportCredentials(credentials.NewTLS(config)),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoff.DefaultConfig, MinConnectTimeout: a.timing.dial}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(agentlink.MaxMessage), grpc.UseCompressor(gzip.Name)),
		grpc.WithDisableServiceConfig(),
	}
	target := "dns:///" + server.Host
	if server.Scheme != schemeGRPC {
		target = "passthrough:///" + server.Host
		client := &http.Client{Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: a.options.OuterCAs},
			TLSHandshakeTimeout: a.timing.dial, DisableKeepAlives: true,
		}}
		options = append(options, grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return tunnel.Dial(ctx, client, server)
		}))
	}
	conn, err := grpc.NewClient(target, options...)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	return fn(ctx, agentv1.NewAgentServiceClient(conn), server)
}

// connect keeps one connection until it is over, and returns why.
func (a *Agent) connect(ctx context.Context) error {
	var over error
	err := a.eachServer(ctx, a.identity.tlsConfig(), func(ctx context.Context, c agentv1.AgentServiceClient, server *url.URL) error {
		ctx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		// The first answer is limited, the stream is not.
		late := time.AfterFunc(a.timing.dial+a.timing.start, func() { cancel(errors.New("the server did not answer in time")) })
		stream, err := c.Connect(ctx)
		if err == nil {
			err = stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{
				Agent: a.describe(ctx), Mark: a.identity.mark, ApplyLimits: a.options.ApplyLimits,
			}}})
		}
		if err != nil && stream == nil {
			return err
		}
		// A failed Send only says that the stream is over. Recv has the reason.
		first, err := stream.Recv()
		if !late.Stop() && err != nil {
			return context.Cause(ctx)
		}
		if err != nil {
			return err
		}
		// From here on it is this address that works.
		switch m := first.GetMessage().(type) {
		case *agentv1.ConnectResponse_Refused:
			over = &refusal{m.Refused}
		case *agentv1.ConnectResponse_Reconnect:
			over = &reconnectError{m.Reconnect.GetSpread().AsDuration()}
		case *agentv1.ConnectResponse_Welcome:
			over = a.serve(ctx, func() { cancel(nil) }, stream, m.Welcome, server)
		default:
			over = errors.New("the server did not begin with Welcome")
		}
		return nil
	})
	if err != nil {
		return err
	}
	return over
}
