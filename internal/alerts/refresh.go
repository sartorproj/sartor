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
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/jobs"
)

const (
	// maxAsking is how many alerts and incidents of a receiver can wait to be asked for.
	maxAsking = 1000
	// settled is how long after a delivery the service is asked, because several often
	// come together.
	settled = 2 * time.Second
	// askTimeout is for one question.
	askTimeout = 15 * time.Second

	// Those that are open and that nothing was heard of for so long are asked for again,
	// because a delivery can get lost.
	staleAfter = time.Hour
	staleEvery = 10 * time.Minute
	staleBatch = 200

	askAttempts  = 5
	askBackoff   = 5 * time.Second
	maxAskWait   = 5 * time.Minute
	logQuestions = 10 * time.Minute

	// lost is the state of an alert that isn't reported any more.
	lost integration.State = "lost"
)

// question is an alert or an incident that the service is asked for.
type question struct {
	kind        integration.SignalType
	fingerprint string
	// stale means that it is asked because nothing was heard of it.
	stale bool
	// alerts means that it is an incident, and that only its alerts are asked for.
	alerts bool
}

// asker asks one service for the state of alerts and incidents, one after the other. It
// only knows what waits in memory: after a restart, stale finds them.
type asker struct {
	alerts   *Alerts
	receiver string
	service  integration.Refresher

	settled, backoff time.Duration

	// proven means that the service has answered for something since the start. Before
	// that, something that it doesn't have can also be that of another account.
	proven atomic.Bool
	// site is the host in the links of its incidents, which can be that of one account.
	site string

	mu     sync.Mutex
	logged time.Time
	list   []question
	known  map[question]bool
	added  chan struct{}
	// quiet is until when the service wants nothing to be sent, for whatever reason.
	quiet time.Time

	// untraced is until when nobody asks for the alerts of incidents.
	untraced time.Time
}

func newAsker(a *Alerts, receiver string, r integration.Refresher) *asker {
	return &asker{
		alerts: a, receiver: receiver, service: r, settled: settled, backoff: askBackoff,
		known: map[question]bool{}, added: make(chan struct{}, 1),
	}
}

// later remembers to ask for what was delivered, and never waits. Without a credential
// for it, q is nil. Nobody asks for what is restricted.
func (q *asker) later(signals []integration.Signal) {
	if q == nil {
		return
	}
	for _, s := range signals {
		if !s.Restricted {
			q.add(question{kind: s.Type, fingerprint: s.Fingerprint})
		}
	}
}

func (q *asker) add(n question) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.known[n] || len(q.list) >= maxAsking {
		return // stale finds those that didn't fit.
	}
	q.known[n] = true
	q.list = append(q.list, n)
	select {
	case q.added <- struct{}{}:
	default:
	}
}

// hold sends nothing to the service for this long. That is also for those who list its
// incidents, because the service counts all requests together.
func (q *asker) hold(d time.Duration) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if until := time.Now().Add(d); until.After(q.quiet) {
		q.quiet = until
	}
}

// held is for how long nothing may be sent.
func (q *asker) held() time.Duration {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return max(0, time.Until(q.quiet))
}

func (q *asker) next() (question, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.list) == 0 {
		return question{}, false
	}
	n := q.list[0]
	q.list = q.list[1:]
	delete(q.known, n)
	return n, true
}

// Run asks the services for the state of what they delivered, until ctx ends. Every
// server does that for what it received. It also lists the incidents of those that can do
// that, which one server at a time does. a is nil without a database.
func (a *Alerts) Run(ctx context.Context) {
	if a == nil {
		return
	}
	for !a.DB.Ready() {
		if !wait(ctx, time.Second) {
			return
		}
	}
	var all sync.WaitGroup
	for _, kind := range a.pollJobs() {
		// Others don't wait for a service that is slow or away.
		all.Go(func() { jobs.NewRunner(a.DB, a.Log).Run(ctx, kind) })
	}
	for _, q := range a.asking {
		all.Go(func() { q.run(ctx) })
		all.Go(func() {
			// Several servers don't look at the same moment.
			for wait(ctx, staleEvery/2+rand.N(staleEvery)) {
				q.addStale(ctx)
				q.addUnlinked(ctx)
			}
		})
	}
	all.Wait()
}

func (q *asker) run(ctx context.Context) {
	for {
		n, ok := q.next()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-q.added:
			}
			// Without this, the first of several deliveries would be asked for alone.
			if !wait(ctx, q.settled) {
				return
			}
			continue
		}
		q.ask(ctx, n)
		if ctx.Err() != nil {
			return
		}
	}
}

// ask asks until there is an answer or no hope for one. All others wait for that, because
// a service that is away is away for them too.
func (q *asker) ask(ctx context.Context, n question) {
	if n.alerts {
		q.trace(ctx, n.fingerprint)
		return
	}
	for attempt := range askAttempts {
		if d := q.held(); d > 0 && !wait(ctx, d) {
			return
		}
		err := q.once(ctx, n)
		if err == nil || ctx.Err() != nil {
			return
		}
		pause := q.backoff << attempt
		var limited *integration.RateLimited
		switch {
		case errors.As(err, &limited):
			pause = min(max(limited.After, pause), maxAskWait)
			q.hold(pause)
		case integration.CodeOf(err) != integration.CodeUnavailable:
			q.log(err)
			return
		}
		if attempt == askAttempts-1 {
			q.log(err)
			return
		}
		if !wait(ctx, pause) {
			return
		}
	}
}

func (q *asker) once(ctx context.Context, n question) error {
	asking, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	wanted, elsewhere, link, err := q.alerts.wanted(asking, q.receiver, n)
	if err != nil || !wanted {
		return err
	}
	s, err := q.service.Refresh(asking, n.kind, n.fingerprint)
	switch {
	case errors.Is(err, integration.ErrGone) && (elsewhere || q.site != "" && siteOf(link) != "" && siteOf(link) != q.site):
		return errOtherAccount
	case errors.Is(err, integration.ErrGone) && q.proven.Load():
		s = integration.Signal{Type: n.kind, Fingerprint: n.fingerprint, State: lost, Restricted: true}
		if n.kind == integration.IncidentSignal {
			s.State, s.At = integration.UnknownState, time.Now()
		}
	case err != nil:
		return err
	default:
		q.proven.Store(true)
		if n.kind == integration.IncidentSignal && !s.Restricted {
			q.site = cmp.Or(siteOf(s.SourceURL), q.site)
		}
	}
	if err := q.alerts.refreshed(asking, q.receiver, s); err != nil {
		return err
	}
	if n.kind == integration.IncidentSignal && q.tracer() != nil {
		q.add(question{kind: n.kind, fingerprint: n.fingerprint, alerts: true})
	}
	return nil
}

// errOtherAccount is for incidents that the service can't know with this credential. They
// stay as they are.
var errOtherAccount = fmt.Errorf("%w: an incident is from another account than the API key", integration.ErrRejected)

// siteOf returns the host of a link. PagerDuty has one for each account. incident.io has
// one for all, so there it never tells them apart.
func siteOf(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

// log says what went wrong, but not for every one of many.
func (q *asker) log(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if time.Since(q.logged) < logQuestions {
		return
	}
	q.logged = time.Now()
	q.alerts.Log.Info("A service couldn't be asked for the state of an alert or an incident", "receiver", q.receiver, "problem", err.Error())
}

func (q *asker) addStale(ctx context.Context) {
	list, err := q.alerts.stale(ctx, q.receiver)
	if err != nil {
		if ctx.Err() == nil {
			q.log(err)
		}
		return
	}
	for _, n := range list {
		q.add(n)
	}
}

const (
	askableAlerts = `alert_signals s JOIN alerts a ON a.id = s.alert_id
		WHERE a.receiver = $1 AND NOT (s.title = '` + restrictedAlert + `' AND s.labels = '{}')`
	askableIncidents = `incidents s WHERE s.receiver = $1 AND NOT s.restricted`
	// isStale is about one that is open although nothing was heard of it for long.
	isStale = `s.state = 'firing' AND s.last_seen_at < now() - $2::interval`
)

// stale returns some of those that nothing was heard of for long. It takes them by chance,
// so that those that can't be asked for don't keep the others from it.
func (a *Alerts) stale(ctx context.Context, receiver string) (list []question, err error) {
	err = a.DB.Query(ctx, func(rows pgx.Rows) error {
		n := question{stale: true}
		err := rows.Scan(&n.kind, &n.fingerprint)
		list = append(list, n)
		return err
	}, "SELECT * FROM (SELECT 'alert', s.fingerprint FROM "+askableAlerts+" AND a.ended_at IS NULL AND "+isStale+
		" UNION ALL SELECT 'incident', s.external_id FROM "+askableIncidents+" AND "+isStale+") s ORDER BY random() LIMIT $3",
		receiver, staleAfter, staleBatch)
	return list, err
}

// wanted tells whether there is still a reason to ask. There is none for what became
// private while it waited, and for what something was heard of. link is that of an
// incident. The links of alerts go to what sent them. elsewhere means that the incident was
// read from another account than the last ones.
func (a *Alerts) wanted(ctx context.Context, receiver string, n question) (wanted, elsewhere bool, link string, err error) {
	// An incident read by polling knows its account. One that only came by webhook doesn't, but
	// its link does when the account is the host of it, as with PagerDuty. All accounts of
	// incident.io have the same host, so there nothing tells.
	what, from := "s.source_url, EXISTS (SELECT FROM incident_polls p WHERE p.receiver = s.receiver AND p.account NOT IN ('', s.account) AND (s.account <> '' OR p.account NOT LIKE '%/%' AND s.source_url <> '' AND lower(split_part(s.source_url, '/', 3)) <> p.account))", askableIncidents+" AND s.external_id = $3"
	if n.kind == integration.AlertSignal {
		what, from = "'', false", askableAlerts+" AND s.fingerprint = $3"
	}
	err = a.DB.Query(ctx, func(rows pgx.Rows) error {
		wanted = true
		return rows.Scan(&link, &elsewhere)
	}, "SELECT "+what+" FROM "+from+" AND (NOT $4 OR "+isStale+") LIMIT 1", receiver, staleAfter, n.fingerprint, n.stale)
	return wanted, elsewhere, link, err
}

// refreshed saves an answer. It isn't a delivery, so it says nothing about whether those
// arrive.
func (a *Alerts) refreshed(ctx context.Context, receiver string, s integration.Signal) error {
	list, err := a.incoming(ctx, receiver, []integration.Signal{s}, time.Now())
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return nil
	}
	s = list[0].Signal
	return a.DB.InTx(ctx, func(tx pgx.Tx) error {
		u, err := a.begin(ctx, tx, receiver)
		if err != nil {
			return err
		}
		if err := u.link(ctx, s); err != nil {
			return err
		}
		// Most answers have nothing new.
		same, err := u.heard(ctx, s, true)
		if err != nil || same {
			return err
		}
		if err := u.take(ctx, list); err != nil {
			return err
		}
		_, err = u.heard(ctx, s, false)
		return err
	})
}

// heard notes that the service still knows one that is open, with the key that it has now. If
// same, it is one with this state since this time instead. It tells whether there is one.
func (u *update) heard(ctx context.Context, s integration.Signal, same bool) (bool, error) {
	sql := `UPDATE incidents SET last_seen_at = $3,
			account = coalesce((SELECT nullif(p.account, '') FROM incident_polls p WHERE p.receiver = $1), account)
		WHERE receiver = $1 AND external_id = $2 AND CASE $4 WHEN '' THEN state = 'firing' ELSE state = $4 AND state_at = $5 END`
	if s.Type == integration.AlertSignal {
		sql = `UPDATE alert_signals s SET last_seen_at = $3 FROM alerts a
			WHERE a.id = s.alert_id AND a.receiver = $1 AND s.fingerprint = $2 AND CASE $4 WHEN '' THEN s.state = 'firing' ELSE s.state = $4 AND s.state_at = $5 END`
	}
	state := ""
	if same {
		state = string(s.State)
	}
	tag, err := u.tx.Exec(ctx, sql, u.receiver, s.Fingerprint, u.now, state, stateTime(s))
	return tag.RowsAffected() > 0, err
}

func wait(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
