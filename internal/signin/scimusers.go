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
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	scimerrors "github.com/elimity-com/scim/errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sartorproj/sartor/internal/audit"
)

const (
	// maxUserName is how long the user name and the id of a person at the identity provider can be.
	maxUserName = 255
	maxEmails   = 20
	// pgUniqueViolation is the code of PostgreSQL for a value that is already there.
	pgUniqueViolation = "23505"
)

// scimError is an error that the identity provider sees.
func scimError(kind scimerrors.ScimError, format string, args ...any) error {
	kind.Detail = fmt.Sprintf(format, args...)
	return kind
}

func noSuch(id string) error { return scimerrors.ScimErrorResourceNotFound(plain(id, maxPersonName)) }

// scimProfile is what an identity provider sent about a person and gets back.
type scimProfile struct {
	DisplayName string      `json:"displayName,omitempty"`
	Formatted   string      `json:"formatted,omitempty"`
	GivenName   string      `json:"givenName,omitempty"`
	FamilyName  string      `json:"familyName,omitempty"`
	Emails      []scimEmail `json:"emails,omitempty"`
}

type scimEmail struct {
	Value   string `json:"value"`
	Type    string `json:"type,omitempty"`
	Primary bool   `json:"primary,omitempty"`
}

// scimUser is a person as the identity provider sees them.
type scimUser struct {
	ID, UserName, ExternalID string
	Active                   bool
	scimProfile
	CreatedAt, UpdatedAt time.Time
}

const scimUserColumns = "id, user_name, subject, active, scim_profile, created_at, updated_at"

func (u *scimUser) fields() []any {
	return []any{&u.ID, &u.UserName, &u.ExternalID, &u.Active, &u.scimProfile, &u.CreatedAt, &u.UpdatedAt}
}

// name returns what Sartor calls the person.
func (u *scimUser) name() string {
	for _, name := range []string{u.DisplayName, u.Formatted, u.GivenName + " " + u.FamilyName} {
		if name = plain(name, maxPersonName); name != "" {
			return name
		}
	}
	return plain(u.UserName, maxPersonName)
}

func (u *scimUser) email() string {
	i := max(slices.IndexFunc(u.Emails, func(e scimEmail) bool { return e.Primary }), 0)
	if i >= len(u.Emails) {
		return ""
	}
	return u.Emails[i].Value
}

func (u *scimUser) check() error {
	switch {
	case u.ExternalID == "":
		return scimError(scimerrors.ScimErrorInvalidValue, "externalId is missing. It must be what the identity provider sends as the subject at the sign-in")
	case len(u.ExternalID) > maxUserName || plain(u.ExternalID, maxUserName) != u.ExternalID:
		return scimError(scimerrors.ScimErrorInvalidValue, "externalId has from 1 to %d characters, and no control characters", maxUserName)
	case u.UserName == "" || len(u.UserName) > maxUserName || plain(u.UserName, maxUserName) != u.UserName:
		return scimError(scimerrors.ScimErrorInvalidValue, "userName has from 1 to %d characters, and no control characters", maxUserName)
	case len(u.Emails) > maxEmails:
		return scimError(scimerrors.ScimErrorInvalidValue, "emails has more than %d", maxEmails)
	}
	for _, text := range []*string{&u.DisplayName, &u.Formatted, &u.GivenName, &u.FamilyName} {
		*text = plain(*text, maxPersonName)
	}
	for i := range u.Emails {
		u.Emails[i].Value, u.Emails[i].Type = plain(u.Emails[i].Value, maxUserName), plain(u.Emails[i].Type, maxPersonName)
	}
	return nil
}

// values are the fields as the audit log has them.
func (u *scimUser) values() map[string]any {
	return map[string]any{attrName: u.name(), attrUserName: u.UserName, "email": u.email()}
}

func (p *provider) userEvent(action audit.Action, u *scimUser, details map[string]any) audit.Event {
	if details == nil {
		details = map[string]any{}
	}
	details[detailProvider] = p.ID
	return audit.Event{Action: action, Object: audit.Object{Type: audit.TypeUser, ID: u.ID, Name: u.name()}, Details: details}
}

// taken turns the error for a value that is already there into one for the identity provider.
func taken(err error, format string, args ...any) error {
	if pg := (*pgconn.PgError)(nil); errors.As(err, &pg) && pg.Code == pgUniqueViolation {
		return scimError(scimerrors.ScimErrorUniqueness, format, args...)
	}
	return err
}

// scimUserIn returns a person that p has sent. lock is empty or a clause such as FOR SHARE.
func (p *provider) scimUserIn(ctx context.Context, tx pgx.Tx, id, lock string) (u scimUser, err error) {
	err = tx.QueryRow(ctx, "SELECT "+scimUserColumns+" FROM users WHERE id = $1 AND provider = $2 AND issuer = $3 AND deleted_at IS NULL AND scim_profile IS NOT NULL "+lock,
		id, p.ID, p.Issuer).Scan(u.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, noSuch(id)
	}
	return u, err
}

// createUser adds a person that p has sent. Somebody who has signed in with the same subject before
// is that person.
func (s *Service) createUser(ctx context.Context, p *provider, u scimUser) (scimUser, error) {
	if err := u.check(); err != nil {
		return u, err
	}
	err := s.db.InTx(ctx, func(tx pgx.Tx) error {
		var sent bool
		u.ID = newUserID()
		err := tx.QueryRow(ctx, "SELECT id, scim_profile IS NOT NULL FROM users WHERE provider = $1 AND issuer = $2 AND subject = $3 AND deleted_at IS NULL FOR NO KEY UPDATE",
			p.ID, p.Issuer, u.ExternalID).Scan(&u.ID, &sent)
		signedIn := err == nil
		switch {
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return err
		case sent:
			return scimError(scimerrors.ScimErrorUniqueness, "There is already a user with this externalId")
		}
		// Somebody deleted can come back, but no token from before. Tokens only have whole seconds.
		query := `INSERT INTO users (id, provider, issuer, subject, name, user_name, email, active, scim_profile, last_sign_in_at, credentials_not_before)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULL, date_trunc('second', clock_timestamp()) - interval '1 second')
			RETURNING ` + scimUserColumns
		if signedIn {
			query = `UPDATE users SET name = $5, user_name = $6, email = $7, active = $8, scim_profile = $9, updated_at = now()
				WHERE id = $1 AND provider = $2 AND issuer = $3 AND subject = $4 RETURNING ` + scimUserColumns
		}
		if err := tx.QueryRow(ctx, query, u.ID, p.ID, p.Issuer, u.ExternalID, u.name(), u.UserName, u.email(), u.Active, u.scimProfile).Scan(u.fields()...); err != nil {
			return taken(err, "There is already a user with this userName or externalId")
		}
		details := map[string]any{attrUserName: u.UserName, attrActive: u.Active, "signedInBefore": signedIn}
		if !u.Active {
			ended, err := endCredentials(ctx, tx, u.ID)
			if err != nil {
				return err
			}
			for name, count := range ended {
				details[name] = count
			}
		}
		return audit.Record(ctx, tx, p.userEvent(audit.UserCreate, &u, details))
	})
	return u, err
}

// changeUser lets change edit a person that p has sent. Disabling them ends their sessions and
// tokens in the same transaction.
func (s *Service) changeUser(ctx context.Context, p *provider, id string, change func(*scimUser) error) (u scimUser, err error) {
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		old, err := p.scimUserIn(ctx, tx, id, "FOR NO KEY UPDATE")
		if err != nil {
			return err
		}
		u = old
		u.Emails = slices.Clone(old.Emails)
		if err := change(&u); err != nil {
			return err
		}
		if u.ExternalID != old.ExternalID {
			return scimError(scimerrors.ScimErrorMutability, "externalId can't change. Delete the user and send a new one")
		}
		if err := u.check(); err != nil {
			return err
		}
		changes := audit.Compare(old.values(), u.values())
		if u.Active == old.Active && len(audit.Compare(audit.Fields(old.scimProfile), audit.Fields(u.scimProfile)))+len(changes) == 0 {
			return nil
		}
		if err := tx.QueryRow(ctx, "UPDATE users SET name = $2, user_name = $3, email = $4, active = $5, scim_profile = $6, updated_at = now() WHERE id = $1 RETURNING "+scimUserColumns,
			u.ID, u.name(), u.UserName, u.email(), u.Active, u.scimProfile).Scan(u.fields()...); err != nil {
			return taken(err, "There is already a user with this userName")
		}
		if len(changes) > 0 {
			e := p.userEvent(audit.UserUpdate, &u, nil)
			e.Changes = changes
			if err := audit.Record(ctx, tx, e); err != nil {
				return err
			}
		}
		if u.Active == old.Active {
			return nil
		}
		// Also when they come back, so that nothing from before counts again.
		ended, err := endCredentials(ctx, tx, u.ID)
		if err != nil {
			return err
		}
		if u.Active {
			return audit.Record(ctx, tx, p.userEvent(audit.UserEnable, &u, nil))
		}
		return audit.Record(ctx, tx, p.userEvent(audit.UserDisable, &u, ended))
	})
	return u, err
}

// deleteUser removes what Sartor knows about a person except for the id, which nobody else gets. Without
// an issuer, nobody else can have the same subject.
func (s *Service) deleteUser(ctx context.Context, p *provider, id string) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		u, err := p.scimUserIn(ctx, tx, id, "FOR NO KEY UPDATE")
		if err != nil {
			return err
		}
		ended, err := endCredentials(ctx, tx, u.ID)
		if err != nil {
			return err
		}
		for _, statement := range []string{
			`UPDATE users SET active = false, deleted_at = now(), updated_at = now(), issuer = '', subject = id, name = '', user_name = '', email = '', groups = '{}',
				groups_problem = '', scim_profile = NULL WHERE id = $1`,
			"DELETE FROM scim_group_members WHERE user_id = $1",
		} {
			if _, err := tx.Exec(ctx, statement, u.ID); err != nil {
				return err
			}
		}
		return audit.Record(ctx, tx, p.userEvent(audit.UserDelete, &u, ended))
	})
}

// scimUsers returns a page of the people that p has sent, and how many there are altogether.
func (s *Service) scimUsers(ctx context.Context, p *provider, conditions []condition, start, count int) (list []scimUser, total int, err error) {
	where, args := "provider = $1 AND issuer = $2 AND deleted_at IS NULL AND scim_profile IS NOT NULL", []any{p.ID, p.Issuer}
	for _, c := range conditions {
		args = append(args, c.value)
		n := fmt.Sprintf("$%d", len(args))
		switch c.attribute {
		case "id":
			where += " AND id = " + n
		case attrExternalID:
			where += " AND subject = " + n
		case "username":
			where += " AND lower(user_name) = lower(" + n + ")"
		case attrEmails, "emails.value":
			where += " AND lower(email) = lower(" + n + ")"
		default:
			return nil, 0, scimError(scimerrors.ScimErrorInvalidFilter, "Users can be found by id, externalId, userName and emails.value")
		}
	}
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM users WHERE "+where, args...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, fmt.Sprintf("SELECT %s FROM users WHERE %s ORDER BY created_at, id OFFSET $%d LIMIT $%d",
			scimUserColumns, where, len(args)+1, len(args)+2), append(args, start-1, count)...)
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (u scimUser, err error) { return u, row.Scan(u.fields()...) })
		return err
	})
	return list, total, err
}

// condition is one attribute, in lower case, and the value that it must have.
type condition struct{ attribute, value string }
