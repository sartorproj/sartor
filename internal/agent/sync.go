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
	"bytes"
	"context"
	"errors"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agentlink"
)

const (
	// batchSize is how much is put into one message, unless a single object is
	// larger.
	batchSize = agentlink.MaxMessage / 2
	// reportEvery is how often the counts of the collectors are sent.
	reportEvery = 5 * time.Minute
)

// syncState is what was sent. It outlives a connection: if the server has the
// same then, the agent only sends what changed.
type syncState struct {
	sent   map[agentlink.Key]sentObject
	digest agentlink.Digest
	// unread are the collectors that couldn't read their kind when all objects
	// were sent, or not any more. The server keeps what it had of these kinds.
	unread map[*collect.Collector]bool
	// complete is true when the server has confirmed the end of a snapshot. Until the
	// connection is over, end is the number of the message with that end.
	complete bool
	end      uint64
}

// confirm is called at the end of a connection with the number of the last message
// that the server has confirmed.
func (s *syncState) confirm(number uint64) {
	if s.end > 0 {
		s.complete, s.end = number >= s.end, 0
	}
}

type sentObject struct {
	hash   []byte
	stable [32]byte
	at     time.Time
}

func newSyncState() syncState {
	return syncState{sent: map[agentlink.Key]sentObject{}, unread: map[*collect.Collector]bool{}}
}

func (s *syncState) set(i *collect.Item) {
	s.remove(i.Key)
	s.sent[i.Key] = sentObject{hash: i.Object.GetHash(), stable: i.Stable, at: time.Now()}
	s.digest.Toggle(i.Key, i.Object.GetHash())
}

func (s *syncState) remove(k agentlink.Key) {
	if old, ok := s.sent[k]; ok {
		s.digest.Toggle(k, old.hash)
		delete(s.sent, k)
	}
}

// syncing sends the objects. Everything it sends goes out in its order, so that a
// heartbeat has the digest of what was sent before.
type syncing struct {
	*session
	ticker *time.Ticker // for heartbeats
	// started is false until the server has what the state says.
	started  bool
	reported *agentv1.Report
	at       time.Time
	// saidOff is true when the server knows that changes aren't recorded.
	saidOff bool
}

func (s *session) syncAll() error {
	y := &syncing{session: s, ticker: time.NewTicker(s.heartbeat)}
	defer y.ticker.Stop()
	all := !s.sync.complete || !bytes.Equal(s.serverDigest, s.sync.digest[:])
	for !y.settled() {
		if err := y.wait(min(time.Second, s.timing.sync)); errors.Is(err, errResync) {
			all = true
		} else if err != nil {
			return ignoreEnd(s.ctx, err)
		}
	}
	for {
		if err := y.send(all); err != nil {
			return ignoreEnd(s.ctx, err)
		}
		y.started = true
		sentObjects.Set(float64(len(s.sync.sent)))
		if err := y.sendNodes(); err != nil {
			return ignoreEnd(s.ctx, err)
		}
		if err := y.sendChanges(); err != nil {
			return ignoreEnd(s.ctx, err)
		}
		err := y.wait(s.timing.sync)
		if all = errors.Is(err, errResync); err != nil && !all {
			return ignoreEnd(s.ctx, err)
		}
	}
}

func ignoreEnd(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// settled reports whether every collector has tried to read its kind, and whether
// the agent has looked for a controller and for its permissions to read nodes.
func (y *syncing) settled() bool {
	if !y.controller.settled() || y.withNodes && len(y.options.Nodes.Kinds()) == 0 {
		return false
	}
	for _, c := range y.options.Collectors {
		if !c.Status().Settled {
			return false
		}
	}
	return true
}

var errResync = errors.New("the server wants all objects")

// wait returns errResync at once when the server asks for all objects.
func (y *syncing) wait(d time.Duration) error {
	after := time.NewTimer(d)
	defer after.Stop()
	for {
		select {
		case <-after.C:
			return nil
		case <-y.resync:
			return errResync
		case <-y.ticker.C:
			if err := y.beat(); err != nil {
				return err
			}
		case <-y.ctx.Done():
			return y.ctx.Err()
		}
	}
}

func (y *syncing) beat() error {
	digest := y.serverDigest
	if y.started {
		digest = bytes.Clone(y.sync.digest[:])
	}
	return y.session.send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Heartbeat{Heartbeat: &agentv1.Heartbeat{Digest: digest}}})
}

// number sends a message that the server confirms. It waits while there are too
// many without a confirmation.
func (y *syncing) number(m *agentv1.ConnectRequest) error {
	for {
		select {
		case y.unacknowledged <- struct{}{}:
			m.Number = y.sent.Add(1)
			return y.session.send(m)
		case <-y.ticker.C:
			if err := y.beat(); err != nil {
				return err
			}
		case <-y.ctx.Done():
			return y.ctx.Err()
		}
	}
}

// send sends what changed, or everything.
func (y *syncing) send(all bool) error {
	report, unread := y.report()
	for c := range y.sync.unread {
		// Only a new snapshot tells the server which of the objects it kept are gone.
		all = all || !unread[c]
	}
	if y.reportDue(report) {
		if err := y.number(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Report{Report: report}}); err != nil {
			return err
		}
		y.reported, y.at = report, time.Now()
	}
	if !all {
		return y.changes()
	}
	snapshots.Inc()
	y.sync, y.started = newSyncState(), false
	y.sync.unread = unread
	if err := y.number(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_SnapshotBegin{SnapshotBegin: &agentv1.SnapshotBegin{}}}); err != nil {
		return err
	}
	if err := y.changes(); err != nil {
		return err
	}
	if err := y.number(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_SnapshotEnd{SnapshotEnd: &agentv1.SnapshotEnd{}}}); err != nil {
		return err
	}
	y.sync.end = y.sent.Load()
	return nil
}

func (y *syncing) report() (report *agentv1.Report, unread map[*collect.Collector]bool) {
	report, unread = &agentv1.Report{Controller: y.controller.state()}, map[*collect.Collector]bool{}
	for _, c := range y.options.Collectors {
		s := c.Status()
		if s.State == agentv1.CollectorState_COLLECTOR_STATE_FAILED {
			unread[c] = true
		}
		report.Collectors = append(report.Collectors, &agentv1.Collector{
			Capability: c.Capability, Group: c.Group, Kind: c.Kind, Version: s.Version, State: s.State, Message: s.Message,
			Count: int64(s.Count), Omitted: int64(s.Omitted),
		})
	}
	report.Collectors = append(report.Collectors, y.nodeCollectors()...)
	report.Collectors = append(report.Collectors, y.changeCollectors()...)
	return report, unread
}

// reportDue is true when a state changed, and from time to time for the counts.
func (y *syncing) reportDue(r *agentv1.Report) bool {
	if y.reported == nil || time.Since(y.at) >= reportEvery {
		return !proto.Equal(r, y.reported)
	}
	if !proto.Equal(r.GetController(), y.reported.GetController()) || len(r.GetCollectors()) != len(y.reported.GetCollectors()) {
		return true
	}
	for i, c := range r.GetCollectors() {
		old := y.reported.GetCollectors()[i]
		if c.GetState() != old.GetState() || c.GetVersion() != old.GetVersion() || c.GetOmitted() != old.GetOmitted() {
			return true
		}
	}
	return false
}

// changes sends the objects that are different from what was sent.
func (y *syncing) changes() error {
	var changed []*collect.Item
	there := map[agentlink.Key]bool{}
	for _, c := range y.options.Collectors {
		c.Items(func(i *collect.Item) {
			there[i.Key] = true
			old, ok := y.sync.sent[i.Key]
			if ok && (bytes.Equal(old.hash, i.Object.GetHash()) ||
				old.stable == i.Stable && time.Since(old.at) < y.timing.volatile) {
				return
			}
			changed = append(changed, i)
		})
	}
	batch, size := &agentv1.Objects{}, 0
	var items []*collect.Item
	flush := func() error {
		if len(batch.GetChanged())+len(batch.GetRemoved()) == 0 {
			return nil
		}
		if err := y.number(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Objects{Objects: batch}}); err != nil {
			return err
		}
		for _, i := range items {
			y.sync.set(i)
		}
		for _, k := range batch.GetRemoved() {
			y.sync.remove(agentlink.KeyOf(k))
		}
		sentBytes.Add(float64(size))
		batch, items, size = &agentv1.Objects{}, nil, 0
		return nil
	}
	add := func(n int) error {
		if size > 0 && size+n > batchSize {
			if err := flush(); err != nil {
				return err
			}
		}
		size += n
		return nil
	}
	for k := range y.sync.sent {
		if there[k] {
			continue
		}
		p := k.Proto()
		if err := add(proto.Size(p) + 8); err != nil {
			return err
		}
		batch.Removed = append(batch.Removed, p)
	}
	for _, i := range changed {
		if err := add(i.Size + 8); err != nil {
			return err
		}
		batch.Changed, items = append(batch.Changed, i.Object), append(items, i)
	}
	return flush()
}
