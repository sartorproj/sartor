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
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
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
)

// detailProvider is the identity provider in the details of an event.
const detailProvider = "provider"

// NoMatchingRule is why somebody with groups has no rights.
const NoMatchingRule = "no_matching_rule"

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

// User is a person who has signed in.
type User struct {
	ID, Provider, Name, UserName, Email string
	Groups                              []string
	CreatedAt, LastSignInAt             time.Time
	// Sessions and Tokens are how many can be used. Only Users sets them.
	Sessions, Tokens int
}

// Identity is somebody with a session or a personal token.
type Identity struct {
	// User is nil for the recovery key.
	User         *User
	Credential   string
	CredentialID string
	ExpiresAt    time.Time
	Grants       []access.Grant
	// NoAccess is why Grants is empty.
	NoAccess string
}

// Actor returns who it is for the audit log.
func (i *Identity) Actor() actor.Actor {
	if i.User == nil {
		return actor.Actor{Kind: actor.Recovery, Name: "Recovery key", CredentialID: i.CredentialID}
	}
	return actor.Actor{Kind: actor.Person, ID: i.User.ID, Name: i.User.Name, CredentialID: i.CredentialID}
}

// personColumns are those of a person u, with their rules.
var personColumns = `u.id, u.provider, u.issuer, u.name, u.user_name, u.email, u.groups, u.groups_problem, u.created_at, u.last_sign_in_at,
		(SELECT jsonb_agg(jsonb_build_object('role', r.role, 'clusters', r.clusters, 'namespaces', r.namespaces) ORDER BY r.name)
			FROM access_rules r WHERE ` + rulesOf("u.id", "u.provider", "u.groups") + `)`

// rulesOf is the condition for a rule r that is for a person with this id, provider and groups.
func rulesOf(id, provider, groups string) string {
	return "(r.subject_type = 'person' AND r.subject_id = " + id +
		" OR r.subject_type = 'group' AND r.subject_provider = " + provider + " AND r.subject_id = ANY(" + groups + "))"
}

type person struct {
	User
	issuer, groupsProblem string
	rules                 []access.Grant
}

func (p *person) fields() []any {
	return []any{
		&p.ID, &p.Provider, &p.issuer, &p.Name, &p.UserName, &p.Email, &p.Groups, &p.groupsProblem, &p.CreatedAt, &p.LastSignInAt, &p.rules,
	}
}

// grants returns what p may do, or false when the settings don't have the identity provider any
// more.
func (s *settings) grants(p *person) ([]access.Grant, bool) {
	if !slices.ContainsFunc(s.Providers, func(c ProviderConfig) bool { return c.ID == p.Provider && c.Issuer == p.issuer }) {
		return nil, false
	}
	if p.Provider == s.AdminGroup.Provider && slices.Contains(p.Groups, s.AdminGroup.ID) {
		return append([]access.Grant{{Role: access.Admin}}, p.rules...), true
	}
	return p.rules, true
}

// identity returns who p is with this credential, or false like grants.
func (s *settings) identity(p *person, credential, id string, expires time.Time) (*Identity, bool) {
	grants, ok := s.grants(p)
	if !ok {
		return nil, false
	}
	i := &Identity{User: &p.User, Credential: credential, CredentialID: id, ExpiresAt: expires, Grants: grants}
	if len(i.Grants) == 0 {
		i.NoAccess = NoMatchingRule
		if p.groupsProblem != "" {
			i.NoAccess = p.groupsProblem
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
	table, ended := "sessions", ErrSession
	columns := "coalesce(recovery_key_hash, '')"
	if i.Credential == CredentialToken {
		table, ended, columns = "personal_tokens", ErrToken, "''::bytea"
	}
	return func(ctx context.Context, tx pgx.Tx) error {
		var from []byte
		err := tx.QueryRow(ctx, "SELECT "+columns+" FROM "+table+" WHERE id = $1 AND expires_at > now() FOR KEY SHARE", i.CredentialID).Scan(&from)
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
	}, "SELECT "+personColumns+`, c.secret_hash, c.access, c.expires_at, c.expires_at <= now(), u.last_sign_in_at < now() - $2::interval,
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
	// The old session ends here, so nothing depends on it.
	err = s.db.InTx(database.WithCheck(ctx, nil), func(tx pgx.Tx) error {
		user := "usr_" + strings.ToLower(rand.Text())
		var first bool
		err := tx.QueryRow(ctx, `INSERT INTO users (id, provider, issuer, subject, name, user_name, email, groups, groups_problem)
			VALUES ($1, $2, $3, $4, $5, $6, $7, coalesce($8, '{}'::text[]), $9)
			ON CONFLICT (provider, issuer, subject) DO UPDATE SET name = excluded.name, user_name = excluded.user_name, email = excluded.email,
				groups = excluded.groups, groups_problem = excluded.groups_problem, last_sign_in_at = now()
			RETURNING id, id = $1`,
			user, p.ID, p.Issuer, who.subject, who.name, who.userName, who.email, who.groups, who.groupsProblem).Scan(&user, &first)
		if err != nil {
			return err
		}
		// Whoever ends sessions also locks the person first.
		if err := forget(ctx, tx, old); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO sessions (id, secret_hash, user_id, expires_at, id_token) VALUES ($1, $2, $3, now() + $4::interval, $5)",
			id, token.Hash(secret), user, time.Duration(c.Session.MaxAge), idToken); err != nil {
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
		tag, err := tx.Exec(ctx, "SELECT FROM users WHERE id = $1 FOR UPDATE", user)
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
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var u User
		err := rows.Scan(&u.ID, &u.Provider, &u.Name, &u.UserName, &u.Email, &u.Groups, &u.CreatedAt, &u.LastSignInAt, &u.Sessions, &u.Tokens)
		list = append(list, u)
		return err
	}, `SELECT u.id, u.provider, u.name, u.user_name, u.email, u.groups, u.created_at, u.last_sign_in_at,
			(SELECT count(*) FROM sessions c WHERE c.user_id = u.id AND c.expires_at > now()),
			(SELECT count(*) FROM personal_tokens c WHERE c.user_id = u.id AND c.expires_at > now())
		FROM users u
		WHERE ($1 OR (u.name COLLATE "C", u.id) > ($2, $3))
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
		rows, err := tx.Query(ctx, "SELECT id, name FROM users WHERE id = ANY($1) ORDER BY id FOR UPDATE", []string{user, actor.From(ctx).ID})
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
		sessions, err := deleted(ctx, tx, "DELETE FROM sessions WHERE user_id = $1 RETURNING id", user)
		if err != nil {
			return err
		}
		tokens, err := deleted(ctx, tx, "DELETE FROM personal_tokens WHERE user_id = $1 RETURNING id", user)
		if err != nil {
			return err
		}
		// Somebody can end the session that asks for it.
		if own := actor.From(ctx).CredentialID; !slices.Contains(sessions, own) && !slices.Contains(tokens, own) {
			if err := database.CheckIn(ctx, tx); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, audit.Event{
			Action: audit.UserEndSessions, Object: audit.Object{Type: audit.TypeUser, ID: user, Name: name},
			Details: map[string]any{"sessions": len(sessions), "personalTokens": len(tokens)},
		})
	})
}

func deleted(ctx context.Context, tx pgx.Tx, sql, user string) ([]string, error) {
	rows, err := tx.Query(ctx, sql, user)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// EndAll ends all sessions and personal tokens, and returns how many there were. No
// restore of the database from before it ends them once more.
func EndAll(ctx context.Context, db *database.DB, by actor.Actor) (sessions, tokens int64, err error) {
	err = db.InTx(ctx, func(tx pgx.Tx) (err error) {
		if _, err := tx.Exec(ctx, "UPDATE sign_in SET restored_at = clock_timestamp()"); err != nil {
			return err
		}
		sessions, tokens, err = endAll(actor.Into(ctx, by), tx, map[string]any{})
		return err
	})
	return sessions, tokens, err
}

// EndRestored is EndAll after the agent of cluster has proved that the database was restored
// from a backup: it has something that the database gave it at the time issued and has lost.
// It does nothing, and returns false, if a restore was noticed since then.
func EndRestored(ctx context.Context, tx pgx.Tx, cluster string, issued time.Time) (bool, error) {
	tag, err := tx.Exec(ctx, "UPDATE sign_in SET restored_at = clock_timestamp() WHERE restored_at IS NULL OR restored_at < $1", issued)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	_, _, err = endAll(ctx, tx, map[string]any{"why": "The database was restored from a backup", "noticedBy": cluster})
	return err == nil, err
}

// endAll is all that ends when everybody has to sign in again, also when there are no sessions. It adds
// to details how many there were.
func endAll(ctx context.Context, tx pgx.Tx, details map[string]any) (sessions, tokens int64, err error) {
	// Whoever ends the sessions of one person, or creates a token, has a lock there and finishes first.
	if _, err := tx.Exec(ctx, "LOCK TABLE users IN EXCLUSIVE MODE"); err != nil {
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
			} {
				if _, err := tx.Exec(ctx, statement); err != nil {
					return err
				}
			}
			return nil
		})
	}}
}
