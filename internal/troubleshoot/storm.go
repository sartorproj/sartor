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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/messages"
)

const (
	// stormLimit is how many alerts of a route get a message of their own in
	// stormWindow. The others are in one summary.
	stormLimit  = 20
	stormWindow = 10 * time.Minute
	// stormTitles is how many alerts the summary names.
	stormTitles = 5
	keepStorms  = 30 * 24 * time.Hour
)

// stormOf returns the storm that another alert for this destination belongs to, or nil if it
// can have its own message. It begins one when there are too many.
func (t *Troubleshooter) stormOf(ctx context.Context, tx pgx.Tx, to target) (*int64, error) {
	var id int64
	err := tx.QueryRow(ctx, "SELECT id FROM alert_storms WHERE route = $1 AND integration = $2 AND destination = $3 AND ended_at IS NULL",
		to.route, to.Integration, to.Channel).Scan(&id)
	if err == nil {
		return &id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	n, err := counted(ctx, tx, to)
	if err != nil || n < stormLimit {
		return nil, err
	}
	fallback, err := json.Marshal(to.fallback)
	if err != nil {
		return nil, err
	}
	// The first summary waits a moment, because more are about to come.
	err = tx.QueryRow(ctx, `INSERT INTO alert_storms (route, integration, destination, fallback, refresh_at)
		VALUES ($1, $2, $3, NULLIF($4::jsonb, 'null'), now() + $5::interval) RETURNING id`,
		to.route, to.Integration, to.Channel, string(fallback), t.timing.patience).Scan(&id)
	return &id, err
}

// counted returns how many alerts fired for a destination lately.
func counted(ctx context.Context, tx pgx.Tx, to target) (n int, err error) {
	err = tx.QueryRow(ctx, `SELECT count(*) FROM alert_notices WHERE route = $1 AND integration = $2 AND destination = $3 AND counted_at > now() - $4::interval`,
		to.route, to.Integration, to.Channel, stormWindow).Scan(&n)
	return n, err
}

// storms brings the summaries up to date, and ends the storms that are over.
func (t *Troubleshooter) storms(ctx context.Context) error {
	var due []int64
	err := t.DB.Query(ctx, func(rows pgx.Rows) error {
		var id int64
		err := rows.Scan(&id)
		due = append(due, id)
		return err
	}, "SELECT id FROM alert_storms WHERE ended_at IS NULL AND refresh_at <= now() ORDER BY id")
	if err != nil {
		return err
	}
	for _, id := range due {
		if err := t.DB.InTx(ctx, func(tx pgx.Tx) error { return t.summarize(ctx, tx, id) }); err != nil {
			return err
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
	var told int
	var started time.Time
	err := tx.QueryRow(ctx, `SELECT route, integration, destination, fallback, started_at, told FROM alert_storms
		WHERE id = $1 AND ended_at IS NULL AND refresh_at <= now()`, id).Scan(&to.route, &to.Integration, &to.Channel, &fallback, &started, &told)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // Another server was faster.
	}
	if err == nil && fallback != nil {
		err = json.Unmarshal(fallback, &to.fallback)
	}
	if err != nil {
		return err
	}
	lately, err := counted(ctx, tx, to)
	if err != nil {
		return err
	}
	s, err := stormAlerts(ctx, tx, id)
	if err != nil {
		return err
	}
	over := lately < stormLimit
	m := messages.Message{
		Key: messageKey(fmt.Sprintf("storm/%d", id), to.Destination), To: messages.Destination(to.Destination),
		Content: t.stormMessage(s, to.route, started, over),
	}
	if to.fallback != nil {
		m.Fallback = new(messages.Destination(*to.fallback))
	}
	if over && told > 0 && s.total > told && !t.canUpdate(to.Destination) {
		m.Key += "/end" // The first one can't be changed, and it has another number.
	}
	if s.total > 0 {
		if err := t.messages.Put(ctx, tx, m); err != nil {
			return err
		}
	}
	if told == 0 {
		told = s.total
	}
	if _, err = tx.Exec(ctx, "UPDATE alert_storms SET refresh_at = now() + $2::interval, told = $3, ended_at = CASE WHEN $4 THEN now() END WHERE id = $1",
		id, t.timing.summary, told, over); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "DELETE FROM alert_storms WHERE ended_at < now() - $1::interval", keepStorms)
	return err
}

// storm is what a summary says.
type storm struct {
	total, firing int
	severities    map[string]int
	// worst are the titles of some of them.
	worst []string
}

func stormAlerts(ctx context.Context, tx pgx.Tx, id int64) (*storm, error) {
	s := &storm{severities: map[string]int{}}
	rows, err := tx.Query(ctx, `SELECT a.severity, a.state, a.title, coalesce(c.name, ''), a.namespace, a.name
		FROM alert_notices n JOIN alerts a ON a.id = n.alert_id LEFT JOIN clusters c ON c.id = a.cluster_id WHERE n.storm_id = $1
		ORDER BY a.state = 'firing' DESC, array_position($2::text[], a.severity), a.opened_at, a.id`, id, severities)
	if err != nil {
		return nil, err
	}
	var severity, state, title, cluster, namespace, name string
	_, err = pgx.ForEachRow(rows, []any{&severity, &state, &title, &cluster, &namespace, &name}, func() error {
		s.total++
		s.severities[severity]++
		if state == stateFiring {
			s.firing++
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

func (t *Troubleshooter) stormMessage(s *storm, route string, started time.Time, over bool) integration.Message {
	m := integration.Message{Title: plural(s.total, "more alert")}
	text := fmt.Sprintf("There were more than %d alerts in %s, so these have no messages of their own.", stormLimit, length(stormWindow))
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
	for _, severity := range severities {
		if n := s.severities[severity]; n > 0 {
			if m.Severity == "" {
				m.Severity = integration.Severity(severity)
			}
			m.Facts = append(m.Facts, integration.Fact{Label: strings.ToUpper(severity[:1]) + severity[1:], Value: fmt.Sprint(n)})
		}
	}
	m.Facts = append(m.Facts, integration.Fact{Label: "Still firing", Value: fmt.Sprint(s.firing)}, integration.Fact{Label: "Since", Value: clock(started)})
	if route != "" {
		m.Facts = append(m.Facts, integration.Fact{Label: "Route", Value: route})
	}
	m.Links = t.link("Open the alerts", "alerts")
	return m
}
