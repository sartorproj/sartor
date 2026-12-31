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

package troubleshoot

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/messages"
)

const (
	// stormLimit is how many alerts of a route get a message of their own in
	// stormWindow, and how many critical ones besides them. The others are in a summary.
	stormLimit  = 20
	stormWindow = 10 * time.Minute
	// stormTitles is how many alerts the summary names.
	stormTitles = 5
	// criticalPause is the shortest time between two new messages about the critical alerts
	// of a storm.
	criticalPause    = 5 * time.Minute
	severityCritical = "critical"
	keepStorms       = 30 * 24 * time.Hour
	stillFiring      = "Still firing"
)

// stormOf returns the storm that another alert for this destination belongs to, or nil if it
// can have its own message. It begins one when there are too many.
func (t *Troubleshooter) stormOf(ctx context.Context, tx pgx.Tx, to target, critical bool) (*int64, error) {
	var id int64
	err := tx.QueryRow(ctx, "SELECT id FROM alert_storms WHERE route = $1 AND integration = $2 AND destination = $3 AND critical = $4 AND ended_at IS NULL",
		to.route, to.Integration, to.Channel, critical).Scan(&id)
	if err == nil {
		return &id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	n, err := counted(ctx, tx, to, critical)
	if err != nil || n < stormLimit {
		return nil, err
	}
	fallback, err := json.Marshal(to.fallback)
	if err != nil {
		return nil, err
	}
	// The first summary waits a moment, because more are about to come.
	err = tx.QueryRow(ctx, `INSERT INTO alert_storms (route, integration, destination, fallback, refresh_at, critical)
		VALUES ($1, $2, $3, NULLIF($4::jsonb, 'null'), now() + $5::interval, $6) RETURNING id`,
		to.route, to.Integration, to.Channel, string(fallback), t.timing.patience, critical).Scan(&id)
	return &id, err
}

// counted returns how many alerts fired for a destination lately, either the critical ones
// or the others.
func counted(ctx context.Context, tx pgx.Tx, to target, critical bool) (n int, err error) {
	err = tx.QueryRow(ctx, `SELECT count(*) FROM alert_notices WHERE route = $1 AND integration = $2 AND destination = $3 AND critical = $4 AND counted_at > now() - $5::interval`,
		to.route, to.Integration, to.Channel, critical, stormWindow).Scan(&n)
	return n, err
}

// storms brings the summaries up to date, and ends the storms that are over. Their
// summaries go on until none of the alerts fires.
func (t *Troubleshooter) storms(ctx context.Context) error {
	var due []int64
	err := t.DB.Query(ctx, func(rows pgx.Rows) error {
		var id int64
		err := rows.Scan(&id)
		due = append(due, id)
		return err
	}, "SELECT id FROM alert_storms WHERE refresh_at <= now() ORDER BY id")
	if err != nil {
		return err
	}
	for _, id := range due {
		key := fmt.Sprintf("storm/%d", id)
		if _, failed := t.failed[key]; failed {
			continue
		}
		err := t.DB.InTx(ctx, func(tx pgx.Tx) error { return t.summarize(ctx, tx, id) })
		if ctx.Err() != nil || errors.Is(err, database.ErrUnavailable) {
			return cmp.Or(ctx.Err(), err)
		}
		if err != nil {
			t.Log.Error(err, "Could not tell about many alerts, trying again later", "storm", id)
			t.failed[key] = time.Now().Add(retry)
		}
	}
	return nil
}

func (t *Troubleshooter) summarize(ctx context.Context, tx pgx.Tx, id int64) error {
	if _, err := tx.Exec(ctx, lockSQL); err != nil {
		return err
	}
	var to target
	var fallback []byte
	var posts int
	var started time.Time
	var critical, paused, ended bool
	err := tx.QueryRow(ctx, `SELECT route, integration, destination, fallback, started_at, posts, critical, coalesce(told_at > now() - $2::interval, false),
			ended_at IS NOT NULL
		FROM alert_storms WHERE id = $1 AND refresh_at <= now()`, id, criticalPause).
		Scan(&to.route, &to.Integration, &to.Channel, &fallback, &started, &posts, &critical, &paused, &ended)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // Another server was faster.
	}
	if err == nil && fallback != nil {
		err = json.Unmarshal(fallback, &to.fallback)
	}
	if err != nil {
		return err
	}
	lately, err := counted(ctx, tx, to, critical)
	if err != nil {
		return err
	}
	s, err := stormAlerts(ctx, tx, id)
	if err != nil {
		return err
	}
	over := ended || lately < stormLimit
	quiet := over && s.firing == 0
	// Nobody hears of a message that only changes, so more critical alerts need a new one.
	post := !ended && s.fresh > 0 && (posts == 0 || critical && (over || !paused) || over && !t.canUpdate(to.Destination))
	key := func(post int) string {
		k := messageKey(fmt.Sprintf("storm/%d", id), to.Destination)
		if post > 1 {
			k += "/" + strconv.Itoa(post)
		}
		return k
	}
	m := messages.Message{To: messages.Destination(to.Destination), Content: t.stormMessage(s, to.route, started, critical, over)}
	if to.fallback != nil {
		m.Fallback = new(messages.Destination(*to.fallback))
	}
	if post {
		if err := t.supersede(ctx, tx, m, key(posts)); err != nil {
			return err
		}
		posts++
	}
	// Those that fire again have their own messages, so that none can be left here.
	if m.Key = key(posts); posts > 0 && s.total > 0 {
		if err := t.messages.Put(ctx, tx, m); err != nil {
			return err
		}
		if quiet && !post {
			if err := t.messages.Put(ctx, tx, s.end(m)); err != nil {
				return err
			}
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE alert_storms SET refresh_at = CASE WHEN NOT $6 THEN now() + $2::interval END, posts = $3,
			ended_at = CASE WHEN $4 THEN coalesce(ended_at, now()) END,
			told_at = CASE WHEN $5 THEN now() ELSE told_at END WHERE id = $1`, id, t.timing.summary, posts, over, post, quiet); err != nil {
		return err
	}
	if post {
		if _, err = tx.Exec(ctx, "UPDATE alert_notices SET in_summary = true WHERE storm_id = $1", id); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, "DELETE FROM alert_storms WHERE ended_at < now() - $1::interval AND refresh_at IS NULL", keepStorms)
	return err
}

// supersede lets the message with this key say that there is a newer one, because from now on
// only that one is brought up to date. The alerts that it names stay in it.
func (t *Troubleshooter) supersede(ctx context.Context, tx pgx.Tx, m messages.Message, key string) error {
	if !t.canUpdate(Destination(m.To)) {
		return nil
	}
	m.Key, m.Content = key, integration.Message{}
	err := tx.QueryRow(ctx, "SELECT content FROM messages WHERE key = $1", key).Scan(&m.Content)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	m.Content.Facts = slices.DeleteFunc(m.Content.Facts, func(f integration.Fact) bool { return f.Label == stillFiring })
	m.Content.Text += "\n\nThere is a newer summary, and this one doesn't change any more."
	return t.messages.Put(ctx, tx, m)
}

// storm is what a summary says.
type storm struct {
	total, firing int
	// lost is how many nobody reports any more.
	lost int
	// fresh is how many no new message was about yet.
	fresh      int
	severities map[string]int
	// worst are the titles of some of them.
	worst []string
}

// end is a reply to the summary m, when none of its alerts fires any more.
func (s *storm) end(m messages.Message) messages.Message {
	m.ReplyTo, m.Key = m.Key, m.Key+"/reply/over"
	m.Content = integration.Message{State: m.Content.State, Title: "None of them fires any more"}
	if s.lost > 0 {
		m.Content.Title += fmt.Sprintf(". Nobody reports %d of them, so it isn't known whether these are over", s.lost)
	}
	return m
}

func stormAlerts(ctx context.Context, tx pgx.Tx, id int64) (*storm, error) {
	s := &storm{severities: map[string]int{}}
	rows, err := tx.Query(ctx, `SELECT a.severity, a.state, a.title, coalesce(c.name, ''), a.namespace, a.name, n.in_summary
		FROM alert_notices n JOIN alerts a ON a.id = n.alert_id LEFT JOIN clusters c ON c.id = a.cluster_id WHERE n.storm_id = $1
		ORDER BY a.state = 'firing' DESC, n.critical AND NOT n.in_summary DESC,
			array_position($2::text[], a.severity), a.opened_at, a.id`, id, severities)
	if err != nil {
		return nil, err
	}
	var severity, state, title, cluster, namespace, name string
	var known bool
	_, err = pgx.ForEachRow(rows, []any{&severity, &state, &title, &cluster, &namespace, &name, &known}, func() error {
		s.total++
		s.severities[severity]++
		switch state {
		case stateFiring:
			s.firing++
		case stateLost:
			s.lost++
		}
		if !known {
			s.fresh++
		}
		if len(s.worst) < stormTitles {
			where := ""
			if name != "" {
				where = " (" + strings.Join([]string{cluster, namespace, name}, "/") + ")"
			}
			s.worst = append(s.worst, oneLine(title, 150)+where)
		}
		return nil
	})
	return s, err
}

func (t *Troubleshooter) stormMessage(s *storm, route string, started time.Time, critical, over bool) integration.Message {
	kind := "alert"
	if critical {
		kind = "critical alert"
	}
	m := integration.Message{Title: plural(s.total, "more "+kind)}
	text := fmt.Sprintf("There were more than %d %ss in %s, so these are only in this summary.", stormLimit, kind, length(stormWindow))
	if over {
		text += " New alerts have their own messages again."
	}
	if len(s.worst) > 0 {
		text += "\n\n• " + strings.Join(s.worst, "\n• ")
	}
	if more := s.total - len(s.worst); more > 0 {
		text += fmt.Sprintf("\n• and %d more", more)
	}
	m.Text = text
	switch {
	case !over || s.firing > 0:
	case s.lost > 0:
		m.State = integration.UnknownState
	default:
		m.State = integration.Resolved
	}
	for _, severity := range severities {
		if n := s.severities[severity]; n > 0 {
			if m.Severity == "" {
				m.Severity = integration.Severity(severity)
			}
			m.Facts = append(m.Facts, integration.Fact{Label: strings.ToUpper(severity[:1]) + severity[1:], Value: fmt.Sprint(n)})
		}
	}
	m.Facts = append(m.Facts, integration.Fact{Label: stillFiring, Value: fmt.Sprint(s.firing)})
	if s.lost > 0 {
		m.Facts = append(m.Facts, integration.Fact{Label: "Not reported any more", Value: fmt.Sprint(s.lost)})
	}
	m.Facts = append(m.Facts, integration.Fact{Label: "Since", Value: clock(started)})
	if route != "" {
		m.Facts = append(m.Facts, integration.Fact{Label: "Route", Value: route})
	}
	m.Links = t.link("Open the alerts", "alerts")
	return m
}
