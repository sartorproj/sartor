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
	"html"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
	criticalPause = 5 * time.Minute
	// summaryPause is the same about the others, for a chat that can't change messages.
	summaryPause = 30 * time.Minute
	// stormAtMost is how long a summary goes on. After that, alerts that still fire go on like
	// others, so that one that never ends doesn't keep people from hearing how the rest ended.
	stormAtMost = 3 * time.Hour
	// lastTitles is how many alerts are at most in each message that says how they ended. A chat
	// leaves out what is too long, so there are fewer if their texts have more than lastLength
	// characters or lastBytes bytes.
	lastTitles       = 20
	lastLength       = 2200
	lastBytes        = 4000
	severityCritical = "critical"
	// unseenAtMost is how long a summary waits for the router to look at all alerts.
	unseenAtMost = time.Minute
	keepStorms   = 30 * 24 * time.Hour
	stillFiring  = "Still firing"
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
	}, "SELECT id FROM alert_storms WHERE refresh_at <= now() ORDER BY critical DESC, id")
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

// openStorm is one whose summary goes on.
type openStorm struct {
	id           int64
	to           target
	started, now time.Time
	// due is since when the summary has to be brought up to date.
	due             time.Time
	critical, ended bool
	// posts is how many new messages there were, told when the last one was, and toldFiring
	// how many alerts fired then.
	posts      int
	told       *time.Time
	toldFiring int
}

// openStormOf returns nil when the summary isn't due, because another server was faster.
func openStormOf(ctx context.Context, tx pgx.Tx, id int64) (*openStorm, error) {
	o := &openStorm{id: id}
	var fallback []byte
	err := tx.QueryRow(ctx, `SELECT route, integration, destination, fallback, started_at, posts, critical, told_at, now(), told_firing, ended_at IS NOT NULL, refresh_at
		FROM alert_storms WHERE id = $1 AND refresh_at <= now()`, id).
		Scan(&o.to.route, &o.to.Integration, &o.to.Channel, &fallback, &o.started, &o.posts, &o.critical, &o.told, &o.now, &o.toldFiring, &o.ended, &o.due)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err == nil && fallback != nil {
		err = json.Unmarshal(fallback, &o.to.fallback)
	}
	return o, err
}

// key is that of the newest summary.
func (o *openStorm) key() string {
	k := messageKey(fmt.Sprintf("storm/%d", o.id), o.to.Destination)
	if o.posts > 1 {
		k += "/" + strconv.Itoa(o.posts)
	}
	return k
}

// needsPost tells whether a new message has to say how it is, because nobody hears of one that
// only changes, and some chats can't even change it.
func (o *openStorm) needsPost(s *storm, limits integration.MessageLimits, over, closes bool) bool {
	if closes && s.total > 0 && !limits.CanThread {
		return false // The last word is a message anyway.
	}
	pause := summaryPause
	if o.critical {
		pause = criticalPause
	}
	paused := o.told != nil && o.now.Sub(*o.told) <= pause
	if !o.ended && s.fresh > 0 && (o.posts == 0 || (o.critical || !limits.CanUpdate) && (over || !paused)) {
		return true
	}
	// Else it would go on saying that all of them fire.
	return over && !limits.CanUpdate && s.firing < o.toldFiring && (closes || !paused)
}

func (t *Troubleshooter) summarize(ctx context.Context, tx pgx.Tx, id int64) error {
	if _, err := tx.Exec(ctx, lockSQL); err != nil {
		return err
	}
	o, err := openStormOf(ctx, tx, id)
	if err != nil || o == nil {
		return err
	}
	lately, err := counted(ctx, tx, o.to, o.critical)
	if err != nil {
		return err
	}
	s, err := stormAlerts(ctx, tx, id)
	if err != nil {
		return err
	}
	late := o.now.Sub(o.started) >= stormAtMost
	over := o.ended || lately < stormLimit || late
	closes := over && s.firing == 0 || late
	if s.unseen && o.now.Sub(o.due) < unseenAtMost {
		// Not every chat can change what it says, and the router looks at the others in a moment.
		return nil
	}
	limits := t.limits(o.to.Destination)
	post := o.needsPost(s, limits, over, closes)
	m := messages.Message{To: messages.Destination(o.to.Destination), Content: t.stormMessage(s, o.to.route, o.started, o.critical, over)}
	if closes && s.firing > 0 {
		m.Content = final(m.Content, "How each alert ended, or that it still fires, is said apart. This summary doesn't change any more.")
	}
	if m, err = t.saySummary(ctx, tx, o, m, post); err != nil {
		return err
	}
	if closes && s.total > 0 && (o.posts > 0 || s.fresh > 0) {
		if err := t.sayLast(ctx, tx, m, s, limits.CanThread); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE alert_storms SET refresh_at = CASE WHEN NOT $6 THEN now() + $2::interval END, posts = $3,
			ended_at = CASE WHEN $4 THEN coalesce(ended_at, now()) END,
			told_at = CASE WHEN $5 THEN now() ELSE told_at END, told_firing = CASE WHEN $5 THEN $7 ELSE told_firing END WHERE id = $1`,
		id, t.timing.summary, o.posts, over, post, closes, s.firing); err != nil {
		return err
	}
	if post {
		if _, err = tx.Exec(ctx, "UPDATE alert_notices SET in_summary = true WHERE storm_id = $1", id); err != nil {
			return err
		}
	}
	if closes && s.firing > 0 {
		if err := release(ctx, tx, id); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, "DELETE FROM alert_storms WHERE ended_at < now() - $1::interval AND refresh_at IS NULL", keepStorms)
	return err
}

// saySummary posts a new summary or changes the newest one, and returns it with its key.
func (t *Troubleshooter) saySummary(ctx context.Context, tx pgx.Tx, o *openStorm, m messages.Message, post bool) (messages.Message, error) {
	if o.to.fallback != nil {
		m.Fallback = new(messages.Destination(*o.to.fallback))
	}
	if post {
		if err := t.supersede(ctx, tx, m, o.key()); err != nil {
			return m, err
		}
		o.posts++
	}
	m.Key = o.key()
	if o.posts > 0 && (post || t.limits(o.to.Destination).CanUpdate) {
		return m, t.put(ctx, tx, m)
	}
	return m, nil
}

// release lets the alerts of a storm go on like others, if they fire or people were just told
// that they do. The router looks at them next, and the same limits count for them as for new ones.
func release(ctx context.Context, tx pgx.Tx, id int64) error {
	_, err := tx.Exec(ctx, `WITH free AS (
			UPDATE alert_notices n SET storm_id = NULL, state = 'firing' FROM alerts a
			WHERE n.storm_id = $1 AND a.id = n.alert_id AND (a.state = 'firing' OR n.state = 'firing') RETURNING n.alert_id
		), again AS (SELECT alert_id FROM alert_watches WHERE alert_id IN (SELECT alert_id FROM free) ORDER BY alert_id FOR UPDATE)
		UPDATE alert_watches w SET due_at = now() FROM again WHERE w.alert_id = again.alert_id`, id)
	return err
}

// final returns the last version of a summary.
func final(m integration.Message, why string) integration.Message {
	m.Facts = slices.DeleteFunc(slices.Clone(m.Facts), func(f integration.Fact) bool { return f.Label == stillFiring })
	m.Text += "\n\n" + why
	return m
}

// sayLast tells how the alerts of a summary ended, in its thread if there is one.
func (t *Troubleshooter) sayLast(ctx context.Context, tx pgx.Tx, summary messages.Message, s *storm, thread bool) error {
	for i, c := range t.lastWords(s) {
		m := summary
		m.Content, m.Key = c, fmt.Sprintf("%s/over/%d", summary.Key, i+1)
		if thread {
			m.ReplyTo = summary.Key
		}
		if err := t.put(ctx, tx, m); err != nil {
			return err
		}
	}
	return nil
}

// supersede lets the message with this key say that there is a newer one, because from now on
// only that one is brought up to date. The alerts that it names stay in it.
func (t *Troubleshooter) supersede(ctx context.Context, tx pgx.Tx, m messages.Message, key string) error {
	if !t.limits(Destination(m.To)).CanUpdate {
		return nil
	}
	last, err := lastOf(ctx, tx, key)
	if err != nil || last == nil {
		return err
	}
	m.Key, m.Content = key, final(last.Message, "There is a newer summary, and this one doesn't change any more.")
	return t.put(ctx, tx, m)
}

// storm is what a summary says.
type storm struct {
	total, firing int
	// lost is how many nobody reports any more.
	lost int
	// unseen is true when there are some that the router didn't look at since they or the routes
	// changed. Another channel may be the only one that is to know what they are about.
	unseen bool
	// fresh is how many no new message was about yet.
	fresh      int
	severities map[string]int
	// alerts are those that can be named, the worst first.
	alerts []heldAlert
}

type heldAlert struct {
	name            string
	state, severity string
	ended           *time.Time
}

func stormAlerts(ctx context.Context, tx pgx.Tx, id int64) (*storm, error) {
	s := &storm{severities: map[string]int{}}
	rows, err := tx.Query(ctx, `SELECT a.severity, n.state, a.title, coalesce(c.name, ''), a.namespace, a.name, a.ended_at, n.in_summary, n.moved,
			w.place <> `+placeSQL+` OR coalesce(w.due_at <= now(), false)
		FROM alert_notices n JOIN alerts a ON a.id = n.alert_id JOIN alert_watches w ON w.alert_id = a.id LEFT JOIN clusters c ON c.id = a.cluster_id WHERE n.storm_id = $1
		ORDER BY n.state = 'firing' DESC, n.critical AND NOT n.in_summary DESC,
			array_position($2::text[], a.severity), a.opened_at, a.id`, id, severities)
	if err != nil {
		return nil, err
	}
	var a heldAlert
	var title, cluster, namespace, name string
	var known, moved, unseen bool
	_, err = pgx.ForEachRow(rows, []any{&a.severity, &a.state, &title, &cluster, &namespace, &name, &a.ended, &known, &moved, &unseen}, func() error {
		s.total++
		s.severities[a.severity]++
		switch a.state {
		case stateFiring:
			s.firing++
		case stateLost:
			s.lost++
		}
		s.unseen = s.unseen || unseen
		if moved || unseen {
			return nil // It only counts.
		}
		if !known {
			s.fresh++
		}
		a.name = oneLine(title, 150)
		if name != "" {
			a.name += " (" + short(strings.Join([]string{cluster, namespace, name}, "/"), 200) + ")"
		}
		s.alerts = append(s.alerts, a)
		return nil
	})
	return s, err
}

// lastWords say of each alert how it ended, or that it still fires. All critical ones have their
// name there, in as many messages as that takes, and the others as long as there is room.
func (t *Troubleshooter) lastWords(s *storm) (out []integration.Message) {
	list := slices.Clone(s.alerts)
	rank := func(a heldAlert) (n int) {
		if a.severity != severityCritical {
			n = 3
		}
		switch a.state {
		case stateFiring:
		case stateLost:
			n++
		default:
			n += 2
		}
		return n
	}
	slices.SortStableFunc(list, func(a, b heldAlert) int { return rank(a) - rank(b) })
	pages, named, length, bytes := [][]string{nil}, 0, 0, 0
	for _, a := range list {
		line, last := "• "+a.name+": "+a.ending(), len(pages)-1
		// Chats escape some characters.
		length, bytes = length+utf8.RuneCountInString(line)+1, bytes+len(html.EscapeString(line))+1
		if n := len(pages[last]); n > 0 && (n == lastTitles || length > lastLength || bytes > lastBytes) {
			if a.severity != severityCritical && named >= lastTitles {
				break
			}
			pages, last = append(pages, nil), last+1
			length, bytes = utf8.RuneCountInString(line)+1, len(html.EscapeString(line))+1
		}
		pages[last] = append(pages[last], line)
		named++
	}
	for i, lines := range pages {
		m := integration.Message{State: s.state(), Title: s.lastTitle(), Links: t.link("Open the alerts", "alerts")}
		if len(pages) > 1 {
			m.Title += fmt.Sprintf(" (%d of %d)", i+1, len(pages))
		}
		if i == len(pages)-1 {
			if rest := s.others(list[:named]); rest != "" {
				lines = append(lines, "• and "+rest)
			}
			if s.firing > 0 {
				lines = append(lines, "", "From now on, those that still fire are treated like new alerts.")
			}
		}
		m.Text = strings.Join(lines, "\n")
		out = append(out, m)
	}
	return out
}

func (s *storm) lastTitle() string {
	still := "still fire"
	if s.firing == 1 {
		still = "still fires"
	}
	switch {
	case s.total == 1 && s.firing == 1:
		return "The alert in the summary still fires"
	case s.total == 1:
		return "The alert in the summary doesn't fire any more"
	case s.firing > 0:
		return fmt.Sprintf("%d of %s in the summary %s", s.firing, plural(s.total, "alert"), still)
	}
	return "None of " + plural(s.total, "alert") + " in the summary fires any more"
}

func (a *heldAlert) ending() string {
	switch {
	case a.state == stateFiring:
		return "still fires"
	case a.state == stateLost:
		return "not reported any more, so it isn't known whether it is over"
	case a.ended != nil:
		return "over since " + clock(*a.ended)
	}
	return "over"
}

// others counts the alerts that aren't among those with a name.
func (s *storm) others(named []heldAlert) string {
	rest, firing, lost := s.total-len(named), s.firing, s.lost
	if rest == 0 {
		return ""
	}
	for _, a := range named {
		switch a.state {
		case stateFiring:
			firing--
		case stateLost:
			lost--
		}
	}
	var parts []string
	for _, p := range []struct {
		n    int
		what string
	}{{rest - firing - lost, "over"}, {firing, "still firing"}, {lost, "not reported any more"}} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", p.n, p.what))
		}
	}
	return fmt.Sprintf("%d more: %s", rest, strings.Join(parts, ", "))
}

// state is that of all alerts together, when the storm is over.
func (s *storm) state() integration.State {
	switch {
	case s.firing > 0:
		return integration.NoState
	case s.lost > 0:
		return integration.UnknownState
	}
	return integration.Resolved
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
	if s.total == 0 {
		return integration.Message{Title: "Many " + kind + "s", Text: text + " All that were here have their own messages now."}
	}
	worst := s.alerts[:min(len(s.alerts), stormTitles)]
	for i, a := range worst {
		if i == 0 {
			text += "\n"
		}
		text += "\n• " + a.name
	}
	if more := s.total - len(worst); more > 0 {
		text += fmt.Sprintf("\n• and %d more", more)
	}
	m.Text = text
	if over {
		m.State = s.state()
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
	m.Facts = append(m.Facts, integration.Fact{Label: sinceLabel, Value: clock(started)})
	if route != "" {
		m.Facts = append(m.Facts, integration.Fact{Label: "Route", Value: route})
	}
	m.Links = t.link("Open the alerts", "alerts")
	return m
}
