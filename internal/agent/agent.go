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

// Package agent connects a cluster to a Sartor server. It sends what an analysis
// needs to know about the cluster, answers queries for metrics, and writes short
// results into the status of Tailorings. Nothing the server can say makes it
// change a workload. Where that is turned on, it can be asked to change the cpu and
// memory of pods, and to empty a node.
package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agent/forecast"
	"github.com/sartorproj/sartor/internal/agent/podlogs"
	"github.com/sartorproj/sartor/internal/agent/query"
	"github.com/sartorproj/sartor/internal/agent/record"
	"github.com/sartorproj/sartor/internal/agentlink"
	nodescollect "github.com/sartorproj/sartor/internal/nodes/collect"
	"github.com/sartorproj/sartor/internal/pki"
)

// Options are what an Agent needs.
type Options struct {
	// Servers are the addresses of the server, in the order they are tried.
	Servers []*url.URL
	// Pin is the hash of the server's certificate authority. It is only needed to
	// register.
	Pin string
	// PinFile has the hash if Pin is empty. Like TokenFile, it is read when it is
	// needed, and can appear later.
	PinFile string
	// TokenFile has the bootstrap token. It is read for every attempt, because the
	// token can be replaced.
	TokenFile string
	// OuterCAs are the authorities for the TLS connection to a wss address; nil
	// for those of the system.
	OuterCAs *x509.CertPool
	Identity SecretStore

	ClusterUID        string
	Instance          string
	Version           string
	KubernetesVersion string
	// OOMPatching says that this agent raises the memory of workloads itself.
	OOMPatching bool

	Collectors []*collect.Collector
	// Nodes collects nodes and pods. Nil means that this is turned off.
	Nodes *nodescollect.Collector
	// Recorder records what changes in the cluster. Nil means that this is turned off.
	Recorder *record.Recorder
	// Queries is nil when the server reaches the metrics itself.
	Queries *query.Proxy
	// Logs reads logs of pods. Nil means that this is turned off.
	Logs   *podlogs.Reader
	Status StatusWriter
	// ClusterCapabilities says what the API of the cluster can do. It is asked again from time to
	// time, because a cluster can be upgraded. Nil means that the server isn't told.
	ClusterCapabilities func(context.Context) ([]string, error)
	// Changes is nil unless the agent may change pods.
	Changes Changes
	// ApplyLimits are those of Changes, for the server.
	ApplyLimits *agentv1.ApplyLimits
	// Drains is nil unless the agent may empty nodes.
	Drains Drains
	// Forecasts answer KEDA, which finds them at ForecastAddress. Nil means that this is
	// turned off.
	Forecasts       *forecast.Store
	ForecastAddress string
	// Leases reads those of the controller, without a cache. Nil means that the
	// agent doesn't look for a controller.
	Leases client.Reader
	Log    logr.Logger
}

// StatusWriter writes into the status of Tailorings.
type StatusWriter interface {
	// Write stores the short form of a result.
	Write(ctx context.Context, result *agentv1.TailoringStatus) error
	// Connected says whether results come from the server at the moment.
	Connected(ctx context.Context, connected bool, message string) error
}

// Changes makes the changes of pods that the server asks for.
type Changes interface {
	Apply(ctx context.Context, m *agentv1.ApplyChange) error
	Undo(ctx context.Context, m *agentv1.UndoChange) error
	Brake(ctx context.Context, m *agentv1.SetBrake) error
}

// Drains empties nodes when the server asks for it.
type Drains interface {
	// Run answers a query for a plan.
	Run(ctx context.Context, q *agentv1.Query, send func(*agentv1.QueryResult) error)
	Begin(ctx context.Context, m *agentv1.StartDrain) error
	Stop(ctx context.Context, m *agentv1.StopDrain) error
	// Heard says that the server is there. Without it, a drain is taken back.
	Heard()
	// Report is what the server should know, or nil before that is clear. Changed is readable
	// after it changed.
	Report() *agentv1.DrainReport
	Changed() <-chan struct{}
}

// timing is different in tests.
type timing struct {
	// dial is how long one address has to answer.
	dial time.Duration
	// start is how long the server has for its first message.
	start time.Duration
	// retry is the shortest time between two attempts, and retryMax the longest.
	retry, retryMax time.Duration
	// files is how often the token and the hash are looked for while they are
	// missing.
	files time.Duration
	// refused is how long the agent waits when only a person can help.
	refused time.Duration
	// superseded and tooOld are how long the agent waits after these refusals.
	superseded, tooOld time.Duration
	// sync is how often changes are sent.
	sync time.Duration
	// volatile is how often changes are sent that happen all the time.
	volatile time.Duration
	// renew is how often the age of the certificate is checked.
	renew time.Duration
	// renewAgain is the shortest time between two requests for a certificate.
	renewAgain time.Duration
	// away is after how long without a connection the Tailorings say so.
	away time.Duration
	// controller is how often the agent looks for a controller, and cluster how often for what
	// the API of the cluster can do.
	controller, cluster time.Duration
	// discover is how long the API of the cluster has to say that.
	discover time.Duration
}

var defaultTiming = timing{
	dial: 10 * time.Second, start: 15 * time.Second, discover: 5 * time.Second, retry: time.Second, retryMax: 5 * time.Minute,
	files: 5 * time.Second, refused: time.Minute, superseded: 5 * time.Minute, tooOld: 10 * time.Minute, sync: 10 * time.Second, volatile: 5 * time.Minute,
	renew: time.Hour, renewAgain: 2 * time.Minute, away: 15 * time.Minute, controller: controllerCheck, cluster: 10 * time.Minute,
}

// Agent keeps a connection to the server.
type Agent struct {
	options  Options
	timing   timing
	identity *identity
	sync     syncState
	nodes    nodesState
	presence presence
	// controller is what is known about a controller in the cluster.
	controller controllerWatch
	// cluster is what the server was told about the API of the cluster.
	cluster []string

	// renewed is when the agent last asked for a new certificate.
	renewed time.Time
	// revoked is true when the server doesn't accept the certificate any more.
	revoked bool
}

// New returns an agent.
func New(options Options) *Agent { return newAgent(options, defaultTiming) }

func newAgent(options Options, t timing) *Agent {
	return &Agent{options: options, timing: t, sync: newSyncState(), presence: presence{since: time.Now()}, controller: controllerWatch{leases: options.Leases}}
}

// NeedLeaderElection makes sure that only one process of a cluster connects.
func (*Agent) NeedLeaderElection() bool { return true }

// refusal is an answer of the server that says why it doesn't want the agent.
type refusal struct{ *agentv1.Refused }

func (r *refusal) Error() string {
	text := r.GetMessage()
	if v := r.GetMinimumVersion(); v != "" {
		text += "; the oldest version it accepts is " + v
	}
	if u := r.GetHelpUrl(); u != "" {
		text += " (see " + u + ")"
	}
	return text
}

var (
	errNoToken = errors.New("the cluster is not registered and there is no new bootstrap token: create one with " +
		"\"server clusters token\" and put it in the Secret for the agent")
	errNoPin = errors.New("the hash of the server's certificate authority is needed to register: " +
		"set --server-ca-hash to what \"server agent-ca hash\" prints, or put it in the file of --server-ca-hash-file")
	// errAgain ends a connection that worked, to connect again at once.
	errAgain = errors.New("connecting again")
	// errClusterChanged ends a connection to tell the server what the cluster can do now.
	errClusterChanged = errors.New("the API of the cluster has changed")
)

// reconnectError is the request of the server to come back.
type reconnectError struct{ spread time.Duration }

func (*reconnectError) Error() string { return "the server is stopping" }

// Start connects and connects again until ctx is done.
func (a *Agent) Start(ctx context.Context) error {
	var background sync.WaitGroup
	defer background.Wait()
	background.Go(func() { a.presence.run(ctx, a.options, a.timing) })
	background.Go(func() { a.controller.run(ctx, a.timing.controller) })

	log := a.options.Log
	wait, last := a.timing.retry, ""
	for {
		began := time.Now()
		err := a.attempt(ctx)
		if ctx.Err() != nil {
			return nil
		}
		connected.Set(0)
		if time.Since(began) > time.Minute {
			wait, last = a.timing.retry, ""
		}
		var pause time.Duration
		pause, wait = a.pause(err, wait)
		if text := err.Error(); text != last {
			log.Info("Not connected to the server", "reason", text, "retryIn", pause.Round(time.Second).String())
			last = text
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(pause):
		}
	}
}

// pause returns how long to wait after an error, and the next wait for errors
// that go away by themselves.
func (a *Agent) pause(err error, wait time.Duration) (pause, next time.Duration) {
	var again *reconnectError
	var refused *refusal
	switch {
	case errors.Is(err, errAgain), errors.Is(err, errClusterChanged):
		return 0, a.timing.retry
	case errors.As(err, &again):
		return randomPart(min(again.spread, a.timing.retryMax)), a.timing.retry
	case errors.Is(err, errNoToken), errors.Is(err, errNoPin):
		return a.timing.files, a.timing.retry
	case errors.As(err, &refused):
		switch refused.GetReason() {
		case agentv1.RefusalReason_REFUSAL_REASON_AGENT_TOO_OLD:
			return spread(a.timing.tooOld), a.timing.retry
		case agentv1.RefusalReason_REFUSAL_REASON_SUPERSEDED:
			return spread(a.timing.superseded), a.timing.retry
		case agentv1.RefusalReason_REFUSAL_REASON_UNAVAILABLE, agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE,
			agentv1.RefusalReason_REFUSAL_REASON_UNSPECIFIED:
		default:
			return spread(a.timing.refused), a.timing.retry
		}
	}
	return spread(wait), min(2*wait, a.timing.retryMax)
}

func randomPart(d time.Duration) time.Duration { return time.Duration(rand.Int64N(max(1, int64(d)))) }

// spread keeps many agents from coming at the same time.
func spread(d time.Duration) time.Duration { return d*3/4 + randomPart(d/2) }

// attempt connects, after registering the cluster if that is needed. It returns
// when the connection is over.
func (a *Agent) attempt(ctx context.Context) (err error) {
	defer func() {
		if errors.Is(err, errIdentityChanged) {
			a.identity, a.revoked = nil, false
		}
	}()
	if a.identity == nil {
		if err := a.loadIdentity(ctx); err != nil {
			return err
		}
	}
	if a.revoked || !a.identity.valid(time.Now()) {
		if err := a.register(ctx); err != nil {
			a.noteRefusal(err)
			return err
		}
	}
	err = a.connect(ctx)
	if untrusted(err) && a.newToken() != "" {
		// The server has another authority now, and somebody made a token for it.
		if registered := a.register(ctx); registered != nil {
			return registered
		}
		return errAgain
	}
	switch a.noteRefusal(err) {
	case agentv1.RefusalReason_REFUSAL_REASON_CERTIFICATE_REVOKED, agentv1.RefusalReason_REFUSAL_REASON_OTHER_CLUSTER:
		a.revoked = true
		if a.newToken() != "" {
			return errAgain
		}
	}
	return err
}

// noteRefusal returns the reason if err is a refusal.
func (a *Agent) noteRefusal(err error) agentv1.RefusalReason {
	var refused *refusal
	if !errors.As(err, &refused) {
		return agentv1.RefusalReason_REFUSAL_REASON_UNSPECIFIED
	}
	refusals.WithLabelValues(strings.ToLower(strings.TrimPrefix(refused.GetReason().String(), "REFUSAL_REASON_"))).Inc()
	switch refused.GetReason() {
	case agentv1.RefusalReason_REFUSAL_REASON_UNAVAILABLE, agentv1.RefusalReason_REFUSAL_REASON_INVALID_MESSAGE,
		agentv1.RefusalReason_REFUSAL_REASON_SUPERSEDED: // Another attempt or another agent is going to connect.
	default:
		a.presence.refused(refused.Error())
	}
	return refused.GetReason()
}

// untrusted reports whether the certificate of the server isn't from the
// authority that the agent knows. gRPC only passes on the text.
func untrusted(err error) bool {
	return err != nil && strings.Contains(err.Error(), "tls: failed to verify certificate")
}

func (a *Agent) loadIdentity(ctx context.Context) error {
	i, err := a.options.Identity.load(ctx)
	if i == nil {
		return err
	}
	switch {
	case err != nil:
		a.options.Log.Error(err, "The stored certificate can't be used, the cluster has to be registered again")
		i = &identity{mark: i.mark, stored: i.stored}
	case i.clusterUID != "" && i.clusterUID != a.options.ClusterUID:
		a.options.Log.Info("The stored certificate is from another cluster, ignoring it")
		i = &identity{stored: i.stored}
	}
	i.clusterUID = a.options.ClusterUID
	a.identity = i
	if i.certificate != nil {
		certificateExpiry.Set(float64(i.certificate.NotAfter.Unix()))
	}
	return nil
}

// newToken returns the bootstrap token if it wasn't used by this agent.
func (a *Agent) newToken() string {
	data, err := os.ReadFile(a.options.TokenFile)
	if err != nil {
		return ""
	}
	token := strings.TrimSpace(string(data))
	if id, ok := agentlink.TokenID(token); ok && id == a.identity.tokenID {
		return ""
	}
	return token
}

func (a *Agent) pin() (string, error) {
	if a.options.Pin != "" {
		return a.options.Pin, nil
	}
	data, err := os.ReadFile(a.options.PinFile)
	if err != nil || len(bytes.TrimSpace(data)) == 0 {
		return "", errNoPin
	}
	pin, err := pki.ParsePin(string(data))
	if err != nil {
		return "", fmt.Errorf("--server-ca-hash-file: %w", err)
	}
	return pin, nil
}

// register exchanges the bootstrap token for a certificate.
func (a *Agent) register(ctx context.Context) error {
	token := a.newToken()
	switch {
	case token == "" && a.identity.certificate != nil && !a.revoked:
		return fmt.Errorf("the certificate expired on %s: %w", a.identity.certificate.NotAfter.Format(time.DateOnly), errNoToken)
	case token == "":
		return errNoToken
	}
	pin, err := a.pin()
	if err != nil {
		return err
	}
	// The same key gets the same certificate again if the answer was lost.
	if a.identity.nextKey == nil {
		key, err := pki.NewKey()
		if err != nil {
			return err
		}
		next := *a.identity
		next.nextKey = key
		if err := a.options.Identity.save(ctx, &next); err != nil {
			return err
		}
		*a.identity = next
	}
	request, err := pki.NewRequest(a.identity.nextKey)
	if err != nil {
		return err
	}
	var registered *agentv1.RegisterResponse
	err = a.eachServer(ctx, pki.PinnedConfig(pin), func(ctx context.Context, c agentv1.AgentServiceClient, _ *url.URL) error {
		ctx, cancel := context.WithTimeout(ctx, a.timing.dial+a.timing.start)
		defer cancel()
		registered, err = c.Register(ctx, &agentv1.RegisterRequest{Token: token, CertificateRequest: request, Agent: a.describe(ctx)})
		return err
	})
	if err != nil {
		return fmt.Errorf("the cluster could not be registered: %w", err)
	}
	certificate, err := x509.ParseCertificate(registered.GetCertificate())
	if err != nil {
		return fmt.Errorf("the certificate that the server sent can't be used: %w", err)
	}
	authorities, err := pki.ParseCertificates(registered.GetCertificateAuthorities())
	if err != nil {
		return fmt.Errorf("the certificate authorities that the server sent can't be used: %w", err)
	}
	next := *a.identity
	if err := next.use(certificate); err != nil {
		return err
	}
	next.authorities = authorities
	next.tokenID, _ = agentlink.TokenID(token)
	if err := a.options.Identity.save(ctx, &next); err != nil {
		return err // The next attempt gets the same certificate.
	}
	*a.identity, a.revoked = next, false
	a.nodes = nodesState{} // The server may have removed the cluster with all it had.
	certificateExpiry.Set(float64(certificate.NotAfter.Unix()))
	a.options.Log.Info("Registered the cluster", "cluster", registered.GetCluster(), "certificateExpires", certificate.NotAfter)
	return nil
}

func (a *Agent) describe(ctx context.Context) *agentv1.Agent {
	capabilities := append([]string{agentlink.CapabilitySnapshot, agentlink.CapabilityStatus, agentlink.CapabilityCertificate, agentlink.CapabilityMark,
		agentlink.CapabilityNodes, agentlink.CapabilityChanges, agentlink.CapabilityPodLogs}, collect.Capabilities()...)
	if a.options.Queries != nil {
		capabilities = append(capabilities, a.options.Queries.Capability())
	}
	if slices.ContainsFunc(a.options.Collectors, func(c *collect.Collector) bool { return c.Capability == collect.CapabilityPodStart }) {
		capabilities = append(capabilities, collect.CapabilityPodStart)
	}
	if a.options.OOMPatching {
		capabilities = append(capabilities, agentlink.CapabilityOOMPatching)
	}
	if a.options.Changes != nil {
		capabilities = append(capabilities, agentlink.CapabilityApply, collect.CapabilityApplied)
	}
	if a.options.Drains != nil {
		capabilities = append(capabilities, agentlink.CapabilityDrain)
	}
	a.cluster = nil
	if a.options.ClusterCapabilities != nil {
		var err error
		if a.cluster, err = a.clusterCapabilities(ctx); err != nil {
			a.options.Log.Info("Can't find out what the API of the cluster can do", "error", err.Error())
		}
		capabilities = append(capabilities, a.cluster...)
	}
	address := ""
	if a.options.Forecasts != nil {
		capabilities, address = append(capabilities, agentlink.CapabilityForecast), a.options.ForecastAddress
	}
	return &agentv1.Agent{
		Version: a.options.Version, ClusterUid: a.options.ClusterUID, Instance: a.options.Instance,
		KubernetesVersion: a.options.KubernetesVersion, Capabilities: capabilities, ForecastAddress: address,
	}
}

// clusterCapabilities gives the API of the cluster only a part of the time that the server waits for
// the agent.
func (a *Agent) clusterCapabilities(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timing.discover)
	defer cancel()
	return a.options.ClusterCapabilities(ctx)
}

// answer turns the error of a call into a refusal, if it is one.
func answer(err error) error {
	s, ok := status.FromError(err)
	if !ok {
		return err
	}
	for _, d := range s.Details() {
		if r, ok := d.(*agentv1.Refused); ok {
			return &refusal{r}
		}
	}
	return errors.New(cmp.Or(s.Message(), s.Code().String()))
}

// unreachable reports whether another address may work better.
func unreachable(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Internal, codes.Unknown, codes.Unimplemented:
		var refused *refusal
		return !errors.As(answer(err), &refused)
	}
	return false
}
