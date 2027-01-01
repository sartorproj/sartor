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

// Package accessrule has the rules that give somebody a role in some clusters and
// namespaces. They add up with each other and with the role of an API key.
package accessrule

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/actor"
	"github.com/sartorproj/sartor/internal/apikey"
	"github.com/sartorproj/sartor/internal/audit"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/policies"
)

const (
	// MaxRules is how many there can be.
	MaxRules       = 1000
	maxNames       = 100
	maxName        = 253
	maxDescription = 1000
	// SubjectAPIKey is a rule for an API key in the database.
	SubjectAPIKey = "apiKey"
	// SubjectPerson is a rule for somebody who has signed in, and SubjectGroup one for everybody in
	// a group of an identity provider.
	SubjectPerson = "person"
	SubjectGroup  = "group"
	// SubjectSCIMGroup is a rule for everybody in a group that an identity provider sent over SCIM.
	SubjectSCIMGroup = "scimGroup"
)

// Where a rule is from.
const (
	SourceAPI      = "api"
	SourceSettings = "settings"
)

// What can go wrong besides an InvalidError, apikey.ErrLastAdmin and what
// policies.Condition can say.
var (
	ErrNotFound     = errors.New("there is no such access rule")
	ErrTooMany      = fmt.Errorf("there can't be more than %d access rules", MaxRules)
	ErrFromSettings = errors.New("this rule is from the settings of the server and can't be changed here")
)

// InvalidError is why a rule can't be like this.
type InvalidError struct{ message string }

func (e *InvalidError) Error() string { return e.message }

func invalidf(format string, args ...any) error {
	return &InvalidError{message: fmt.Sprintf(format, args...)}
}

// Subject is who a rule is for.
type Subject struct {
	Type string
	// Provider is the identity provider of a person or a group.
	Provider string
	ID       string
	// Name is what it is called now, or empty when it isn't there any more. It isn't saved.
	Name string
}

// Content is what somebody writes in a rule.
type Content struct {
	Description string
	Subject     Subject
	access.Grant
}

// Rule is a rule in the database.
type Rule struct {
	Name string
	Content
	Source   string
	Revision policies.Revision
}

// Store has the rules in the database.
type Store struct {
	db *database.DB
	// otherAdmins is true when somebody has the role admin everywhere who isn't in the database.
	otherAdmins bool
	// providers returns the identity providers, or is nil when people can't sign in.
	providers func() []Provider
}

// Provider is an identity provider. With SCIM its groups are those that it has sent, and else those of the sign-in.
type Provider struct {
	ID, Issuer string
	SCIM       bool
}

// NewStore returns the rules in db. otherAdmins tells whether somebody who isn't in there
// always has the role admin everywhere, such as who has a key of the Kubernetes Secret.
// Otherwise the last admin in the database is protected.
func NewStore(db *database.DB, otherAdmins bool) *Store {
	return &Store{db: db, otherAdmins: otherAdmins}
}

// UsePeople allows rules for people and groups. providers returns the identity providers.
func (s *Store) UsePeople(providers func() []Provider) { s.providers = providers }

const rules = `SELECT r.name, r.description, r.subject_type, r.subject_provider, r.subject_id, coalesce(k.name, u.name, g.name, ''), r.role, r.clusters, r.namespaces, r.source,
		r.revision, r.created_at, r.created_by, r.updated_at, r.updated_by
	FROM access_rules r LEFT JOIN api_keys k ON r.subject_type = 'apiKey' AND k.id = r.subject_id
		LEFT JOIN users u ON r.subject_type = 'person' AND u.id = r.subject_id
		LEFT JOIN scim_groups g ON r.subject_type = 'scimGroup' AND g.id = r.subject_id AND g.deleted_at IS NULL`

func (r *Rule) fields() []any {
	v := &r.Revision
	return []any{
		&r.Name, &r.Description, &r.Subject.Type, &r.Subject.Provider, &r.Subject.ID, &r.Subject.Name, &r.Role, &r.Clusters, &r.Namespaces, &r.Source,
		&v.Number, &v.CreatedAt, &v.CreatedBy, &v.UpdatedAt, &v.UpdatedBy,
	}
}

// List returns all rules by name. scope is where the caller may administer, here and in
// the other methods. Without everything there are none, because each rule can be for all.
func (s *Store) List(ctx context.Context, scope access.Scope) (list []Rule, err error) {
	if !scope.All() {
		return nil, nil
	}
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var r Rule
		err := rows.Scan(r.fields()...)
		list = append(list, r)
		return err
	}, rules+" ORDER BY r.name")
	return list, err
}

// Get returns one rule, or ErrNotFound.
func (s *Store) Get(ctx context.Context, scope access.Scope, name string) (r Rule, err error) {
	if !scope.All() {
		return Rule{}, ErrNotFound
	}
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		r, err = get(ctx, tx, name)
		return err
	})
	return r, err
}

func get(ctx context.Context, tx pgx.Tx, name string) (r Rule, err error) {
	err = tx.QueryRow(ctx, rules+" WHERE r.name = $1", name).Scan(r.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Rule{}, ErrNotFound
	}
	return r, err
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (s *Store) check(name string, c *Content) error {
	switch {
	case !nameRE.MatchString(name):
		return invalidf("the name of a rule has from 1 to 63 lowercase letters, digits and hyphens, and starts and ends with a letter or digit")
	case utf8.RuneCountInString(c.Description) > maxDescription || !plain(c.Description, "\n\t"):
		return invalidf("description has at most %d characters, and no control characters", maxDescription)
	case !slices.Contains([]string{SubjectAPIKey, SubjectPerson, SubjectGroup, SubjectSCIMGroup}, c.Subject.Type):
		return invalidf("subject.type is not one of %s, %s, %s and %s", SubjectAPIKey, SubjectPerson, SubjectGroup, SubjectSCIMGroup)
	case c.Subject.Type != SubjectAPIKey && s.providers == nil:
		return invalidf("subject.type can only be %s, because people can't sign in to this server", SubjectAPIKey)
	case c.Subject.Type == SubjectAPIKey && c.Subject.Provider != "":
		return invalidf("subject.provider is not for an API key")
	case !slices.Contains(access.Roles, c.Role):
		return invalidf("role is not one of viewer, operator, approver and admin")
	case c.Role == access.Approver && c.Subject.Type == SubjectAPIKey:
		return invalidf("an API key can never approve, so it can't have the role approver")
	case c.Role == access.Admin && (c.Clusters != nil || c.Namespaces != nil):
		return invalidf("the role admin can only be given for all clusters and namespaces")
	}
	if c.Subject.Type == SubjectGroup || c.Subject.Type == SubjectSCIMGroup {
		if err := s.checkProvider(&c.Subject); err != nil {
			return err
		}
	}
	if err := checkNames("clusters", c.Clusters); err != nil {
		return err
	}
	return checkNames("namespaces", c.Namespaces)
}

// checkProvider refuses a group that never counts.
func (s *Store) checkProvider(subject *Subject) error {
	var ids []string
	for _, p := range s.providers() {
		switch {
		case p.ID != subject.Provider:
			ids = append(ids, p.ID)
		case p.SCIM && subject.Type != SubjectSCIMGroup:
			return invalidf("the identity provider %q sends its groups over SCIM, so subject.type must be %s, with an id from GET /groups", p.ID, SubjectSCIMGroup)
		case !p.SCIM && subject.Type != SubjectGroup:
			return invalidf("the identity provider %q doesn't use SCIM, so subject.type must be %s", p.ID, SubjectGroup)
		default:
			return nil
		}
	}
	return invalidf("subject.provider must be one of the identity providers of this server: %s", strings.Join(ids, ", "))
}

func plain(s, allowed string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) && !strings.ContainsRune(allowed, r) })
}

func checkNames(what string, names []string) error {
	if names != nil && len(names) == 0 {
		return invalidf("%s is empty. Leave it out for all", what)
	}
	if len(names) > maxNames {
		return invalidf("%s has more than %d names", what, maxNames)
	}
	for _, name := range names {
		if name == "" || len(name) > maxName || !plain(name, "") {
			return invalidf("%s: names have from 1 to %d characters, and no control characters", what, maxName)
		}
	}
	return nil
}

// change runs fn in a transaction, while no other changes a rule or revokes a key.
func (s *Store) change(ctx context.Context, fn func(pgx.Tx) error) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		return apikey.KeepAdmin(ctx, tx, s.otherAdmins, func() error { return fn(tx) })
	})
}

// Put creates or replaces the rule with this name. To replace it, the condition needs its
// revision. Putting the same again changes nothing, and needs none.
func (s *Store) Put(
	ctx context.Context, scope access.Scope, name string, condition policies.Condition, c Content,
) (r Rule, created bool, err error) {
	if !scope.All() {
		return Rule{}, false, ErrNotFound
	}
	if err := s.check(name, &c); err != nil {
		return Rule{}, false, err
	}
	err = s.change(ctx, func(tx pgx.Tx) error {
		old, err := get(ctx, tx, name)
		if created = errors.Is(err, ErrNotFound); err != nil && !created {
			return err
		}
		var current *policies.Revision
		if !created {
			current = &old.Revision
			if old.Source != SourceAPI {
				return ErrFromSettings
			}
		}
		if err := condition.Check(current); err != nil {
			return err
		}
		if err := s.known(ctx, tx, &c.Subject); err != nil {
			return err
		}
		changes := audit.Compare(old.values(), c.values())
		switch {
		case created:
			changes = nil
		case len(changes) == 0:
			r = old
			return nil
		case condition.Revision == nil:
			return policies.ErrNoRevision
		}
		action, query := audit.AccessRuleUpdate, `UPDATE access_rules SET description = $2, subject_type = $3, subject_id = $4, role = $5, clusters = $6,
			namespaces = $7, subject_provider = $9, revision = nextval(pg_get_serial_sequence('access_rules', 'revision')), updated_at = now(), updated_by = $8 WHERE name = $1`
		if created {
			var count int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM access_rules").Scan(&count); err != nil {
				return err
			}
			if count >= MaxRules {
				return ErrTooMany
			}
			action, query = audit.AccessRuleCreate, `INSERT INTO access_rules
				(name, description, subject_type, subject_id, role, clusters, namespaces, created_by, updated_by, subject_provider)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, $9)`
		}
		if _, err := tx.Exec(ctx, query, name, c.Description, c.Subject.Type, c.Subject.ID, c.Role, c.Clusters, c.Namespaces, actor.From(ctx), c.Subject.Provider); err != nil {
			return err
		}
		if r, err = get(ctx, tx, name); err != nil {
			return err
		}
		return audit.Record(ctx, tx, r.event(action, changes))
	})
	if err != nil {
		return Rule{}, false, err
	}
	return r, created, nil
}

// known refuses a key, a person or a group from SCIM that isn't there, and sets the provider of a
// person. Nobody knows which groups there are without SCIM.
func (s *Store) known(ctx context.Context, tx pgx.Tx, subject *Subject) error {
	if subject.ID == "" || !plain(subject.ID, "") || len(subject.ID) > maxName {
		return invalidf("subject.id has from 1 to %d characters, and no control characters", maxName)
	}
	switch subject.Type {
	case SubjectAPIKey:
		var exists bool
		err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM api_keys WHERE id = $1)", subject.ID).Scan(&exists)
		if err == nil && !exists {
			return invalidf("there is no API key with the id %q", subject.ID)
		}
		return err
	case SubjectPerson:
		var provider string
		err := tx.QueryRow(ctx, "SELECT provider FROM users WHERE id = $1 AND deleted_at IS NULL", subject.ID).Scan(&provider)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return invalidf("nobody with the id %q is known", subject.ID)
		case err != nil:
			return err
		case subject.Provider != "" && subject.Provider != provider:
			return invalidf("the person with the id %q is from the identity provider %q", subject.ID, provider)
		}
		subject.Provider = provider
	case SubjectSCIMGroup:
		providers := s.providers()
		i := slices.IndexFunc(providers, func(p Provider) bool { return p.ID == subject.Provider })
		if i < 0 {
			return invalidf("there is no identity provider %q", subject.Provider)
		}
		var exists bool
		err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM scim_groups WHERE id = $1 AND provider = $2 AND issuer = $3 AND deleted_at IS NULL)",
			subject.ID, subject.Provider, providers[i].Issuer).Scan(&exists)
		if err == nil && !exists {
			return invalidf("the identity provider %q has sent no group with the id %q. GET /groups has the ids", subject.Provider, subject.ID)
		}
		return err
	}
	return nil
}

// Delete removes a rule. If revision isn't nil, it only removes that one.
func (s *Store) Delete(ctx context.Context, scope access.Scope, name string, revision *int64) error {
	if !scope.All() {
		return ErrNotFound
	}
	return s.change(ctx, func(tx pgx.Tx) error {
		r, err := get(ctx, tx, name)
		switch {
		case err != nil:
			return err
		case r.Source != SourceAPI:
			return ErrFromSettings
		case revision != nil && *revision != r.Revision.Number:
			return policies.ErrRevision
		}
		if _, err := tx.Exec(ctx, "DELETE FROM access_rules WHERE name = $1", name); err != nil {
			return err
		}
		return audit.Record(ctx, tx, r.event(audit.AccessRuleDelete, nil))
	})
}

// values are the fields as the audit log has them.
func (c *Content) values() map[string]any {
	v := map[string]any{"subject.type": c.Subject.Type, "subject.id": c.Subject.ID, "role": c.Role}
	if c.Subject.Provider != "" {
		v["subject.provider"] = c.Subject.Provider
	}
	if c.Description != "" {
		v["description"] = c.Description
	}
	if c.Clusters != nil {
		v["clusters"] = c.Clusters
	}
	if c.Namespaces != nil {
		v["namespaces"] = c.Namespaces
	}
	return v
}

func (r *Rule) event(action audit.Action, changes []audit.Change) audit.Event {
	details := r.values()
	delete(details, "subject.type")
	delete(details, "subject.id")
	delete(details, "subject.provider")
	subject := map[string]string{"type": r.Subject.Type, "id": r.Subject.ID, "name": r.Subject.Name}
	if r.Subject.Provider != "" {
		subject["provider"] = r.Subject.Provider
	}
	details["subject"] = subject
	return audit.Event{Action: action, Object: audit.Object{Type: audit.TypeAccessRule, Name: r.Name}, Details: details, Changes: changes}
}
