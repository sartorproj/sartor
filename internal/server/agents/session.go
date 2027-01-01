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

package agents

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/clusterchanges"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/nodes"
	"github.com/sartorproj/sartor/internal/podvalues"
)

const (
	// maxCollectors is far more than an agent has.
	maxCollectors = 1000
	// flushTime is how long the last message of a session has to leave.
	flushTime = 2 * time.Second
	closeTime = 5 * time.Second
	// maxOptional is how many messages can wait for the database that the agent
	// repeats anyway.
	maxOptional = 4
)

type stream = grpc.BidiStreamingServer[agentv1.ConnectRequest, agentv1.ConnectResponse]

// received is a message, and when it came. It can wait for the database for a long time.
type received struct {
	*agentv1.ConnectRequest
	at time.Time
}

// session is the connection of an agent.
type session struct {
	hub          *Hub
	stored       clusters.Session
	capabilities []string
	log          logr.Logger

	ctx    context.Context
	cancel context.CancelFunc
	// over is closed when last is set, the message that ends the session.
	over     chan struct{}
	overOnce sync.Once
	last     *agentv1.ConnectResponse

	out chan *agentv1.ConnectResponse
	// toStore are messages in their order. There is room for as many as an agent
	// can send without an Ack, and for those that need none.
	toStore chan received
	// drainReport is the last one, and drained is readable until it is stored.
	drainReport atomic.Pointer[agentv1.DrainReport]
	drained     chan struct{}
	// optional is how many of toStore need no Ack.
	optional atomic.Int32
	// heard is when the last message came, in Unix nanoseconds.
	heard atomic.Int64

	calls calls
	state storedState
	// recorder is for an agent that can record changes, and nil for others.
	recorder *agentv1.RecorderSettings

	// mark is what the agent keeps. marking has room for the one that changes it.
	mark    string
	marking chan struct{}
}

func reconnect(spread time.Duration) *agentv1.ConnectResponse {
	return &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Reconnect{Reconnect: &agentv1.Reconnect{Spread: durationpb.New(spread)}}}
}

// Connect implements the service. It returns when the session is over.
func (h *Hub) Connect(s stream) error {
	certificate, err := certificateOf(s.Context())
	if err != nil {
		return err
	}
	address, transport := peerOf(s.Context())
	log := h.options.Log.WithValues("address", address, "transport", transport)

	incoming := make(chan *agentv1.ConnectRequest)
	go receive(s, incoming)
	hello, err := firstMessage(s.Context(), incoming, h.timing.hello)
	if err != nil {
		return err
	}
	agent := hello.GetAgent()
	start := clusters.SessionStart{
		Certificate: certificate, ClusterUID: clean(agent.GetClusterUid()), Address: address, Transport: transport,
		Instance: clean(agent.GetInstance()), Version: clean(agent.GetVersion()), KubernetesVersion: clean(agent.GetKubernetesVersion()),
		Capabilities: cleanAll(agent.GetCapabilities()), Server: h.options.Name, ServerVersion: h.options.Version,
		Mark: clean(hello.GetMark()), ForecastAddress: clean(agent.GetForecastAddress()),
	}
	log = log.WithValues("cluster", certificate.Subject.CommonName, "agentVersion", start.Version)
	if start.ApplyLimits, err = podvalues.LimitsOf(hello.GetApplyLimits()); err != nil {
		log.Info("The agent can refuse approved changes, because its limits for them can't be read", "error", err.Error())
	}
	session, answer := h.open(s.Context(), start, log)
	if answer != nil {
		return s.Send(answer)
	}
	log.Info("Agent connected")
	session.run(s, incoming)
	log.Info("Agent disconnected", "reason", session.reason())
	return nil
}

func certificateOf(ctx context.Context) (*x509.Certificate, error) {
	if p, ok := peer.FromContext(ctx); ok {
		if info, ok := p.AuthInfo.(credentials.TLSInfo); ok && len(info.State.VerifiedChains) > 0 {
			return info.State.PeerCertificates[0], nil
		}
	}
	return nil, status.Error(codes.Unauthenticated, "the agent has no certificate: register it first")
}

// receive passes on messages until the stream ends, which it does when Connect
// returns.
func receive(s stream, incoming chan<- *agentv1.ConnectRequest) {
	defer close(incoming)
	for {
		m, err := s.Recv()
		if err != nil {
			return
		}
		select {
		case incoming <- m:
		case <-s.Context().Done():
			return
		}
	}
}

func firstMessage(ctx context.Context, incoming <-chan *agentv1.ConnectRequest, wait time.Duration) (*agentv1.Hello, error) {
	select {
	case m := <-incoming:
		if m.GetHello() == nil {
			return nil, status.Error(codes.InvalidArgument, "the first message must be Hello")
		}
		return m.GetHello(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(wait):
		return nil, status.Error(codes.DeadlineExceeded, "the agent sent no Hello")
	}
}

// open starts a session, or returns the answer for an agent that can't have one.
func (h *Hub) open(ctx context.Context, start clusters.SessionStart, log logr.Logger) (*session, *agentv1.ConnectResponse) {
	h.mu.Lock()
	stopping := h.stopping
	h.mu.Unlock()
	if stopping {
		return nil, reconnect(h.timing.reconnect)
	}
	refuse := func(err error) (*session, *agentv1.ConnectResponse) {
		refusal := h.refusalOf(err, log, "Could not open a session for an agent")
		log.Info("Agent was refused", "reason", refusal.GetReason(), "message", refusal.GetMessage())
		return nil, &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Refused{Refused: refusal}}
	}
	stored, err := h.options.Store.Open(ctx, start)
	if err != nil {
		return refuse(err)
	}
	hashes, err := h.options.Store.Hashes(ctx, stored)
	if err != nil {
		h.close(stored, log)
		return refuse(err)
	}
	var recorder *agentv1.RecorderSettings
	if slices.Contains(start.Capabilities, agentlink.CapabilityChanges) {
		recorder = &agentv1.RecorderSettings{}
		var known *time.Time
		err := h.options.Store.InSession(ctx, stored, func(tx pgx.Tx, cluster int64) (err error) {
			known, err = clusterchanges.KnownUntil(ctx, tx, cluster)
			return err
		})
		if err != nil {
			h.close(stored, log)
			return refuse(err)
		}
		if known != nil {
			recorder.KnownUntil = timestamppb.New(*known)
		}
	}
	s := &session{
		recorder: recorder,
		hub:      h, stored: stored, capabilities: start.Capabilities, log: log, over: make(chan struct{}),
		out: make(chan *agentv1.ConnectResponse, 16), toStore: make(chan received, agentlink.MaxUnacknowledged+maxOptional), drained: make(chan struct{}, 1),
		state: newStoredState(hashes), mark: start.Mark, marking: make(chan struct{}, 1),
	}
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.calls.init()
	s.heard.Store(time.Now().UnixNano())

	h.mu.Lock()
	defer h.mu.Unlock()
	switch other := h.sessions[stored.Cluster]; {
	case h.stopping:
		s.end(reconnect(h.timing.reconnect))
		return s, nil
	case other != nil && other.stored.Number > stored.Number:
		s.end(superseded())
		return s, nil
	case other != nil:
		other.end(superseded())
	}
	h.sessions[stored.Cluster] = s
	return s, nil
}

func (h *Hub) close(stored clusters.Session, log logr.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), closeTime)
	defer cancel()
	if err := h.options.Store.Close(ctx, stored); err != nil {
		log.Error(err, "Could not record that an agent has disconnected")
	}
}

// end ends the session. The agent gets last, unless it is nil or the session was
// over already.
func (s *session) end(last *agentv1.ConnectResponse) {
	s.overOnce.Do(func() {
		s.last = last
		close(s.over)
	})
}

func (s *session) reason() string {
	switch {
	case s.last.GetRefused() != nil:
		return s.last.GetRefused().GetMessage()
	case s.last.GetReconnect() != nil:
		return "the server is stopping"
	default:
		return "the connection was closed"
	}
}

// run serves the session until it is over.
func (s *session) run(stream stream, incoming <-chan *agentv1.ConnectRequest) {
	defer func() {
		s.cancel()
		s.calls.fail(ErrNotConnected)
		s.hub.mu.Lock()
		if s.hub.sessions[s.stored.Cluster] == s {
			delete(s.hub.sessions, s.stored.Cluster)
		}
		s.hub.mu.Unlock()
		s.hub.close(s.stored, s.log)
	}()
	s.out <- &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Welcome{Welcome: &agentv1.Welcome{
		Cluster: s.stored.Cluster, ServerVersion: s.hub.options.Version, Capabilities: capabilities,
		Digest: s.state.digest[:], HeartbeatInterval: durationpb.New(s.hub.timing.heartbeat),
	}}}
	s.out <- &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Settings{Settings: &agentv1.Settings{
		CertificateAuthorities: s.hub.options.Authority.Trusted(),
	}}}
	if s.recorder != nil {
		s.out <- &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_RecorderSettings{RecorderSettings: s.recorder}}
	}
	sent := make(chan struct{})
	var wg sync.WaitGroup
	start := func(fn func()) {
		wg.Go(func() { s.hub.guard(fn, func() { s.end(nil) }) })
	}
	go s.hub.guard(func() { defer close(sent); s.sendAll(stream) }, func() { s.end(nil) })
	start(func() { s.receiveAll(incoming) })
	start(s.storeAll)
	start(s.watch)

	<-s.over
	// An agent that doesn't read keeps sendAll waiting until the stream ends, which
	// is after this function has returned.
	select {
	case <-sent:
	case <-time.After(flushTime):
	case <-s.ctx.Done():
	}
	s.cancel()
	wg.Wait()
}

// watch ends a session whose agent is silent.
func (s *session) watch() {
	silence := agentlink.SilentIntervals * s.hub.timing.heartbeat
	for {
		left := silence - time.Since(time.Unix(0, s.heard.Load()))
		if left <= 0 {
			s.log.Info("Agent is silent, closing its connection")
			s.end(nil)
			return
		}
		select {
		case <-time.After(left):
		case <-s.over:
			return
		case <-s.ctx.Done():
			s.end(nil)
			return
		}
	}
}

// sendAll sends what is in out, and last at the end.
func (s *session) sendAll(stream stream) {
	for {
		select {
		case m := <-s.out:
			if err := stream.Send(m); err != nil {
				s.end(nil)
				return
			}
		case <-s.over:
			if s.last != nil {
				_ = stream.Send(s.last)
			}
			return
		}
	}
}

// send queues a message. It fails when the session is over.
func (s *session) send(ctx context.Context, m *agentv1.ConnectResponse) error {
	select {
	case s.out <- m:
		return nil
	case <-s.over:
		return ErrNotConnected
	case <-ctx.Done():
		return ctx.Err()
	}
}

// receiveAll handles what comes from the agent. It never waits for the database,
// so that heartbeats and answers to queries get through while that is away.
func (s *session) receiveAll(incoming <-chan *agentv1.ConnectRequest) {
	for {
		var m *agentv1.ConnectRequest
		select {
		// incoming is only closed for sure after Connect has returned.
		case <-s.ctx.Done():
			return
		case m = <-incoming:
		}
		if m == nil {
			s.end(nil)
			return
		}
		s.heard.Store(time.Now().UnixNano())
		switch v := m.GetMessage().(type) {
		case *agentv1.ConnectRequest_Heartbeat:
			if s.send(s.ctx, &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_HeartbeatReply{HeartbeatReply: &agentv1.HeartbeatReply{Time: timestamppb.Now()}}}) != nil {
				return
			}
			s.storeOptional(m) // There are others after this one.
		case *agentv1.ConnectRequest_QueryResult:
			s.calls.part(v.QueryResult)
		case *agentv1.ConnectRequest_CommandResult:
			s.calls.result(v.CommandResult)
		case *agentv1.ConnectRequest_Hello:
			s.end(invalid("Hello was sent twice"))
			return
		case *agentv1.ConnectRequest_CertificateRequest:
			s.storeOptional(m) // The agent asks again when it gets no answer.
		case *agentv1.ConnectRequest_DrainReport:
			s.drainReport.Store(v.DrainReport) // Only the last one counts.
			select {
			case s.drained <- struct{}{}:
			default:
			}
		case *agentv1.ConnectRequest_Report, *agentv1.ConnectRequest_SnapshotBegin, *agentv1.ConnectRequest_Objects,
			*agentv1.ConnectRequest_SnapshotEnd, *agentv1.ConnectRequest_NodeSnapshot, *agentv1.ConnectRequest_ChangeBatch:
			select {
			case s.toStore <- received{m, time.Now()}:
			default:
				s.end(invalid("the agent sent more than %d messages without waiting", agentlink.MaxUnacknowledged))
				return
			}
		}
	}
}

// storeOptional leaves a message out if several like it are waiting. While the
// database is away, they would take the room of those that can't be left out.
func (s *session) storeOptional(m *agentv1.ConnectRequest) {
	if s.optional.Load() >= maxOptional {
		return
	}
	s.optional.Add(1)
	select {
	case s.toStore <- received{m, time.Now()}:
	default:
		s.optional.Add(-1)
	}
}

// storedState is what the server has of a cluster. Only storeAll uses it.
type storedState struct {
	hashes map[agentlink.Key][]byte
	digest agentlink.Digest
	// kept are objects that the agent can't read at the moment. They are not in
	// the digest.
	kept map[agentlink.Key]bool
	// seen are the objects of the snapshot that is being sent, or nil.
	seen map[agentlink.Key]bool
	// nodes is what has arrived of a snapshot of nodes and pods.
	nodes nodes.Assembler
	// failed are the kinds the agent can't read at the moment.
	failed      map[agentlink.Key]bool
	resyncAfter time.Time
	renewAfter  time.Time
}

func newStoredState(hashes map[agentlink.Key][]byte) storedState {
	s := storedState{hashes: hashes, kept: map[agentlink.Key]bool{}, failed: map[agentlink.Key]bool{}}
	for k, hash := range hashes {
		s.digest.Toggle(k, hash)
	}
	return s
}

// applied is what the agent wrote down about the changes it made. It doesn't read that when it
// isn't allowed to make any more, but new pods still get the values.
var applied = agentlink.Key{Group: autoscalingv1alpha1.GroupVersion.Group, Kind: "AppliedResources"}

func kindOf(k agentlink.Key) agentlink.Key { return agentlink.Key{Group: k.Group, Kind: k.Kind} }

func (s *storedState) set(k agentlink.Key, hash []byte) {
	s.remove(k)
	s.hashes[k] = hash
	s.digest.Toggle(k, hash)
}

func (s *storedState) remove(k agentlink.Key) {
	if hash, ok := s.hashes[k]; ok && !s.kept[k] {
		s.digest.Toggle(k, hash)
	}
	delete(s.hashes, k)
	delete(s.kept, k)
}

// storeAll handles the messages that need the database, one after the other.
func (s *session) storeAll() {
	for {
		select {
		case <-s.over:
			return
		case <-s.ctx.Done():
			return
		case <-s.drained:
			if last, done := s.storeDrains(); done {
				s.end(last)
				return
			}
		case m := <-s.toStore:
			switch m.GetMessage().(type) {
			case *agentv1.ConnectRequest_Heartbeat, *agentv1.ConnectRequest_CertificateRequest:
				s.optional.Add(-1)
			}
			if last, done := s.store(m.ConnectRequest, m.at); done {
				s.end(last)
				return
			}
			if m.GetNumber() == 0 {
				continue
			}
			if s.send(s.ctx, &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Ack{Ack: &agentv1.Ack{Number: m.GetNumber()}}}) != nil {
				return
			}
		}
	}
}

// store handles one message. done ends the session, with last as its last message.
func (s *session) store(m *agentv1.ConnectRequest, at time.Time) (last *agentv1.ConnectResponse, done bool) {
	switch v := m.GetMessage().(type) {
	case *agentv1.ConnectRequest_Heartbeat:
		return nil, s.compare(v.Heartbeat.GetDigest()) != nil
	case *agentv1.ConnectRequest_CertificateRequest:
		return s.renew(v.CertificateRequest.GetCertificateRequest())
	case *agentv1.ConnectRequest_Report:
		return s.report(v.Report)
	case *agentv1.ConnectRequest_SnapshotBegin:
		s.state.seen = map[agentlink.Key]bool{}
		return nil, false
	case *agentv1.ConnectRequest_Objects:
		return s.objects(v.Objects)
	case *agentv1.ConnectRequest_SnapshotEnd:
		return s.snapshotEnd()
	case *agentv1.ConnectRequest_NodeSnapshot:
		return s.nodeSnapshot(v.NodeSnapshot)
	case *agentv1.ConnectRequest_ChangeBatch:
		return s.changes(v.ChangeBatch, at)
	}
	return nil, false
}

// compare asks for a snapshot if the agent has sent other objects than the
// server has.
func (s *session) compare(digest []byte) error {
	if s.state.seen != nil || string(digest) == string(s.state.digest[:]) || time.Now().Before(s.state.resyncAfter) {
		return nil
	}
	s.state.resyncAfter = time.Now().Add(s.hub.timing.resync)
	s.log.Info("The agent has other objects than the server, asking for all of them")
	return s.send(s.ctx, &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_ResyncRequest{
		ResyncRequest: &agentv1.ResyncRequest{Reason: "the server has other objects"},
	}})
}

func (s *session) report(r *agentv1.Report) (last *agentv1.ConnectResponse, done bool) {
	if len(r.GetCollectors()) > maxCollectors {
		return invalid("the agent reported more than %d collectors", maxCollectors), true
	}
	states := map[agentv1.CollectorState]string{
		agentv1.CollectorState_COLLECTOR_STATE_ACTIVE:        clusters.CollectorActive,
		agentv1.CollectorState_COLLECTOR_STATE_NOT_INSTALLED: clusters.CollectorNotInstalled,
		agentv1.CollectorState_COLLECTOR_STATE_FORBIDDEN:     clusters.CollectorForbidden,
		agentv1.CollectorState_COLLECTOR_STATE_FAILED:        clusters.CollectorFailed,
	}
	collectors := make([]clusters.Collector, 0, len(r.GetCollectors()))
	clear(s.state.failed)
	s.state.failed[applied] = true
	for _, c := range r.GetCollectors() {
		state, ok := states[c.GetState()]
		if !ok {
			state = clusters.CollectorFailed
		}
		kind := agentlink.Key{Group: c.GetGroup(), Kind: c.GetKind()}
		switch {
		case state == clusters.CollectorFailed:
			s.state.failed[kind] = true
		case kind == applied && state != clusters.CollectorForbidden:
			delete(s.state.failed, kind)
		}
		collectors = append(collectors, clusters.Collector{
			Capability: clean(c.GetCapability()), Group: clean(c.GetGroup()), Kind: clean(c.GetKind()), Version: clean(c.GetVersion()),
			State: state, Message: clean(c.GetMessage()), Count: c.GetCount(), Omitted: c.GetOmitted(),
		})
	}
	report := clusters.Report{
		Collectors: collectors, Controller: clean(r.GetController().GetNamespace()), ControllerUnknown: clean(r.GetController().GetUnknown()),
	}
	return s.write(func(ctx context.Context) error { return s.hub.options.Store.SetReport(ctx, s.stored, report) })
}

func (s *session) objects(m *agentv1.Objects) (last *agentv1.ConnectResponse, done bool) {
	changed := map[agentlink.Key]clusters.Object{}
	for _, o := range m.GetChanged() {
		k := agentlink.KeyOf(o.GetKey())
		if k.Kind == "" || k.Name == "" || len(o.GetHash()) != sha256.Size || !json.Valid(o.GetContent()) {
			return invalid("an object of the kind %q has no name, no hash or no valid content", clean(k.Kind)), true
		}
		if s.state.seen != nil {
			s.state.seen[k] = true
		}
		if string(s.state.hashes[k]) == string(o.GetHash()) {
			s.state.set(k, o.GetHash()) // It may have been kept.
			delete(changed, k)
			continue
		}
		changed[k] = clusters.Object{Key: k, Version: o.GetVersion(), Hash: o.GetHash(), Content: o.GetContent(), Memory: clusters.MemoryOf(o.GetMemory())}
	}
	var removed []agentlink.Key
	for _, p := range m.GetRemoved() {
		k := agentlink.KeyOf(p)
		delete(changed, k)
		delete(s.state.seen, k)
		removed = append(removed, k)
	}
	return s.apply(changed, removed, false)
}

func (s *session) snapshotEnd() (last *agentv1.ConnectResponse, done bool) {
	if s.state.seen == nil {
		return invalid("the end of a snapshot that has not begun"), true
	}
	var removed []agentlink.Key
	for k, hash := range s.state.hashes {
		switch {
		case s.state.seen[k]:
		case s.state.failed[kindOf(k)]:
			if !s.state.kept[k] {
				s.state.kept[k] = true
				s.state.digest.Toggle(k, hash)
			}
		default:
			removed = append(removed, k)
		}
	}
	s.state.seen = nil
	return s.apply(nil, removed, true)
}

// nodeSnapshot stores a snapshot of nodes and pods with its last part. One that
// can't be used is left out, because the agent would only send it again, and that
// must not keep it from sending the rest.
func (s *session) nodeSnapshot(part *agentv1.NodeSnapshot) (last *agentv1.ConnectResponse, done bool) {
	snapshot, err := s.state.nodes.Add(part)
	if err != nil {
		s.log.Error(err, "The agent sent nodes and pods that can't be used, keeping the last ones")
	}
	if snapshot == nil {
		return nil, false
	}
	return s.write(func(ctx context.Context) error { return s.hub.options.Store.SetNodes(ctx, s.stored, snapshot) })
}

// storeDrains stores what the agent said last about the nodes that it empties.
func (s *session) storeDrains() (last *agentv1.ConnectResponse, done bool) {
	store := s.hub.options.Drains
	if store == nil {
		return nil, false
	}
	return s.write(func(ctx context.Context) error {
		err := s.hub.options.Store.InSession(ctx, s.stored, func(tx pgx.Tx, cluster int64) error {
			return store.Report(ctx, tx, cluster, s.drainReport.Load())
		})
		if database.Refused(err) {
			s.log.Error(err, "The database can't keep what the agent said about its drains")
			return nil
		}
		return err
	})
}

// changes stores what an agent recorded.
func (s *session) changes(m *agentv1.ChangeBatch, at time.Time) (last *agentv1.ConnectResponse, done bool) {
	batch := clusterchanges.BatchOf(m, at)
	save := func(ctx context.Context, b *clusterchanges.Batch) error {
		return s.hub.options.Store.InSession(ctx, s.stored, func(tx pgx.Tx, cluster int64) error { return b.Save(ctx, tx, cluster) })
	}
	return s.write(func(ctx context.Context) error {
		err := save(ctx, &batch)
		if !database.Refused(err) {
			return err
		}
		// The database can't keep something of it, so only that is left out.
		var refused []clusterchanges.Change
		for i := range batch.Changes {
			one := batch
			one.Changes = batch.Changes[i : i+1]
			switch err := save(ctx, &one); {
			case database.Refused(err):
				refused = append(refused, one.Changes...)
			case err != nil:
				return err
			}
		}
		s.log.Error(errors.New("the database can't keep their content"), "Changes were left out", "count", len(refused))
		one := batch
		one.Changes, one.Refused = nil, refused
		return save(ctx, &one)
	})
}

// apply changes the objects in the database and then in the state.
func (s *session) apply(changed map[agentlink.Key]clusters.Object, removed []agentlink.Key, complete bool) (last *agentv1.ConnectResponse, done bool) {
	objects := make([]clusters.Object, 0, len(changed))
	for _, o := range changed {
		objects = append(objects, o)
	}
	if len(objects) > 0 || len(removed) > 0 || complete {
		last, done := s.write(func(ctx context.Context) error {
			err := s.hub.options.Store.Apply(ctx, s.stored, objects, removed, complete)
			if !database.Refused(err) {
				return err
			}
			return s.applyEach(ctx, objects, removed, complete)
		})
		if done {
			return last, true
		}
	}
	for _, o := range objects {
		s.state.set(o.Key, o.Hash)
	}
	for _, k := range removed {
		s.state.remove(k)
	}
	return nil, false
}

// applyEach stores all objects that PostgreSQL accepts, so that a single one with
// something it can't keep doesn't hold up the others.
func (s *session) applyEach(ctx context.Context, objects []clusters.Object, removed []agentlink.Key, complete bool) error {
	store := s.hub.options.Store
	if err := store.Apply(ctx, s.stored, nil, removed, complete); err != nil {
		return err
	}
	for i := range objects {
		err := store.Apply(ctx, s.stored, objects[i:i+1], nil, false)
		switch {
		case database.Refused(err):
			// The error can quote the content.
			s.log.Error(errors.New("the database can't keep its content"), "Object was left out", "object", clean(objects[i].String()))
			if err := store.Apply(ctx, s.stored, nil, []agentlink.Key{objects[i].Key}, false); err != nil {
				return err // What was there before is out of date.
			}
		case err != nil:
			return err
		}
	}
	return nil
}

// write repeats fn while the database is away.
func (s *session) write(fn func(context.Context) error) (last *agentv1.ConnectResponse, done bool) {
	failing := false
	for wait := s.hub.timing.retry / 15; ; wait = min(2*wait, s.hub.timing.retry) {
		err := fn(s.ctx)
		switch {
		case err == nil:
			return nil, false
		case s.ctx.Err() != nil:
			return nil, true
		case errors.Is(err, clusters.ErrSuperseded):
			return superseded(), true
		case errors.Is(err, clusters.ErrRevoked):
			return revoked(), true
		case !errors.Is(err, database.ErrUnavailable):
			s.log.Error(err, "Could not store what an agent sent")
			return refused(agentv1.RefusalReason_REFUSAL_REASON_UNAVAILABLE, "the server could not store what the agent sent"), true
		case !failing:
			s.log.Error(err, "Could not store what an agent sent, trying again")
			failing = true
		}
		select {
		case <-time.After(wait):
		case <-s.over:
			return nil, true
		case <-s.ctx.Done():
			return nil, true
		}
	}
}

// renew signs a new certificate for the agent.
func (s *session) renew(request []byte) (last *agentv1.ConnectResponse, done bool) {
	answer := &agentv1.CertificateIssued{}
	if time.Now().Before(s.state.renewAfter) {
		answer.Error = "too many certificate requests"
	} else {
		s.state.renewAfter = time.Now().Add(s.hub.timing.renewal)
		certificate, err := s.hub.options.Store.Renew(s.ctx, s.stored, request, s.hub.options.Authority)
		switch {
		case err == nil:
			answer.Certificate = certificate.Raw
			s.log.Info("Agent got a new certificate", "certificateExpires", certificate.NotAfter)
		case errors.Is(err, clusters.ErrSuperseded):
			return superseded(), true
		case errors.Is(err, clusters.ErrRevoked):
			return revoked(), true
		default:
			answer.Error = s.hub.refusalOf(err, s.log, "Could not renew the certificate of an agent").GetMessage()
		}
	}
	err := s.send(s.ctx, &agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_CertificateIssued{CertificateIssued: answer}})
	return nil, err != nil
}

func cleanAll(list []string) []string {
	out := make([]string, 0, min(len(list), maxCollectors))
	for _, s := range list[:min(len(list), maxCollectors)] {
		out = append(out, clean(s))
	}
	return out
}
