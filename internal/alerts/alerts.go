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
// Package alerts receives alerts and incidents from other services, puts together what
// belongs together, and finds out which workload it is about.
//
// What arrives comes from outside, and anybody can send something. Nothing looks into a
// delivery before its sender is proven, and nothing of an unproven one is stored or logged.
package alerts

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/targetkind"
)

const (
	// ReopenWithin is how soon after its end an alert has to fire again to be the same.
	ReopenWithin = 30 * time.Minute
	// KeepEnded is how long alerts and incidents are kept after their end.
	KeepEnded = 90 * 24 * time.Hour

	// maxOpen is how many alerts of one receiver can fire at a time. More would mean
	// that something is wrong with the rules of the service.
	maxOpen = 5000
	// maxSignals is how many signals an alert has. Those that fire stay the longest.
	maxSignals = 1000
)

// What can be wrong with a delivery. Other errors are those of the database, after which
// the service has to try again.
var (
	ErrUnknownReceiver = errors.New("there is no such receiver, or it isn't set up")
	// ErrBusy means that there is too much at once. Trying again later helps.
	ErrBusy = errors.New("too many deliveries at once")
	// ErrRefused means that the sender couldn't prove who it is.
	ErrRefused = errors.New("the sender isn't who it has to be")
	// ErrUnreadable means that the sender is right, but not what it sent.
	ErrUnreadable = errors.New("the delivery can't be read")
)

// Early is for receivers that know from the headers alone who sends something. Others
// are refused before their body is read.
type Early interface {
	VerifyHeaders(http.Header) error
}

// Repeater is for receivers whose service sends an alert again and again while it fires.
// Only then does silence mean anything.
type Repeater interface {
	Repeats() bool
}

// Placer is for receivers with a setting that says which cluster alerts are from when
// they don't say so themselves.
type Placer interface {
	// DefaultCluster returns the cluster, or "" without one, and the name of the setting.
	DefaultCluster() (cluster, setting string)
}

// Locator is for receivers that find the cluster of an alert in its labels. Alerts whose
// cluster or workload isn't known are then matched again when more is known, and not only
// when the service sends them again.
type Locator interface {
	// ClusterOf returns the cluster that a signal with these labels has, or "". If a label
	// names it, that is the value of the label as it is.
	ClusterOf(labels map[string]string) string
}

// Options configure Alerts.
type Options struct {
	DB           *database.DB
	Integrations *integration.Set
	// TargetKinds are the kinds that are known besides Deployment, StatefulSet and
	// DaemonSet. It can be nil.
	TargetKinds *targetkind.Registry
	Log         logr.Logger
}

// Alerts receives and reads alerts and incidents. Several servers can do that at the
// same time with the same database.
type Alerts struct {
	Options

	// doors has all receivers that are set up, also those that can't get deliveries.
	doors map[string]*door
	// asking has the receivers whose service can be asked.
	asking map[string]*asker
	// started is when this server did. Nothing is missing before it had time to come.
	started time.Time
	// placedWith is what was known when all alerts were last matched. Only PlaceJob,
	// which never runs twice at a time, uses it.
	placedWith string
}

// New returns the alerts in a database.
func New(o Options) *Alerts {
	a := &Alerts{Options: o, doors: map[string]*door{}, asking: map[string]*asker{}, started: time.Now()}
	a.Log = o.Log.WithName("alerts")
	for id, receiver := range integration.Each[integration.Receiver](o.Integrations) {
		a.doors[id] = newDoor(receiver)
		if r, ok := receiver.(integration.Refresher); ok && integration.CanCheck(receiver) {
			a.asking[id] = newAsker(a, id, r)
		}
	}
	return a
}

// Enabled tells whether any receiver is set up.
func (a *Alerts) Enabled() bool { return len(a.doors) > 0 }

// Problem returns what is wrong with the settings of a receiver that only the database
// knows, or "". It doesn't quote them.
func (a *Alerts) Problem(ctx context.Context, receiver string) (string, error) {
	d := a.doors[receiver]
	if d == nil || !integration.Receives(d.receiver) {
		return "", nil // Without deliveries, there are only incidents.
	}
	p, ok := d.receiver.(Placer)
	if !ok {
		return "", nil
	}
	cluster, setting := p.DefaultCluster()
	if cluster == "" {
		return "", nil
	}
	exists := false
	err := a.DB.Query(ctx, func(rows pgx.Rows) error { return rows.Scan(&exists) }, "SELECT EXISTS (SELECT FROM clusters WHERE name = $1)", cluster)
	if err != nil || exists {
		return "", err
	}
	return "Sartor has no cluster with the name in " + setting + ", so alerts without a cluster of their own can't be matched", nil
}

// repeats tells whether an alert of the receiver that isn't sent again is lost. That is
// also true for one that isn't set up any more.
func (a *Alerts) repeats(receiver string) bool {
	d := a.doors[receiver]
	if d == nil {
		return true
	}
	r, ok := d.receiver.(Repeater)
	return ok && r.Repeats()
}
