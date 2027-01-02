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
package alerts

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/sartorproj/sartor/internal/integration"
)

const (
	// atOnce is how many deliveries of one receiver can be in memory, for those who have
	// proven themselves and for all others separately, so that nobody can keep the right
	// sender out. atOncePerAddress is how many of the others can be from one address, and
	// atOnceRefused how many if that was refused too often. It is never 0, because the
	// right sender can be behind the same proxy.
	atOnce           = 32
	atOncePerAddress = 8
	atOnceRefused    = 1

	refusalsPerSecond = 0.5
	refusalsAtOnce    = 30
	maxAddresses      = 10000

	// deliveriesPerSecond is for the right sender.
	deliveriesPerSecond = 50
	deliveriesAtOnce    = 200

	// logRefusals is how often the log says that senders are refused.
	logRefusals = time.Minute
)

// door lets deliveries of one receiver in.
type door struct {
	receiver integration.Receiver
	proven   chan struct{}
	accepted *rate.Limiter
	// storing has room for one: more would wait for each other in the database, with a
	// connection each that others need.
	storing chan struct{}

	mu        sync.Mutex
	unproven  int
	refused   int
	logged    time.Time
	cut       time.Time // when the log last said that alerts are left out
	addresses map[netip.Prefix]*address

	unreadable time.Time // when the log last said that incidents are left out of a list
}

// address is somebody who didn't prove anything yet.
type address struct {
	inside   int
	refusals *rate.Limiter
}

func newDoor(r integration.Receiver) *door {
	return &door{
		receiver: r, proven: make(chan struct{}, atOnce), storing: make(chan struct{}, 1),
		accepted: rate.NewLimiter(deliveriesPerSecond, deliveriesAtOnce), addresses: map[netip.Prefix]*address{},
	}
}

// Visit is a request whose body may be read now.
type Visit struct {
	alerts  *Alerts
	id      string
	door    *door
	address netip.Prefix
	end     func()
}

// Begin decides whether the body of a request is worth reading. remote is the address of
// the connection. End has to be called on the Visit.
func (a *Alerts) Begin(receiver, remote string, h http.Header) (*Visit, error) {
	d := a.doors[receiver]
	if d == nil || !integration.Receives(d.receiver) {
		return nil, ErrUnknownReceiver
	}
	v := &Visit{alerts: a, id: receiver, door: d, address: prefixOf(remote)}
	if early, ok := d.receiver.(Early); ok {
		if err := early.VerifyHeaders(h); err != nil {
			a.refuse(receiver, d, v.address)
			return nil, ErrRefused
		}
		select {
		case d.proven <- struct{}{}:
			v.end = func() { <-d.proven }
			return v, nil
		default:
			return nil, ErrBusy
		}
	}
	from := d.enter(v.address)
	if from == nil {
		return nil, ErrBusy
	}
	v.end = func() { d.leave(from) }
	return v, nil
}

// End makes room for others.
func (v *Visit) End() { v.end() }

// Deliver checks who sent the body, and stores what is in it.
func (v *Visit) Deliver(ctx context.Context, h http.Header, body []byte) error {
	receiver := v.door.receiver
	if err := receiver.Verify(h, body, time.Now()); err != nil {
		v.alerts.refuse(v.id, v.door, v.address)
		return ErrRefused
	}
	if !v.door.accepted.Allow() {
		return ErrBusy
	}
	delivery, err := receiver.Parse(h, body)
	if err != nil {
		v.alerts.Log.Info("A delivery can't be read", "receiver", v.id, "bytes", len(body), "problem", err.Error())
		return ErrUnreadable
	}
	v.alerts.leftOut(v.id, v.door, delivery.LeftOut)
	select {
	case v.door.storing <- struct{}{}:
		defer func() { <-v.door.storing }()
	case <-ctx.Done():
		return ErrBusy
	}
	if err := v.alerts.store(ctx, v.id, delivery); err != nil {
		return err
	}
	v.alerts.asking[v.id].later(withoutOwn(delivery.Signals))
	return nil
}

// leftOut says from time to time that the service doesn't send everything. What it leaves
// out can be an end, and then an alert is only lost much later.
func (a *Alerts) leftOut(receiver string, d *door, n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n <= 0 || time.Since(d.cut) < logRefusals {
		return
	}
	d.cut = time.Now()
	a.Log.Info("A delivery doesn't have all alerts of its group, so that ends can be missing: make groups smaller, or max_alerts larger", "receiver", receiver, "leftOut", n)
}

// at returns what is known about an address. d.mu is held.
func (d *door) at(p netip.Prefix) *address {
	if a := d.addresses[p]; a != nil {
		return a
	}
	if len(d.addresses) >= maxAddresses {
		for other, a := range d.addresses {
			if a.inside == 0 && a.refusals.Tokens() >= refusalsAtOnce {
				delete(d.addresses, other)
			}
		}
	}
	if len(d.addresses) >= maxAddresses {
		// All that come now share one.
		p = netip.Prefix{}
		if a := d.addresses[p]; a != nil {
			return a
		}
	}
	a := &address{refusals: rate.NewLimiter(refusalsPerSecond, refusalsAtOnce)}
	d.addresses[p] = a
	return a
}

// enter returns nil if there are too many already.
func (d *door) enter(p netip.Prefix) *address {
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.at(p)
	limit := atOncePerAddress
	if a.refusals.Tokens() < 1 {
		limit = atOnceRefused
	}
	if d.unproven >= atOnce || a.inside >= limit {
		return nil
	}
	a.inside++
	d.unproven++
	return a
}

func (d *door) leave(a *address) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a.inside--
	d.unproven--
}

// refuse counts a refusal. The log has only how many there were, and nothing that they
// sent.
func (a *Alerts) refuse(receiver string, d *door, p netip.Prefix) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.at(p).refusals.Allow()
	d.refused++
	if time.Since(d.logged) < logRefusals {
		return
	}
	a.Log.Info("Deliveries were refused, because their sender couldn't prove who it is", "receiver", receiver, "count", d.refused)
	d.refused, d.logged = 0, time.Now()
}

// prefixOf returns the address of a connection. Whoever has one IPv6 address has a whole
// network of them.
func prefixOf(remote string) netip.Prefix {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Prefix{}
	}
	ip = ip.Unmap().WithZone("")
	bits := ip.BitLen()
	if ip.Is6() {
		bits = 64
	}
	p, _ := ip.Prefix(bits)
	return p
}
