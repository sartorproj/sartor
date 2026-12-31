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

// Package messages keeps the messages for chats until they are sent. Nothing in here
// decides who gets one, or what is in it.
package messages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/integration"
)

// Destination is a chat, or a channel in it.
type Destination struct {
	// Integration is the id of an integration for messages.
	Integration string
	// Channel is empty for the one in the settings of the integration.
	Channel string `json:",omitempty"`
}

// Message is what somebody wants to say.
type Message struct {
	// Key stands for what the message is about, such as an alert and a route. Putting
	// another message with the same key changes the one that is there.
	Key string
	// Alert is the id of the alert that it is about, or empty.
	Alert string
	To    Destination
	// Fallback gets the message too when it can't be sent to To for some minutes, or nil.
	Fallback *Destination
	// ReplyTo is the key of the message in whose thread this one belongs, or empty. Chats
	// without threads don't get replies.
	ReplyTo string
	Content integration.Message
}

const (
	maxKey = 400
	// again is before the id of the message that this one follows, because that couldn't be
	// changed.
	again = "#"
	// instead is after the key of what goes to the second destination.
	instead = "/fallback"
)

// ErrKey means that a key can't be used.
var ErrKey = fmt.Errorf("the key of a message must have 1 to %d characters, without %q and %q", maxKey, again, instead)

// stored is what is in the column content.
type stored struct {
	integration.Message
	ReplyTo  string       `json:",omitempty"`
	Fallback *Destination `json:",omitempty"`
}

// Store has the messages in the database.
type Store struct {
	db           *database.DB
	integrations *integration.Set
}

// NewStore returns the messages in db, for the integrations of this server.
func NewStore(db *database.DB, integrations *integration.Set) *Store {
	return &Store{db: db, integrations: integrations}
}

// limits are zero for an integration that isn't set up here.
func (s *Store) limits(id string) (limits integration.MessageLimits, known bool) {
	m, known := integration.Find[integration.Messenger](s.integrations, id)
	if known {
		limits = m.Limits()
	}
	return limits, known
}

// Put adds a message in tx, or changes the one with the same key. It is sent once tx is
// committed.
//
// Where a message can be changed after it was sent, that happens. Elsewhere there is
// another one, but only if the state is another one, such as resolved after firing.
// Putting the same again does nothing, also after it failed.
func (s *Store) Put(ctx context.Context, tx pgx.Tx, m Message) error {
	for _, key := range []string{m.Key, m.ReplyTo} {
		if len(key) > maxKey || strings.Contains(key, again) || strings.HasSuffix(key, instead) {
			return ErrKey
		}
	}
	if m.Key == "" {
		return ErrKey
	}
	if err := s.put(ctx, tx, m); err != nil || m.Fallback == nil {
		return err
	}
	// Who got the message there also has to learn how it went on.
	var there bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM messages WHERE key = $1)", m.Key+instead).Scan(&there); err != nil || !there {
		return err
	}
	return s.put(ctx, tx, m.second())
}

// second returns the message for the second destination.
func (m Message) second() Message {
	m.Key, m.To, m.Fallback = m.Key+instead, *m.Fallback, nil
	if m.ReplyTo != "" {
		m.ReplyTo += instead
	}
	return m
}

func (m Message) content() (string, error) {
	m.Content.Key = m.Key
	content, err := json.Marshal(stored{Message: m.Content, ReplyTo: m.ReplyTo, Fallback: m.Fallback})
	if err != nil {
		return "", err
	}
	// PostgreSQL has no such character.
	return strings.ReplaceAll(string(content), `\u0000`, ""), nil
}

func (s *Store) put(ctx context.Context, tx pgx.Tx, m Message) error {
	limits, known := s.limits(m.To.Integration)
	if m.ReplyTo != "" && known && !limits.CanThread {
		return nil
	}
	content, err := m.content()
	if err != nil {
		return err
	}
	added, err := insert(ctx, tx, m.Key, m, content)
	if err != nil || added {
		return err
	}
	if err := lock(ctx, tx, m.Key); err != nil {
		return err
	}
	var last struct {
		id                     int64
		state                  string
		sent, same, sameStatus bool
	}
	// The content of others has another key in it, so that isn't compared.
	err = tx.QueryRow(ctx, `SELECT id, state, sent_at IS NOT NULL, content - 'Key' = $2::jsonb - 'Key', content->>'State' = $2::jsonb->>'State'
		FROM messages WHERE key = $1 OR starts_with(key, $1 || '#') ORDER BY id DESC LIMIT 1 FOR UPDATE`, m.Key, content).
		Scan(&last.id, &last.state, &last.sent, &last.same, &last.sameStatus)
	switch {
	case err != nil:
		return err
	case last.same:
		return nil
	case last.sent && !limits.CanUpdate:
		if last.sameStatus {
			return nil
		}
		_, err = insert(ctx, tx, fmt.Sprintf("%s%s%d", m.Key, again, last.id), m, content)
		return err
	case last.state == Pending:
		// The attempts go on as planned.
		_, err = tx.Exec(ctx, "UPDATE messages SET content = $2 WHERE id = $1", last.id, content)
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE messages SET content = $2, state = 'pending', attempts = 0, next_attempt_at = now(), finished_at = NULL,
		error_code = '', error = '' WHERE id = $1`, last.id, content)
	return err
}

// lock makes others who change a message with the same key wait. It has to come before any
// other lock, or two could wait for each other.
func lock(ctx context.Context, tx pgx.Tx, key string) error {
	_, err := tx.Exec(ctx, "SELECT FROM messages WHERE key = $1 FOR UPDATE", firstKey(key))
	return err
}

// firstKey returns the key that a message was put with.
func firstKey(key string) string {
	first, _, _ := strings.Cut(key, again)
	return first
}

func insert(ctx context.Context, tx pgx.Tx, key string, m Message, content string) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO messages (key, alert_id, integration, destination, content)
		VALUES ($1, NULLIF($2, ''), $3, $4, $5) ON CONFLICT (key) DO NOTHING`, key, m.Alert, m.To.Integration, m.To.Channel, content)
	return err == nil && tag.RowsAffected() > 0, err
}

// The states of a message.
const (
	Pending = "pending"
	Sent    = "sent"
	Failed  = "failed"
)

// Status is what became of a message.
type Status struct {
	ID       int64
	To       Destination
	Alert    string
	Title    string
	State    string
	Attempts int
	// Error is what went wrong with the last attempt.
	Error         string
	CreatedAt     time.Time
	NextAttemptAt *time.Time
	// SentAt is when it was sent first. It can have been changed since.
	SentAt     *time.Time
	FinishedAt *time.Time
}

// Query says which messages to list. What is empty doesn't matter.
type Query struct {
	Integration, Alert, State string
	// Keys are those that the messages were put with, or nil for all.
	Keys []string
	// Before is the id of the last message of the page before, or 0.
	Before int64
	Limit  int
}

// List returns messages, the newest first.
func (s *Store) List(ctx context.Context, q Query) (list []Status, err error) {
	if q.Limit <= 0 {
		return nil, errors.New("a limit is needed")
	}
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var m Status
		if err := rows.Scan(&m.ID, &m.To.Integration, &m.To.Channel, &m.Alert, &m.Title, &m.State, &m.Attempts, &m.Error,
			&m.CreatedAt, &m.NextAttemptAt, &m.SentAt, &m.FinishedAt); err != nil {
			return err
		}
		list = append(list, m)
		return nil
	}, `SELECT id, integration, destination, coalesce(alert_id, ''), coalesce(content->>'Title', ''), state, attempts, error,
			created_at, CASE WHEN state = 'pending' THEN next_attempt_at END, sent_at, finished_at
		FROM messages
		WHERE ($1 = '' OR integration = $1) AND ($2 = '' OR alert_id = $2) AND ($3 = '' OR state = $3) AND ($4 = 0 OR id < $4)
			AND ($6::text[] IS NULL OR key = ANY ($6))
		ORDER BY id DESC LIMIT $5`, q.Integration, q.Alert, q.State, q.Before, q.Limit, q.Keys)
	return list, err
}
