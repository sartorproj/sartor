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

// Package webhook sends the events of the audit log to URLs that admins choose.
// Every event is sent at least once, signed as in https://www.standardwebhooks.com.
package webhook

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
)

// MaxWebhooks is how many there can be.
const MaxWebhooks = 100

// What can go wrong with a webhook besides an InvalidError.
var (
	ErrNotFound = errors.New("there is no such webhook")
	ErrNoKey    = errors.New(KeyVariable + " is not set, so the URL and the secret of a webhook can't be encrypted")
	ErrDisabled = errors.New("the webhook is disabled")
	ErrTooMany  = fmt.Errorf("there can't be more than %d webhooks", MaxWebhooks)
	ErrRevision = errors.New("the webhook isn't what it was when it was read")
	// ErrOtherClusters means that a webhook with the name exists, but is about
	// clusters that the caller has nothing to do with.
	ErrOtherClusters = errors.New("a webhook with this name exists already, for other clusters")
)

// InvalidError is a setting that can't be used. It never quotes the URL or the
// secret.
type InvalidError struct{ message string }

func (e *InvalidError) Error() string { return e.message }

func invalidf(format string, args ...any) error {
	return &InvalidError{message: fmt.Sprintf(format, args...)}
}

// Webhook is where events are sent to, without the URL and the secret.
type Webhook struct {
	id   int64
	Name string
	// Endpoint is the URL without what follows the host.
	Endpoint string
	// Actions are the only ones that are sent, as actions or groups such as
	// "change.*", or nil for all.
	Actions []string
	// Clusters are the only ones whose events are sent, or nil for all, and for
	// events that aren't in a cluster.
	Clusters []string
	Enabled  bool
	// Revision is another number after every change.
	Revision             int64
	CreatedAt, UpdatedAt time.Time
	CreatedBy            actor.Actor
}

// Settings are what can be changed of a webhook.
type Settings struct {
	// URL and Secret stay as they are when they are nil.
	URL, Secret *string
	Actions     []string
	Clusters    []string
	Enabled     bool
}

// Store has the webhooks in the database.
type Store struct {
	db       *database.DB
	sealer   *Sealer
	networks Networks
}

// NewStore returns the webhooks in db. A nil sealer means that there is no key.
func NewStore(db *database.DB, sealer *Sealer, networks Networks) *Store {
	return &Store{db: db, sealer: sealer, networks: networks}
}

// HasKey tells whether webhooks can be created.
func (s *Store) HasKey() bool { return s.sealer != nil }

const (
	columns = "id, name, endpoint, actions, clusters, enabled, revision, created_at, updated_at, created_by"
)

func (w *Webhook) fields() []any {
	return []any{&w.id, &w.Name, &w.Endpoint, &w.Actions, &w.Clusters, &w.Enabled, &w.Revision, &w.CreatedAt, &w.UpdatedAt, &w.CreatedBy}
}

// within tells whether everything that w sends is in scope.
func (w *Webhook) within(scope access.Scope) bool {
	if len(w.Clusters) == 0 {
		return scope.All()
	}
	return !slices.ContainsFunc(w.Clusters, func(cluster string) bool { return !scope.Includes(cluster, "") })
}

// List returns the webhooks by name. scope is what the caller may see, here and in the
// other methods. A webhook is only for callers who may see everything that it sends.
func (s *Store) List(ctx context.Context, scope access.Scope) (list []Webhook, err error) {
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var w Webhook
		if err := rows.Scan(w.fields()...); err != nil {
			return err
		}
		if w.within(scope) {
			list = append(list, w)
		}
		return nil
	}, "SELECT "+columns+" FROM webhooks ORDER BY name")
	return list, err
}

// Get returns one webhook, or ErrNotFound.
func (s *Store) Get(ctx context.Context, scope access.Scope, name string) (w Webhook, err error) {
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		w, err = get(ctx, tx, scope, name)
		return err
	})
	return w, err
}

func get(ctx context.Context, tx pgx.Tx, scope access.Scope, name string) (w Webhook, err error) {
	err = tx.QueryRow(ctx, "SELECT "+columns+" FROM webhooks WHERE name = $1", name).Scan(w.fields()...)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !w.within(scope) {
		return Webhook{}, ErrNotFound
	}
	return w, err
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (s *Store) check(scope access.Scope, name string, set *Settings) error {
	if !nameRE.MatchString(name) {
		return invalidf("the name must be at most 63 lower case letters, digits and dashes, and start and end with a letter or digit")
	}
	for _, action := range set.Actions {
		if !audit.ValidPattern(action) {
			return invalidf("%q is neither an action nor a group of them such as change.*", action)
		}
	}
	for _, cluster := range set.Clusters {
		if cluster == "" || len(cluster) > 253 || len(set.Clusters) > 1000 {
			return invalidf("clusters must be at most 1000 names of 1 to 253 characters")
		}
		if !scope.Includes(cluster, "") {
			return invalidf("you have no rights for the cluster %q", cluster)
		}
	}
	if !scope.All() && len(set.Clusters) == 0 {
		return invalidf("your rights are limited to some clusters, so the webhook needs clusters too")
	}
	set.Actions, set.Clusters = normal(set.Actions), normal(set.Clusters)
	return nil
}

// normal returns the values sorted and only once, or nil without any.
func normal(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	values = slices.Clone(values)
	slices.Sort(values)
	return slices.Compact(values)
}

// Put creates or changes the webhook with this name. If revision isn't nil, it only
// changes that one. Putting the same again changes nothing.
func (s *Store) Put(
	ctx context.Context, scope access.Scope, name string, revision *int64, set Settings,
) (w Webhook, created bool, err error) {
	if err := s.check(scope, name, &set); err != nil {
		return Webhook{}, false, err
	}
	endpoint := ""
	if set.URL != nil {
		u, err := parseURL(s.networks, *set.URL)
		if err != nil {
			return Webhook{}, false, err
		}
		endpoint = u.Scheme + "://" + u.Host
	}
	if set.Secret != nil {
		if _, err := parseSecret(*set.Secret); err != nil {
			return Webhook{}, false, err
		}
	}
	if s.sealer == nil && (set.URL != nil || set.Secret != nil) {
		return Webhook{}, false, ErrNoKey
	}
	err = s.change(ctx, func(tx pgx.Tx) error {
		old, err := get(ctx, tx, access.Everything(), name)
		if created = errors.Is(err, ErrNotFound); created {
			if revision != nil {
				return ErrRevision
			}
			w, err = s.create(ctx, tx, name, endpoint, set)
			return err
		}
		if err != nil {
			return err
		}
		if _, err := get(ctx, tx, scope, name); errors.Is(err, ErrNotFound) {
			return ErrOtherClusters
		} else if err != nil {
			return err
		}
		if revision != nil && *revision != old.Revision {
			return ErrRevision
		}
		w, err = s.update(ctx, tx, old, endpoint, set)
		return err
	})
	if err != nil {
		return Webhook{}, false, err
	}
	return w, created, nil
}

// change runs fn in a transaction. Those that change webhooks wait for each other,
// so that a name isn't used twice and two never wait for each other's rows.
// Reading and sending go on.
func (s *Store) change(ctx context.Context, fn func(pgx.Tx) error) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		// Whoever ends sessions locks them first, and then the webhooks that get the event.
		if err := database.CheckIn(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "LOCK TABLE webhooks IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		return fn(tx)
	})
}

func (s *Store) create(ctx context.Context, tx pgx.Tx, name, endpoint string, set Settings) (w Webhook, err error) {
	if set.URL == nil || set.Secret == nil {
		return w, invalidf("a new webhook needs a url and a secret")
	}
	var count int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM webhooks").Scan(&count); err != nil {
		return w, err
	}
	if count >= MaxWebhooks {
		return w, ErrTooMany
	}
	err = tx.QueryRow(ctx, `INSERT INTO webhooks (name, endpoint, encrypted_url, encrypted_secret, actions, clusters, enabled, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+columns,
		name, endpoint, encrypt(s.sealer, name, purposeURL, *set.URL), encrypt(s.sealer, name, purposeSecret, *set.Secret),
		set.Actions, set.Clusters, set.Enabled, actor.From(ctx)).Scan(w.fields()...)
	if err != nil {
		return w, err
	}
	return w, audit.Record(ctx, tx, w.event(audit.WebhookCreate, nil))
}

func (s *Store) update(ctx context.Context, tx pgx.Tx, old Webhook, endpoint string, set Settings) (w Webhook, err error) {
	var sealedURL, sealedSecret []byte
	if err := tx.QueryRow(ctx, "SELECT encrypted_url, encrypted_secret FROM webhooks WHERE id = $1", old.id).
		Scan(&sealedURL, &sealedSecret); err != nil {
		return w, err
	}
	var changed []string
	note := func(name string, differs bool) {
		if differs {
			changed = append(changed, name)
		}
	}
	replace := func(purpose string, sealed *[]byte, value *string) {
		if value == nil {
			return
		}
		// What can't be decrypted any more is replaced.
		if before, err := decrypt(s.sealer, old.Name, purpose, *sealed); err != nil || before != *value {
			*sealed = encrypt(s.sealer, old.Name, purpose, *value)
			note(purpose, true)
		}
	}
	replace(purposeURL, &sealedURL, set.URL)
	replace(purposeSecret, &sealedSecret, set.Secret)
	note("actions", !slices.Equal(old.Actions, set.Actions))
	note("clusters", !slices.Equal(old.Clusters, set.Clusters))
	note("enabled", old.Enabled != set.Enabled)
	if len(changed) == 0 {
		return old, nil
	}
	err = tx.QueryRow(ctx, `UPDATE webhooks SET endpoint = $2, encrypted_url = $3, encrypted_secret = $4, actions = $5, clusters = $6,
			enabled = $7, revision = nextval(pg_get_serial_sequence('webhooks', 'revision')), updated_at = now()
		WHERE id = $1 RETURNING `+columns,
		old.id, cmp.Or(endpoint, old.Endpoint), sealedURL, sealedSecret, set.Actions, set.Clusters, set.Enabled).Scan(w.fields()...)
	if err != nil {
		return w, err
	}
	if !w.Enabled {
		if _, err := tx.Exec(ctx, `UPDATE webhook_deliveries SET state = 'failed', finished_at = now(), last_error = 'The webhook was disabled'
			WHERE webhook_id = $1 AND state = 'pending'`, w.id); err != nil {
			return w, err
		}
	}
	e := w.event(audit.WebhookUpdate, changed)
	e.Changes = audit.Compare(old.shown(), w.shown())
	for _, name := range changed {
		if name == purposeURL || name == purposeSecret {
			e.Changes = append(e.Changes, audit.Change{Field: name}) // without its values
		}
	}
	return w, audit.Record(ctx, tx, e)
}

// shown returns the fields that aren't secret.
func (w Webhook) shown() map[string]any {
	fields := map[string]any{"endpoint": w.Endpoint, "enabled": w.Enabled}
	for name, values := range map[string][]string{"actions": w.Actions, "clusters": w.Clusters} {
		if values != nil {
			fields[name] = values
		}
	}
	return fields
}

func (w Webhook) event(action audit.Action, changed []string) audit.Event {
	details := w.shown()
	if changed != nil {
		details["changed"] = changed
	}
	return audit.Event{Action: action, Object: audit.Object{Type: audit.TypeWebhook, Name: w.Name}, Details: details}
}

// Delete removes a webhook and what waits to be sent to it.
func (s *Store) Delete(ctx context.Context, scope access.Scope, name string) error {
	return s.change(ctx, func(tx pgx.Tx) error {
		w, err := get(ctx, tx, scope, name)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM webhooks WHERE id = $1", w.id); err != nil {
			return err
		}
		return audit.Record(ctx, tx, w.event(audit.WebhookDelete, nil))
	})
}

// Test sends an event to one webhook only.
func (s *Store) Test(ctx context.Context, scope access.Scope, name string) (d Delivery, err error) {
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		w, err := get(ctx, tx, scope, name)
		if err != nil {
			return err
		}
		if !w.Enabled {
			return ErrDisabled
		}
		id, err := audit.RecordTest(ctx, tx, w.event(audit.WebhookTest, nil), w.id)
		if err != nil {
			return err
		}
		d = Delivery{ID: id, Action: string(audit.WebhookTest), State: Pending}
		return tx.QueryRow(ctx, "SELECT event_id, created_at, next_attempt_at FROM webhook_deliveries WHERE id = $1", id).
			Scan(&d.EventID, &d.CreatedAt, &d.NextAttemptAt)
	})
	return d, err
}

// The states of a delivery.
const (
	Pending   = "pending"
	Delivered = "delivered"
	Failed    = "failed"
)

// Delivery is an event for a webhook.
type Delivery struct {
	ID int64
	// EventID is what the receiver gets as webhook-id.
	EventID       string
	Action        string
	State         string
	Attempts      int
	CreatedAt     time.Time
	NextAttemptAt *time.Time
	LastAttemptAt *time.Time
	// LastStatus is the HTTP status of the last answer, if there was one.
	LastStatus *int
	LastError  string
	FinishedAt *time.Time
}

// Deliveries returns those of a webhook, the newest first: with this state unless
// it is "", and before the one with the id before unless it is 0.
func (s *Store) Deliveries(
	ctx context.Context, scope access.Scope, name, state string, before int64, limit int,
) (list []Delivery, err error) {
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		w, err := get(ctx, tx, scope, name)
		if err != nil {
			return err
		}
		list, err = deliveries(ctx, tx, w.id, state, before, limit)
		return err
	})
	return list, err
}

func deliveries(ctx context.Context, tx pgx.Tx, webhook int64, state string, before int64, limit int) ([]Delivery, error) {
	rows, err := tx.Query(ctx, `SELECT d.id, d.event_id, e.action, d.state, d.attempts, d.created_at,
			CASE WHEN d.state = 'pending' THEN d.next_attempt_at END, d.last_attempt_at, d.last_status, d.last_error, d.finished_at
		FROM webhook_deliveries d JOIN audit_events e ON e.id = d.event_id
		WHERE d.webhook_id = $1 AND ($2 = '' OR d.state = $2) AND ($3 = 0 OR d.id < $3)
		ORDER BY d.id DESC LIMIT $4`, webhook, state, before, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (d Delivery, err error) {
		err = row.Scan(&d.ID, &d.EventID, &d.Action, &d.State, &d.Attempts, &d.CreatedAt,
			&d.NextAttemptAt, &d.LastAttemptAt, &d.LastStatus, &d.LastError, &d.FinishedAt)
		return d, err
	})
}
