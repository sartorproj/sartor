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
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/grpc"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/apply"
	"github.com/sartorproj/sartor/internal/agent/forecast"
	"github.com/sartorproj/sartor/internal/agent/query"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/pki"
)

type stream = grpc.BidiStreamingClient[agentv1.ConnectRequest, agentv1.ConnectResponse]

const (
	// maxResults is how many results can wait to be written into a status.
	maxResults = 64
	// maxChanges is how many changes of pods can wait, and maxBrakes how many pauses and
	// stops can be stored at once.
	maxChanges, maxBrakes = 64, 16
	// changeTime is how long storing one of them can take.
	changeTime = time.Minute
	// flushTime is how long the last answers have to leave when the agent stops.
	flushTime = 2 * time.Second
)

// session is one connection.
type session struct {
	*Agent
	log       logr.Logger
	stream    stream
	heartbeat time.Duration
	// serverDigest is that of the objects the server had at the start.
	serverDigest []byte
	// withNodes is true when nodes and pods are collected and the server stores them.
	// An older one wouldn't confirm the messages with them.
	withNodes bool
	// withChanges is true when the server stores what changed in the cluster.
	withChanges bool

	ctx    context.Context
	cancel context.CancelCauseFunc

	// out has the messages in the order they are sent.
	out chan *agentv1.ConnectRequest
	// unacknowledged has an entry for every numbered message without an Ack.
	unacknowledged chan struct{}
	// sent is the number of the last message, acknowledged that of the last Ack.
	// Only receiveAll uses acknowledged.
	sent         atomic.Uint64
	acknowledged uint64
	// heard is when the last message arrived.
	heard    atomic.Int64
	resync   chan struct{}
	settings chan *agentv1.Settings
	issued   chan *agentv1.CertificateIssued
	marks    chan *agentv1.SetMark
	results  chan *agentv1.TailoringStatus
	// changes has what is done one after the other, and brakes has room for what can't
	// wait for that.
	changes chan func()
	brakes  chan struct{}

	// forecasts are those that the server has sent. Only receiveAll uses them.
	forecasts forecast.Seen

	mu      sync.Mutex
	queries map[uint64]context.CancelFunc
}

// serve keeps the connection until it is over, and returns why. hangUp ends the
// stream.
func (a *Agent) serve(
	ctx context.Context, hangUp func(), stream stream, welcome *agentv1.Welcome, server *url.URL,
) error {
	s := &session{
		Agent: a, stream: stream, heartbeat: agentlink.HeartbeatInterval, serverDigest: welcome.GetDigest(),
		log:            a.options.Log.WithValues("cluster", welcome.GetCluster(), "server", server.String()),
		out:            make(chan *agentv1.ConnectRequest, 16),
		unacknowledged: make(chan struct{}, agentlink.MaxUnacknowledged),
		resync:         make(chan struct{}, 1), settings: make(chan *agentv1.Settings, 1),
		issued: make(chan *agentv1.CertificateIssued, 1), marks: make(chan *agentv1.SetMark, 1),
		results: make(chan *agentv1.TailoringStatus, maxResults),
		queries: map[uint64]context.CancelFunc{}, forecasts: forecast.Seen{},
		withNodes:   a.options.Nodes != nil && slices.Contains(welcome.GetCapabilities(), agentlink.CapabilityNodes),
		withChanges: slices.Contains(welcome.GetCapabilities(), agentlink.CapabilityChanges),
		changes:     make(chan func(), maxChanges),
		brakes:      make(chan struct{}, maxBrakes),
	}
	if d := welcome.GetHeartbeatInterval().AsDuration(); d > 0 {
		s.heartbeat = d
	}
	s.ctx, s.cancel = context.WithCancelCause(ctx)
	s.heard.Store(time.Now().UnixNano())
	s.log.Info("Connected to the server", "serverVersion", welcome.GetServerVersion())
	connected.Set(1)
	if a.options.Recorder != nil {
		a.options.Recorder.Connected()
	}
	a.presence.connected()
	defer a.presence.disconnected()

	var wg sync.WaitGroup
	for _, fn := range []func() error{s.receiveAll, s.sendAll, s.syncAll, s.watch, s.keepIdentity, s.writeResults, s.collectNodes, s.makeChanges, s.watchCluster, s.reportDrains} {
		wg.Go(func() {
			if err := fn(); err != nil {
				s.cancel(err)
			}
		})
	}
	<-s.ctx.Done()
	hangUp()
	wg.Wait()
	a.sync.confirm(s.acknowledged)
	a.nodes.confirm(s.acknowledged)
	return context.Cause(s.ctx)
}

// watchCluster ends the connection when the API of the cluster can do something else than the server
// was told.
func (s *session) watchCluster() error {
	if s.options.ClusterCapabilities == nil {
		return nil
	}
	for {
		select {
		case <-s.ctx.Done():
			return nil
		case <-time.After(s.timing.cluster):
		}
		if now, err := s.clusterCapabilities(s.ctx); err == nil && !slices.Equal(now, s.cluster) {
			return errClusterChanged
		}
	}
}

func (s *session) receiveAll() error {
	for {
		m, err := s.stream.Recv()
		if errors.Is(err, io.EOF) {
			return errors.New("the server closed the connection")
		}
		if err != nil {
			return fmt.Errorf("the connection was lost: %w", answer(err))
		}
		s.heard.Store(time.Now().UnixNano())
		if s.options.Drains != nil {
			s.options.Drains.Heard()
		}
		if err := s.receive(m); err != nil {
			return err
		}
	}
}

func (s *session) receive(m *agentv1.ConnectResponse) error {
	switch m := m.GetMessage().(type) {
	case *agentv1.ConnectResponse_Refused:
		return &refusal{m.Refused}
	case *agentv1.ConnectResponse_Reconnect:
		return &reconnectError{m.Reconnect.GetSpread().AsDuration()}
	case *agentv1.ConnectResponse_Ack:
		if m.Ack.GetNumber() > s.sent.Load() {
			return errors.New("the server confirmed a message that wasn't sent")
		}
		for ; s.acknowledged < m.Ack.GetNumber(); s.acknowledged++ {
			<-s.unacknowledged
		}
		lastSent.SetToCurrentTime()
		if s.options.Recorder != nil {
			s.options.Recorder.Confirmed(m.Ack.GetNumber())
		}
	case *agentv1.ConnectResponse_ResyncRequest:
		s.log.Info("The server asked for all objects", "reason", m.ResyncRequest.GetReason())
		select {
		case s.resync <- struct{}{}:
		default:
		}
	case *agentv1.ConnectResponse_Settings:
		return offer(s.ctx, s.settings, m.Settings)
	case *agentv1.ConnectResponse_CertificateIssued:
		return offer(s.ctx, s.issued, m.CertificateIssued)
	case *agentv1.ConnectResponse_SetMark:
		return offer(s.ctx, s.marks, m.SetMark)
	case *agentv1.ConnectResponse_RecorderSettings:
		s.backfill(m.RecorderSettings)
	case *agentv1.ConnectResponse_Query:
		s.query(m.Query)
	case *agentv1.ConnectResponse_CancelQuery:
		s.mu.Lock()
		if cancel := s.queries[m.CancelQuery.GetId()]; cancel != nil {
			cancel()
		}
		s.mu.Unlock()
	case *agentv1.ConnectResponse_HeartbeatReply:
		if t := m.HeartbeatReply.GetTime(); t != nil && s.options.Forecasts != nil {
			s.options.Forecasts.SetServerTime(t.AsTime())
		}
	case *agentv1.ConnectResponse_Forecasts:
		if s.options.Forecasts != nil {
			s.answerCommand(m.Forecasts.GetId(), s.options.Forecasts.Take(s.ctx, m.Forecasts, s.forecasts))
		}
	case *agentv1.ConnectResponse_TailoringStatus:
		select {
		case s.results <- m.TailoringStatus:
		default:
			go s.answerCommand(m.TailoringStatus.GetId(), errors.New("the agent has too many results to write"))
		}
	case *agentv1.ConnectResponse_ApplyChange:
		s.change(m.ApplyChange.GetId(), func(ctx context.Context) error { return s.options.Changes.Apply(ctx, m.ApplyChange) })
	case *agentv1.ConnectResponse_UndoChange:
		s.change(m.UndoChange.GetId(), func(ctx context.Context) error { return s.options.Changes.Undo(ctx, m.UndoChange) })
	case *agentv1.ConnectResponse_SetBrake:
		s.brake(m.SetBrake)
	case *agentv1.ConnectResponse_StartDrain:
		s.drain(m.StartDrain.GetId(), func(ctx context.Context) error { return s.options.Drains.Begin(ctx, m.StartDrain) })
	case *agentv1.ConnectResponse_StopDrain:
		s.drain(m.StopDrain.GetId(), func(ctx context.Context) error { return s.options.Drains.Stop(ctx, m.StopDrain) })
	}
	return nil // Others are from a newer server.
}

func offer[T any](ctx context.Context, c chan T, v T) error {
	select {
	case c <- v:
	case <-ctx.Done():
	}
	return nil
}

func (s *session) sendAll() error {
	for {
		select {
		case <-s.ctx.Done():
			return nil
		case m := <-s.out:
			if err := s.stream.Send(m); err != nil {
				// receiveAll gets the reason.
				select {
				case <-s.ctx.Done():
				case <-time.After(flushTime):
				}
				return errors.New("the connection was lost")
			}
		}
	}
}

// send queues a message without a number.
func (s *session) send(m *agentv1.ConnectRequest) error {
	select {
	case s.out <- m:
		return nil
	case <-s.ctx.Done():
		return context.Cause(s.ctx)
	}
}

// watch ends a connection on which nothing arrives any more.
func (s *session) watch() error {
	silence := agentlink.SilentIntervals * s.heartbeat
	for {
		left := silence - time.Since(time.Unix(0, s.heard.Load()))
		if left <= 0 {
			return errors.New("the server is silent")
		}
		select {
		case <-time.After(left):
		case <-s.ctx.Done():
			return nil
		}
	}
}

// query answers a query in the background.
func (s *session) query(q *agentv1.Query) {
	refuse := func(reason agentv1.QueryError, message string) {
		queries.WithLabelValues("refused").Inc()
		go func() { _ = s.sendResult(query.Failed(q.GetId(), reason, message)) }()
	}
	var run func(context.Context, *agentv1.Query, func(*agentv1.QueryResult) error)
	switch {
	case q.GetPodLogs() != nil && s.options.Logs == nil:
		refuse(agentv1.QueryError_QUERY_ERROR_DISABLED, "reading logs is turned off in the agent")
		return
	case q.GetPodLogs() != nil:
		run = s.options.Logs.Run
	case q.GetDrainPlan() != nil && s.options.Drains == nil:
		refuse(agentv1.QueryError_QUERY_ERROR_DISABLED, errNoDrains.Error())
		return
	case q.GetDrainPlan() != nil:
		run = s.options.Drains.Run
	case s.options.Queries != nil:
		run = s.options.Queries.Run
	default:
		refuse(agentv1.QueryError_QUERY_ERROR_UNSUPPORTED, "the agent has no address for metrics: set --prometheus-url or --clickhouse-config")
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.mu.Lock()
	busy := len(s.queries) >= agentlink.MaxQueries || s.queries[q.GetId()] != nil
	if !busy {
		s.queries[q.GetId()] = cancel
	}
	s.mu.Unlock()
	if busy {
		cancel()
		refuse(agentv1.QueryError_QUERY_ERROR_TOO_MANY, fmt.Sprintf("the agent runs at most %d queries at once", agentlink.MaxQueries))
		return
	}
	go func() {
		defer cancel()
		run(ctx, q, func(r *agentv1.QueryResult) error {
			if r.GetLast() {
				s.forget(q.GetId()) // before the server can send the next one
				result := "answered"
				if r.GetError() != agentv1.QueryError_QUERY_ERROR_UNSPECIFIED {
					result = "failed"
				}
				queries.WithLabelValues(result).Inc()
			}
			return s.sendResult(r)
		})
		s.forget(q.GetId())
	}()
}

func (s *session) forget(id uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.queries, id)
}

func (s *session) sendResult(r *agentv1.QueryResult) error {
	return s.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_QueryResult{QueryResult: r}})
}

func (s *session) answerCommand(id uint64, err error) {
	result := &agentv1.CommandResult{Id: id}
	if err != nil {
		result.Error, result.Refused = err.Error(), apply.Refused(err)
	}
	_ = s.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_CommandResult{CommandResult: result}})
}

var (
	errNoChanges = apply.Refuse("the agent doesn't change pods: set --apply-namespaces")
	errNoDrains  = apply.Refuse("the agent doesn't empty nodes: set --drain-nodes")
	errBusy      = errors.New("the agent has too much to do, try again later")
)

// change stores a change after those that came before.
func (s *session) change(id uint64, fn func(context.Context) error) {
	if s.options.Changes == nil {
		go s.answerCommand(id, errNoChanges)
		return
	}
	select {
	case s.changes <- func() { s.answerCommand(id, s.finish(fn)) }:
	default:
		go s.answerCommand(id, errBusy)
	}
}

// brake pauses or stops at once, also when many changes wait.
func (s *session) brake(m *agentv1.SetBrake) {
	if s.options.Changes == nil {
		go s.answerCommand(m.GetId(), errNoChanges)
		return
	}
	select {
	case s.brakes <- struct{}{}:
		go func() {
			defer func() { <-s.brakes }()
			s.answerCommand(m.GetId(), s.finish(func(ctx context.Context) error { return s.options.Changes.Brake(ctx, m) }))
		}()
	default:
		go s.answerCommand(m.GetId(), errBusy)
	}
}

// drain begins or stops a drain without waiting for changes.
func (s *session) drain(id uint64, fn func(context.Context) error) {
	if s.options.Drains == nil {
		go s.answerCommand(id, errNoDrains)
		return
	}
	select {
	case s.brakes <- struct{}{}:
		go func() {
			defer func() { <-s.brakes }()
			s.answerCommand(id, s.finish(fn))
		}()
	default:
		go s.answerCommand(id, errBusy)
	}
}

// drainReportEvery is how often a server that waits for a drain hears that the agent doesn't know it.
const drainReportEvery = 5 * time.Minute

// reportDrains sends what the server should know about drains now, when it changes, and from time to time.
func (s *session) reportDrains() error {
	if s.options.Drains == nil {
		return nil
	}
	for {
		if r := s.options.Drains.Report(); r != nil {
			if err := s.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_DrainReport{DrainReport: r}}); err != nil {
				return nil // The connection is over.
			}
		}
		select {
		case <-s.options.Drains.Changed():
		case <-time.After(drainReportEvery):
		case <-s.ctx.Done():
			return nil
		}
	}
}

// finish lets something end that has begun, also when the connection is lost.
func (s *session) finish(fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.ctx), changeTime)
	defer cancel()
	return fn(ctx)
}

func (s *session) makeChanges() error {
	for {
		select {
		case <-s.ctx.Done():
			return nil
		case fn := <-s.changes:
			fn()
		}
	}
}

func (s *session) writeResults() error {
	for {
		select {
		case <-s.ctx.Done():
			return nil
		case r := <-s.results:
			s.answerCommand(r.GetId(), s.options.Status.Write(s.ctx, r))
		}
	}
}

// keepIdentity asks for a new certificate in time, and connects again with it. It
// also stores the mark of the server's database, since only one goroutine can
// change the identity.
func (s *session) keepIdentity() error {
	var signer *x509.Certificate // the authority for new certificates
	check := time.NewTimer(0)
	defer check.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return nil
		case settings := <-s.settings:
			trusted, err := pki.ParseCertificates(settings.GetCertificateAuthorities())
			if err != nil {
				s.log.Error(err, "The certificate authorities that the server sent can't be used")
				continue
			}
			signer = trusted[0]
			if !sameCertificates(trusted, s.identity.authorities) {
				next := *s.identity
				next.authorities = trusted
				if err := s.options.Identity.save(s.ctx, &next); errors.Is(err, errIdentityChanged) {
					return err
				} else if err != nil {
					s.log.Error(err, "Could not store the certificate authorities, trying again later")
					time.AfterFunc(s.timing.renewAgain, func() { _ = offer(s.ctx, s.settings, settings) })
					continue
				}
				*s.identity = next
				s.log.Info("The server uses other certificate authorities")
			}
			check.Reset(0)
		case m := <-s.marks:
			next := *s.identity
			next.mark = m.GetMark()
			err := s.options.Identity.save(s.ctx, &next)
			if err == nil {
				*s.identity = next
			}
			s.answerCommand(m.GetId(), err)
			if errors.Is(err, errIdentityChanged) {
				return err
			}
		case answer := <-s.issued:
			if err := s.replaceCertificate(answer); errors.Is(err, errIdentityChanged) {
				return err
			} else if err != nil {
				s.log.Error(err, "Could not renew the certificate, trying again later", "expires", s.identity.certificate.NotAfter)
				continue
			}
			return errAgain
		case <-check.C:
			check.Reset(s.timing.renew)
			if signer == nil || !renewalDue(s.identity.certificate, signer, time.Now()) {
				continue
			}
			// Servers that disagree about the authority must not keep it busy.
			if early := s.timing.renewAgain - time.Since(s.renewed); early > 0 {
				check.Reset(early)
				continue
			}
			s.renewed = time.Now()
			if err := s.askForCertificate(); errors.Is(err, errIdentityChanged) {
				return err
			} else if err != nil {
				s.log.Error(err, "Could not ask for a new certificate, trying again later")
			}
		}
	}
}

func sameCertificates(a, b []*x509.Certificate) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].Equal(b[i]) {
			return false
		}
	}
	return true
}

// renewalDue is true after a third of the time, so that there are two thirds left
// for an agent that is away. It is also true when another authority signs now,
// because the old one is going to be removed.
func renewalDue(c, signer *x509.Certificate, now time.Time) bool {
	return now.After(c.NotBefore.Add(c.NotAfter.Sub(c.NotBefore)/3)) || c.CheckSignatureFrom(signer) != nil
}

func (s *session) askForCertificate() error {
	key, err := pki.NewKey()
	if err != nil {
		return err
	}
	next := *s.identity
	next.nextKey = key
	if err := s.options.Identity.save(s.ctx, &next); err != nil {
		return err
	}
	*s.identity = next
	request, err := pki.NewRequest(key)
	if err != nil {
		return err
	}
	return s.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_CertificateRequest{
		CertificateRequest: &agentv1.CertificateRequest{CertificateRequest: request},
	}})
}

func (s *session) replaceCertificate(answer *agentv1.CertificateIssued) error {
	if answer.GetError() != "" {
		return errors.New(answer.GetError())
	}
	certificate, err := x509.ParseCertificate(answer.GetCertificate())
	if err != nil {
		return err
	}
	next := *s.identity
	if next.nextKey == nil {
		return errors.New("the server sent a certificate that wasn't asked for")
	}
	if err := next.use(certificate); err != nil {
		return err
	}
	if err := s.options.Identity.save(s.ctx, &next); err != nil {
		return err
	}
	*s.identity = next
	certificateExpiry.Set(float64(certificate.NotAfter.Unix()))
	s.log.Info("Got a new certificate", "expires", certificate.NotAfter)
	return nil
}
