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

package signin

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/jobs"
	"github.com/sartorproj/sartor/internal/token"
)

const (
	sessionPrefix = "sartor_session_"
	tokenPrefix   = "sartor_pat_"
	// usedPeriod is how exact the time of the last use of a token is.
	usedPeriod = 5 * time.Minute
	// recoveryPeriod is how long a session with the recovery key lasts.
	recoveryPeriod = time.Hour
	// maxAttempts is how many wrong recovery keys within attemptPeriod are told that they are wrong.
	maxAttempts   = 5
	attemptPeriod = time.Minute
	pruneEvery    = time.Hour

	// MaxTokens is how many personal tokens somebody can have at once.
	MaxTokens = 20
	// DefaultTokenDays and MaxTokenDays are how long they are valid.
	DefaultTokenDays, MaxTokenDays = 30, 90
	maxTokenName                   = 100
)

// The credentials of an Identity.
const (
	CredentialSession  = "session"
	CredentialToken    = "personalToken"
	CredentialRecovery = "recovery"
	// CredentialIDPToken is a token that a client got from the identity provider.
	CredentialIDPToken = "idpToken"
)

// detailProvider is the identity provider in the details of an event.
const detailProvider = "provider"

// NoMatchingRule is why somebody with groups has no rights.
const NoMatchingRule = "no_matching_rule"

// SyncNeeded is why somebody has no rights after a restore, until their identity provider sends the members
// of its groups again.
const SyncNeeded = "sync_needed"

// Errors of a sign-in, a session or a token that can't be used.
var (
	ErrSession     = errors.New("the session has ended")
	ErrToken       = errors.New("this personal token doesn't exist, was revoked or has expired")
	ErrAbsent      = errors.New("this personal token works again after its owner has signed in with a browser")
	ErrNotFound    = errors.New("there is no such person or token")
	ErrTooMany     = fmt.Errorf("nobody can have more than %d personal tokens at once", MaxTokens)
	ErrNoRecovery  = errors.New("this server has no recovery key")
	ErrRecoveryKey = errors.New("this is not the recovery key")
	ErrAttempts    = errors.New("too many wrong recovery keys. Wait for a minute")
)

// InvalidError is why a token can't be like this.
type InvalidError struct{ message string }

func (e *InvalidError) Error() string { return e.message }

// Identity is somebody with a session or a token. A token of the identity provider has no CredentialID.
type Identity struct {
	// User is nil for the recovery key.
	User         *User
	Credential   string
	CredentialID string
	ExpiresAt    time.Time
	Grants       []access.Grant
	// NoAccess is why Grants is empty.
	NoAccess string
	// SyncNeeded tells that nobody of their identity provider has rights from groups since a restore.
	SyncNeeded bool
	// issued is when the identity provider made its token.
	issued time.Time
}

// FromBrowser tells whether it is a session, which a browser sends on its own.
func (i *Identity) FromBrowser() bool {
	return i.Credential == CredentialSession || i.Credential == CredentialRecovery
}

// Actor returns who it is for the audit log.
func (i *Identity) Actor() actor.Actor {
	if i.User == nil {
		return actor.Actor{Kind: actor.Recovery, Name: "Recovery key", CredentialID: i.CredentialID}
	}
	return actor.Actor{Kind: actor.Person, ID: i.User.ID, Name: i.User.Name, CredentialID: i.CredentialID}
}

// identity returns who p is with this credential, or false like grants.
func (s *settings) identity(p *person, credential, id string, expires time.Time) (*Identity, bool) {
	grants, ok := s.grants(p)
	if !ok {
		return nil, false
	}
	i := &Identity{User: &p.User, Credential: credential, CredentialID: id, ExpiresAt: expires, Grants: grants, SyncNeeded: p.syncNeeded}
	if len(i.Grants) == 0 {
		i.NoAccess = NoMatchingRule
		if p.groupsProblem != "" {
			i.NoAccess = p.groupsProblem
		}
		if p.syncNeeded {
			i.NoAccess = SyncNeeded
		}
	}
	return i, true
}

// Session returns who has the session with this secret, or ErrSession.
func (s *Service) Session(ctx context.Context, secret string) (*Identity, error) {
	id, ok := token.ID(sessionPrefix, secret)
	if !ok {
		return nil, ErrSession
	}
	var (
		p       person
		hash    []byte
		expires time.Time
		ended   = true
	)
	err := s.db.Query(ctx, func(rows pgx.Rows) error {
		return rows.Scan(append(p.fields(), &hash, &expires, &ended)...)
	}, "SELECT "+personColumns+", c.secret_hash, c.expires_at, c.expires_at <= now() FROM sessions c JOIN users u ON u.id = c.user_id WHERE c.id = $1", id)
	switch {
	case err != nil:
		return nil, err
	case hash == nil:
		return s.recovered(ctx, id, secret)
	case ended || !token.Matches(secret, hash):
		return nil, ErrSession
	}
	if i, ok := s.current.Load().identity(&p, CredentialSession, id, expires); ok {
		return i, nil
	}
	return nil, ErrSession
}

// recovered is Session for one from the recovery key. It ends with that key.
func (s *Service) recovered(ctx context.Context, id, secret string) (*Identity, error) {
	var (
		hash, from []byte
		expires    time.Time
	)
	err := s.db.Query(ctx, func(rows pgx.Rows) error {
		return rows.Scan(&hash, &from, &expires)
	}, "SELECT secret_hash, recovery_key_hash, expires_at FROM sessions WHERE id = $1 AND user_id IS NULL AND expires_at > now()", id)
	if err != nil {
		return nil, err
	}
	key, err := readRecoveryKey(s.dir)
	if err != nil || key == nil || !token.Matches(secret, hash) || !token.Matches(string(key), from) {
		return nil, ErrSession
	}
	return &Identity{
		Credential: CredentialRecovery, CredentialID: id, ExpiresAt: expires, Grants: []access.Grant{{Role: access.Admin}},
	}, nil
}

// Check returns what checks in a transaction that i still has its session or token, and keeps that so
// until the transaction ends.
func (s *Service) Check(i *Identity) func(context.Context, pgx.Tx) error {
	query, args, ended := "SELECT coalesce(recovery_key_hash, '') FROM sessions WHERE id = $1 AND expires_at > now() FOR KEY SHARE", []any{i.CredentialID}, ErrSession
	switch i.Credential {
	case CredentialToken:
		query, ended = "SELECT ''::bytea FROM personal_tokens WHERE id = $1 AND expires_at > now() FOR KEY SHARE", ErrToken
	case CredentialIDPToken:
		query = "SELECT ''::bytea FROM users u WHERE id = $1 AND deleted_at IS NULL AND active AND NOT " + endedSince("$2") + " FOR SHARE"
		args, ended = []any{i.User.ID, i.issued}, unusable("everything of its owner was ended after it was issued")
	}
	return func(ctx context.Context, tx pgx.Tx) error {
		var from []byte
		err := tx.QueryRow(ctx, query, args...).Scan(&from)
		if errors.Is(err, pgx.ErrNoRows) {
			return ended
		}
		if err != nil || i.Credential != CredentialRecovery {
			return err
		}
		if key, err := readRecoveryKey(s.dir); err != nil || key == nil || !token.Matches(string(key), from) {
			return ended
		}
		return nil
	}
}

// Issued tells whether text looks like a personal token.
func Issued(text string) bool { return strings.HasPrefix(text, tokenPrefix) }

// PersonalToken returns whose personal token this is, or ErrToken or ErrAbsent.
func (s *Service) PersonalToken(ctx context.Context, secret string) (*Identity, error) {
	id, ok := token.ID(tokenPrefix, secret)
	if !ok {
		return nil, ErrToken
	}
	var (
		p                        person
		hash                     []byte
		expires                  time.Time
		allowed                  string
		ended, absent, recordUse bool
		current                  = s.current.Load()
	)
	err := s.db.Query(ctx, func(rows pgx.Rows) error {
		return rows.Scan(append(p.fields(), &hash, &allowed, &expires, &ended, &absent, &recordUse)...)
	}, "SELECT "+personColumns+`, c.secret_hash, c.access, c.expires_at, c.expires_at <= now(), coalesce(u.last_sign_in_at < now() - $2::interval, true),
			c.last_used_at IS NULL OR c.last_used_at < now() - $3::interval
		FROM personal_tokens c JOIN users u ON u.id = c.user_id WHERE c.id = $1`, id, time.Duration(current.PersonalTokens.MaxAbsence), usedPeriod)
	if err != nil {
		return nil, err
	}
	i, configured := current.identity(&p, CredentialToken, id, expires)
	switch {
	case !token.Matches(secret, hash), ended, !configured:
		return nil, ErrToken
	case absent:
		return nil, ErrAbsent
	}
	if allowed != AccessWrite {
		for n := range i.Grants {
			i.Grants[n].Role = i.Grants[n].Role.Capped(access.Viewer)
		}
	}
	if recordUse {
		// It is only informative, so a failure is not a reason to refuse the request.
		_, _ = s.db.Exec(ctx, "UPDATE personal_tokens SET last_used_at = now() WHERE id = $1", id)
	}
	return i, nil
}

// begin saves who has signed in, with a new session instead of the one with the secret old.
func (s *Service) begin(ctx context.Context, c *settings, p *provider, who profile, old string) (secret string, err error) {
	secret, id := token.New(sessionPrefix)
	idToken, err := c.sealIDToken(id, who.idToken)
	if err != nil {
		return "", err
	}
	// The session lasts at most as long as the settings say, and no longer than the identity
	// provider allows.
	lasts := time.Duration(c.Session.MaxAge)
	if !who.sessionUntil.IsZero() {
		if d := who.sessionUntil.Sub(s.now()); d < lasts {
			lasts = d
		}
	}
	if lasts <= 0 {
		return "", errSessionOver
	}
	// The old session ends here, so nothing depends on it.
	err = s.db.InTx(database.WithCheck(ctx, nil), func(tx pgx.Tx) error {
		user, first, err := arrived(ctx, tx, p, &who)
		if err != nil {
			return err
		}
		// Whoever ends sessions also locks the person first.
		if err := forget(ctx, tx, old); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO sessions (id, secret_hash, user_id, expires_at, id_token) VALUES ($1, $2, $3, now() + $4::interval, $5)",
			id, token.Hash(secret), user, lasts, idToken); err != nil {
			return err
		}
		details := map[string]any{detailProvider: p.ID, "groups": len(who.groups)}
		if first {
			details["first"] = true
		}
		if who.groupsProblem != "" {
			details["groupsProblem"] = who.groupsProblem
		}
		return audit.Record(ctx, tx, audit.Event{
			Actor:  actor.Actor{Kind: actor.Person, ID: user, Name: who.name, CredentialID: id, Origin: actor.OriginUI},
			Action: audit.SessionCreate, Object: audit.Object{Type: audit.TypeSession, ID: id, Name: who.name}, Details: details,
		})
	})
	return secret, err
}

// forget removes the session with this secret, which a new one replaces.
func forget(ctx context.Context, tx pgx.Tx, secret string) error {
	id, ok := token.ID(sessionPrefix, secret)
	if !ok {
		return nil
	}
	_, err := tx.Exec(ctx, "DELETE FROM sessions WHERE id = $1 AND secret_hash = $2", id, token.Hash(secret))
	return err
}

// end ends the session of i, and returns the ID token that was kept with it.
func (s *Service) end(ctx context.Context, i *Identity) (idToken []byte, err error) {
	err = s.db.InTx(database.WithCheck(ctx, nil), func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, "DELETE FROM sessions WHERE id = $1 RETURNING id_token", i.CredentialID).Scan(&idToken)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			Action: audit.SessionEnd, Object: audit.Object{Type: audit.TypeSession, ID: i.CredentialID, Name: i.Actor().Name},
		})
	})
	return idToken, err
}

// recover begins a session if key is the recovery key.
func (s *Service) recover(ctx context.Context, key, old string) (secret string, err error) {
	// The old session ends here, so nothing depends on it.
	ctx = database.WithCheck(ctx, nil)
	want, err := readRecoveryKey(s.dir)
	if err != nil || want == nil {
		// reload logs what is wrong with the key.
		return "", ErrNoRecovery
	}
	if !token.Matches(key, token.Hash(string(want))) {
		return "", s.wrongKey(ctx)
	}
	secret, id := token.New(sessionPrefix)
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		if err := forget(ctx, tx, old); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO sessions (id, secret_hash, recovery_key_hash, expires_at) VALUES ($1, $2, $3, now() + $4::interval)",
			id, token.Hash(secret), token.Hash(string(want)), recoveryPeriod); err != nil {
			return err
		}
		by := (&Identity{CredentialID: id}).Actor()
		by.Origin = actor.OriginUI
		return audit.Record(ctx, tx, audit.Event{Actor: by, Action: audit.SessionRecover, Object: audit.Object{Type: audit.TypeSession, ID: id, Name: by.Name}})
	})
	return secret, err
}

// wrongKey counts an attempt with a wrong recovery key, for all servers together, and returns why it is refused.
func (s *Service) wrongKey(ctx context.Context) error {
	refused := ErrRecoveryKey
	err := s.db.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "LOCK TABLE recovery_attempts IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		var before int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM recovery_attempts WHERE at > now() - $1::interval AND at <= now()", attemptPeriod).Scan(&before); err != nil {
			return err
		}
		if before >= maxAttempts {
			refused = ErrAttempts
			return nil
		}
		_, err := tx.Exec(ctx, "INSERT INTO recovery_attempts DEFAULT VALUES")
		return err
	})
	return cmp.Or(err, refused)
}

// What a token can do.
const (
	AccessRead  = "read"
	AccessWrite = "write"
)

// Token is a personal token without its secret.
type Token struct {
	ID, Name, Access     string
	CreatedAt, ExpiresAt time.Time
	LastUsedAt           *time.Time
}

const tokenColumns = "id, name, access, created_at, expires_at, last_used_at"

func (t *Token) fields() []any {
	return []any{&t.ID, &t.Name, &t.Access, &t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt}
}

// Tokens returns the tokens of somebody that haven't expired, the newest first.
func (s *Service) Tokens(ctx context.Context, user string) (list []Token, err error) {
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var t Token
		err := rows.Scan(t.fields()...)
		list = append(list, t)
		return err
	}, "SELECT "+tokenColumns+" FROM personal_tokens WHERE user_id = $1 AND expires_at > now() ORDER BY created_at DESC, id", user)
	return list, err
}

// CreateToken makes a token for somebody. The secret can't be read again.
func (s *Service) CreateToken(ctx context.Context, user, name, allowed string, days int) (secret string, t Token, err error) {
	switch {
	case strings.TrimSpace(name) == "" || utf8.RuneCountInString(name) > maxTokenName || !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl):
		return "", t, &InvalidError{fmt.Sprintf("name has from 1 to %d characters, and no control characters", maxTokenName)}
	case allowed != AccessRead && allowed != AccessWrite:
		return "", t, &InvalidError{"access must be read or write"}
	case days < 1 || days > MaxTokenDays:
		return "", t, &InvalidError{fmt.Sprintf("expiresInDays must be from 1 to %d", MaxTokenDays)}
	}
	secret, id := token.New(tokenPrefix)
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		// The lock is for the number of tokens.
		tag, err := tx.Exec(ctx, "SELECT FROM users WHERE id = $1 AND deleted_at IS NULL FOR NO KEY UPDATE", user)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		// Whoever ends the session after this also ends the token.
		if err := database.CheckIn(ctx, tx); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM personal_tokens WHERE user_id = $1 AND expires_at > now()", user).Scan(&count); err != nil {
			return err
		}
		if count >= MaxTokens {
			return ErrTooMany
		}
		if err := tx.QueryRow(ctx, `INSERT INTO personal_tokens (id, secret_hash, user_id, name, access, expires_at)
			VALUES ($1, $2, $3, $4, $5, now() + $6::interval) RETURNING `+tokenColumns,
			id, token.Hash(secret), user, name, allowed, time.Duration(days)*day).Scan(t.fields()...); err != nil {
			return err
		}
		return audit.Record(ctx, tx, t.event(audit.PersonalTokenCreate))
	})
	if err != nil {
		return "", Token{}, err
	}
	return secret, t, nil
}

func (t *Token) event(action audit.Action) audit.Event {
	return audit.Event{
		Action: action, Object: audit.Object{Type: audit.TypePersonalToken, ID: t.ID, Name: t.Name},
		Details: map[string]any{"access": t.Access, "expiresAt": t.ExpiresAt.UTC()},
	}
}

// RevokeToken removes a token of somebody, or returns ErrNotFound when they have no such token.
func (s *Service) RevokeToken(ctx context.Context, user, id string) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		// First, because whoever ends sessions locks them before the tokens.
		if err := database.CheckIn(ctx, tx); err != nil {
			return err
		}
		var t Token
		err := tx.QueryRow(ctx, "DELETE FROM personal_tokens WHERE id = $1 AND user_id = $2 RETURNING "+tokenColumns, id, user).Scan(t.fields()...)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, t.event(audit.PersonalTokenRevoke))
	})
}

// UserPosition is a place in the list of Users.
type UserPosition struct {
	Name string `json:"n"`
	ID   string `json:"id"`
}

// Users returns at most limit people after that one, by name, whose name, user name or email has
// search in it. scope has to be everything, because people aren't in a cluster.
func (s *Service) Users(ctx context.Context, scope access.Scope, search string, after *UserPosition, limit int) (list []User, err error) {
	if !scope.All() {
		return nil, nil
	}
	var last UserPosition
	if after != nil {
		last = *after
	}
	current := s.current.Load()
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var p person
		err := rows.Scan(append(p.userFields(), &p.members, &p.Sessions, &p.Tokens)...)
		current.settle(&p)
		list = append(list, p.User)
		return err
	}, "SELECT "+userColumns+", "+memberColumn+`,
			(SELECT count(*) FROM sessions c WHERE c.user_id = u.id AND c.expires_at > now()),
			(SELECT count(*) FROM personal_tokens c WHERE c.user_id = u.id AND c.expires_at > now())
		FROM users u
		WHERE u.deleted_at IS NULL AND ($1 OR (u.name COLLATE "C", u.id) > ($2, $3))
			AND ($4 = '' OR strpos(lower(u.name), lower($4)) > 0 OR strpos(lower(u.user_name), lower($4)) > 0 OR strpos(lower(u.email), lower($4)) > 0)
		ORDER BY u.name COLLATE "C", u.id LIMIT $5`, after == nil, last.Name, last.ID, search, limit)
	return list, err
}

// EndUser ends all sessions and personal tokens of somebody.
func (s *Service) EndUser(ctx context.Context, scope access.Scope, user string) error {
	if !scope.All() {
		return ErrNotFound
	}
	return s.db.InTx(database.WithCheck(ctx, nil), func(tx pgx.Tx) error {
		// The lock is for a token that somebody creates at the same time. Two people who end each
		// other's sessions are both locked in the same order, so only the first of them can.
		rows, err := tx.Query(ctx, "SELECT id, name FROM users WHERE id = ANY($1) AND deleted_at IS NULL ORDER BY id FOR NO KEY UPDATE",
			[]string{user, actor.From(ctx).ID})
		if err != nil {
			return err
		}
		var name, id, someone string
		found := false
		if _, err := pgx.ForEachRow(rows, []any{&id, &someone}, func() error {
			if id == user {
				name, found = someone, true
			}
			return nil
		}); err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		// Before anything ends, because it can be what the caller has.
		if err := database.CheckIn(ctx, tx); err != nil {
			return err
		}
		ended, err := endCredentials(ctx, tx, user)
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			Action: audit.UserEndSessions, Object: audit.Object{Type: audit.TypeUser, ID: user, Name: name}, Details: ended,
		})
	})
}

const whyRestored = "The database was restored from a backup"

const (
	// setRestored says in sign_in that a restore is handled now. $1 is thisTable.
	setRestored = "restored_at = clock_timestamp(), restored_in = $1"
	// restoreHandled is whether restored_at was written after the last restore, and isn't from the
	// backup. A copy of the files, such as a snapshot of the volume, has the same table, but PostgreSQL had to start
	// with it.
	restoreHandled = "(restored_in = $1 AND restored_at > pg_postmaster_start_time())"
)

// thisTable names the table sign_in, which is another one after pg_restore, also into the same database.
// Two new PostgreSQL servers can give the same numbers to both, so it has the server too, if this user may
// read that. PostgreSQL checks the right for all of a statement, also for what it wouldn't run, so that is
// a statement of its own.
func thisTable(ctx context.Context, tx pgx.Tx) (table string, err error) {
	var allowed bool
	err = tx.QueryRow(ctx, `SELECT has_function_privilege('pg_catalog.pg_control_system()', 'EXECUTE'),
		(SELECT oid::text FROM pg_database WHERE datname = current_database()) || '.' || 'sign_in'::regclass::oid`).Scan(&allowed, &table)
	if err != nil || !allowed {
		return table, err
	}
	var server string
	err = tx.QueryRow(ctx, "SELECT system_identifier::text FROM pg_catalog.pg_control_system()").Scan(&server)
	return server + "." + table, err
}

// EndAll ends all sessions and personal tokens, and returns how many there were. restored tells
// that the database was restored from a backup. Then nobody is in a group from SCIM any more until the
// identity provider sends it again, and no agent that notices such a restore later ends the sessions
// once more.
func EndAll(ctx context.Context, db *database.DB, by actor.Actor, restored bool) (sessions, tokens int64, err error) {
	sessions, tokens, _, err = end(ctx, db, by, restored, true)
	return sessions, tokens, err
}

// EndAllRestored is EndAll after a restore, but leaves the groups alone if this restore was handled
// already, by an agent that noticed it or by this command. handled is then when that was. If the
// database can't tell which restore that was, it counts as another one.
func EndAllRestored(ctx context.Context, db *database.DB, by actor.Actor) (sessions, tokens int64, handled *time.Time, err error) {
	return end(ctx, db, by, true, false)
}

func end(ctx context.Context, db *database.DB, by actor.Actor, restored, force bool) (sessions, tokens int64, handled *time.Time, err error) {
	err = db.InTx(ctx, func(tx pgx.Tx) (err error) {
		if err := lockAll(ctx, tx); err != nil {
			return err
		}
		ctx := actor.Into(ctx, by)
		if !restored {
			sessions, tokens, err = endAll(ctx, tx, map[string]any{})
			return err
		}
		table, err := thisTable(ctx, tx)
		if err != nil {
			return err
		}
		if !force {
			if err := tx.QueryRow(ctx, "SELECT CASE WHEN "+restoreHandled+" THEN restored_at END FROM sign_in", table).Scan(&handled); err != nil {
				return err
			}
		}
		details := map[string]any{"why": whyRestored}
		if sessions, tokens, err = endAll(ctx, tx, maps.Clone(details)); err != nil || handled != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE sign_in SET "+setRestored, table); err != nil {
			return err
		}
		return removeMembers(ctx, tx, details)
	})
	return sessions, tokens, handled, err
}

// EndRestored is EndAll after the agent of cluster has proved that the database was restored
// from a backup: it has something that the database gave it at the time issued and has lost.
// The backup can have sessions and tokens that were ended since, and groups with people who have
// left. It does nothing if a restore was noticed since then. If only the sessions were ended since,
// only the groups lose their members, and it returns false too.
func EndRestored(ctx context.Context, tx pgx.Tx, cluster string, issued time.Time) (bool, error) {
	if err := lockAll(ctx, tx); err != nil {
		return false, err
	}
	table, err := thisTable(ctx, tx)
	if err != nil {
		return false, err
	}
	var already bool
	err = tx.QueryRow(ctx, `UPDATE sign_in SET `+setRestored+` WHERE restored_at IS NULL OR restored_at < $2
		RETURNING coalesce(ended_at >= $2, false)`, table, issued).Scan(&already)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	details := map[string]any{"why": whyRestored, "noticedBy": cluster}
	if !already {
		if _, _, err := endAll(ctx, tx, maps.Clone(details)); err != nil {
			return false, err
		}
	}
	return !already, removeMembers(ctx, tx, details)
}

// removeMembers takes everybody out of all groups from SCIM. An identity provider often sends only
// what changes, so it doesn't say who has left since the backup. The sessions have to end before,
// because the events lock webhooks.
func removeMembers(ctx context.Context, tx pgx.Tx, details map[string]any) error {
	rows, err := tx.Query(ctx, `WITH gone AS (DELETE FROM scim_group_members m USING scim_groups g WHERE g.id = m.group_id RETURNING g.provider)
		SELECT provider, count(*) FROM gone GROUP BY provider ORDER BY provider`)
	if err != nil {
		return err
	}
	type removed struct {
		Provider string
		Members  int64
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[removed])
	if err != nil {
		return err
	}
	for _, r := range list {
		e := audit.Event{Action: audit.SCIMRemoveMembers, Object: audit.Object{Type: audit.TypeSCIMProvider, ID: r.Provider}, Details: maps.Clone(details)}
		e.Details["members"] = r.Members
		if err := audit.Record(ctx, tx, e); err != nil {
			return err
		}
	}
	return nil
}

// lockAll waits for whoever ends the sessions of one person, creates a token, changes the members of a
// group or asks for somebody's rights, all of whom lock people first.
func lockAll(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "LOCK TABLE users IN EXCLUSIVE MODE")
	return err
}

// endAll is all that ends when everybody has to sign in again, also when there are no sessions. It adds
// to details how many there were.
func endAll(ctx context.Context, tx pgx.Tx, details map[string]any) (sessions, tokens int64, err error) {
	if _, err := tx.Exec(ctx, "UPDATE sign_in SET ended_at = clock_timestamp()"); err != nil {
		return 0, 0, err
	}
	// Approvals can come from a session that shouldn't be there, or from a backup.
	if _, err := tx.Exec(ctx, "UPDATE sign_in SET approvals_ended_at = clock_timestamp()"); err != nil {
		return 0, 0, err
	}
	ended, err := tx.Exec(ctx, "DELETE FROM sessions")
	if err != nil {
		return 0, 0, err
	}
	revoked, err := tx.Exec(ctx, "DELETE FROM personal_tokens")
	if err != nil {
		return 0, 0, err
	}
	sessions, tokens = ended.RowsAffected(), revoked.RowsAffected()
	if sessions+tokens == 0 {
		return 0, 0, nil
	}
	details["sessions"], details["personalTokens"] = sessions, tokens
	return sessions, tokens, audit.Record(ctx, tx, audit.Event{Action: audit.SessionEndAll, Object: audit.Object{Type: audit.TypeSession}, Details: details})
}

// Prune returns the job that deletes what has expired.
func Prune() jobs.Kind {
	return jobs.Kind{Name: "prune-sign-in", Every: pruneEvery, Timeout: 5 * time.Minute, Run: func(ctx context.Context, lease *jobs.Lease) error {
		return lease.InTx(ctx, func(tx pgx.Tx) error {
			for _, statement := range []string{
				"DELETE FROM sessions WHERE expires_at <= now()",
				"DELETE FROM personal_tokens WHERE expires_at <= now()",
				"DELETE FROM recovery_attempts WHERE at < now() - interval '1 hour'",
				"DELETE FROM saml_replay WHERE expires_at <= now()",
			} {
				if _, err := tx.Exec(ctx, statement); err != nil {
					return err
				}
			}
			return nil
		})
	}}
}
