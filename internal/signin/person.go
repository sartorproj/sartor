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
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
)

// User is a person who has signed in, or whom an identity provider has sent.
type User struct {
	ID, Provider, Name, UserName, Email string
	// Groups are those that count, and GroupNames what they are called, by id. Only groups from SCIM
	// have names.
	Groups     []string
	GroupNames map[string]string
	// Provisioned means that the identity provider sent this person, and Disabled that it disabled
	// them. Both are false while it doesn't use SCIM.
	Provisioned, Disabled bool
	CreatedAt             time.Time
	// LastSignInAt is nil for who has never signed in.
	LastSignInAt *time.Time
	// Sessions and Tokens are how many can be used. Only Users sets them.
	Sessions, Tokens int
}

// The types of the subjects of access rules for groups.
const (
	ruleGroup     = "group"
	ruleSCIMGroup = "scimGroup"
)

const (
	// inGroups joins the groups g from SCIM that a person u is in.
	inGroups = `JOIN scim_group_members m ON m.user_id = u.id
		JOIN scim_groups g ON g.id = m.group_id AND g.provider = u.provider AND g.issuer = u.issuer AND g.deleted_at IS NULL`
	// recreated tells whether a group g had a predecessor with the same id at the identity provider.
	recreated = `EXISTS (SELECT FROM scim_groups o WHERE o.provider = g.provider AND o.issuer = g.issuer
		AND o.external_id = g.external_id AND o.deleted_at IS NOT NULL)`
	// userColumns are those of a person u, without groups from SCIM and rules.
	userColumns = `u.id, u.provider, u.issuer, u.name, u.user_name, u.email, u.groups, u.groups_problem, u.created_at, u.last_sign_in_at,
		u.scim_profile IS NOT NULL, NOT u.active, u.deleted_at IS NOT NULL`
	// memberColumn has the groups from SCIM of a person u.
	memberColumn = `(SELECT jsonb_agg(jsonb_build_object('id', g.id, 'name', g.name, 'externalId', g.external_id, 'recreated', ` + recreated + `)
		ORDER BY g.name, g.id) FROM (SELECT u.id, u.provider, u.issuer) u ` + inGroups + `)`
	memberIDs = `ARRAY(SELECT g.id FROM (SELECT u.id, u.provider, u.issuer) u ` + inGroups + `)`
)

// personColumns are those of a person u, with their groups and rules.
var personColumns = userColumns + ", " + limitedSince("u.provider") + " IS NOT NULL, " + memberColumn + `,
		(SELECT jsonb_agg(jsonb_build_object('type', r.subject_type, 'role', r.role, 'clusters', r.clusters, 'namespaces', r.namespaces) ORDER BY r.name)
			FROM access_rules r WHERE ` + rulesOf("u.id", "u.provider", "u.groups", memberIDs) + `)`

// limitedSince is when the database was restored, or NULL if somebody has confirmed since that the
// provider has sent everything again.
func limitedSince(provider string) string {
	return `(SELECT s.restored_at FROM sign_in s
		WHERE s.restored_at > coalesce((SELECT c.confirmed_at FROM scim_providers c WHERE c.provider = ` + provider + `), '-infinity'))`
}

// rulesOf is the condition for a rule r that is for a person with this id, provider and groups.
func rulesOf(id, provider, groups, scimGroups string) string {
	return "(r.subject_type = 'person' AND r.subject_id = " + id +
		" OR r.subject_type = '" + ruleGroup + "' AND r.subject_provider = " + provider + " AND r.subject_id = ANY(" + groups + ")" +
		" OR r.subject_type = '" + ruleSCIMGroup + "' AND r.subject_provider = " + provider + " AND r.subject_id = ANY(" + scimGroups + "))"
}

// member is a group from SCIM that somebody is in.
type member struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ExternalID string `json:"externalId"`
	Recreated  bool   `json:"recreated"`
}

type rule struct {
	Type string `json:"type"`
	access.Grant
}

// person is somebody with everything that decides what they may do.
type person struct {
	User
	issuer, groupsProblem string
	deleted, limited      bool
	members               []member
	rules                 []rule
}

func (p *person) userFields() []any {
	return []any{
		&p.ID, &p.Provider, &p.issuer, &p.Name, &p.UserName, &p.Email, &p.Groups, &p.groupsProblem, &p.CreatedAt, &p.LastSignInAt,
		&p.Provisioned, &p.Disabled, &p.deleted,
	}
}

func (p *person) fields() []any { return append(p.userFields(), &p.limited, &p.members, &p.rules) }

// configOf returns the settings of an identity provider, or nil when it isn't there any more.
func (c *Config) configOf(provider, issuer string) *ProviderConfig {
	i := slices.IndexFunc(c.Providers, func(p ProviderConfig) bool { return p.ID == provider && p.Issuer == issuer })
	if i < 0 {
		return nil
	}
	return &c.Providers[i]
}

// settle keeps of p only what counts with these settings: the groups from SCIM, or else those from the
// sign-in.
func (c *Config) settle(p *person) {
	if of := c.configOf(p.Provider, p.issuer); of == nil || !of.SCIM.Enabled {
		p.members, p.Disabled, p.Provisioned = nil, false, false
		return
	}
	p.Groups, p.GroupNames, p.groupsProblem = []string{}, map[string]string{}, ""
	for _, g := range p.members {
		p.Groups, p.GroupNames[g.ID] = append(p.Groups, g.ID), g.Name
	}
	if len(p.Groups) == 0 {
		p.groupsProblem = NoGroups
	}
}

// isAdmin tells whether g is the group in the settings that always has the role admin. One that was
// created again with the id of a deleted one isn't, because other people can be in it.
func (c *Config) isAdmin(provider string, g *member) bool {
	return provider == c.AdminGroup.Provider && (g.ID == c.AdminGroup.ID || g.ExternalID == c.AdminGroup.ID && !g.Recreated)
}

// grants returns what p may do, whether a grant from a SCIM group was reduced because the database
// was restored and the sync isn't confirmed, or false when p can't use Sartor: the settings don't have
// the identity provider any more, or it uses SCIM and hasn't sent p, or has disabled or deleted them.
func (c *Config) grants(p *person) (grants []access.Grant, limited, ok bool) {
	of := c.configOf(p.Provider, p.issuer)
	if of == nil || p.deleted || of.SCIM.Enabled && (!p.Provisioned || p.Disabled) {
		return nil, false, false
	}
	c.settle(p)
	admin, ignored, most := false, ruleSCIMGroup, access.Admin
	if of.SCIM.Enabled {
		ignored = ruleGroup
		if p.limited {
			most = access.Viewer
		}
		admin = slices.ContainsFunc(p.members, func(g member) bool { return c.isAdmin(p.Provider, &g) })
	} else {
		admin = p.Provider == c.AdminGroup.Provider && slices.Contains(p.Groups, c.AdminGroup.ID)
	}
	if admin {
		limited = limited || of.SCIM.Enabled && p.limited
		grants = append(grants, access.Grant{Role: access.Admin.Capped(most)})
	}
	for _, r := range p.rules {
		switch r.Type {
		case ignored:
			continue
		case ruleSCIMGroup:
			limited = limited || p.limited && r.Role.Capped(most) != r.Role
			r.Role = r.Role.Capped(most)
		}
		grants = append(grants, r.Grant)
	}
	return grants, limited, true
}

func newUserID() string { return "usr_" + strings.ToLower(rand.Text()) }

// arrived saves what the identity provider says about somebody who signs in. It returns their id, and
// whether it is the first time. If the provider uses SCIM, it must have sent them before.
func arrived(ctx context.Context, tx pgx.Tx, p *provider, who *profile) (user string, first bool, err error) {
	if !p.SCIM.Enabled {
		user = newUserID()
		err = tx.QueryRow(ctx, `INSERT INTO users (id, provider, issuer, subject, name, user_name, email, groups, groups_problem, last_sign_in_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, coalesce($8, '{}'::text[]), $9, now())
			ON CONFLICT (provider, issuer, subject) WHERE deleted_at IS NULL DO UPDATE SET name = excluded.name, user_name = excluded.user_name,
				email = excluded.email, groups = excluded.groups, groups_problem = excluded.groups_problem, last_sign_in_at = now()
			RETURNING id, id = $1`,
			user, p.ID, p.Issuer, who.subject, who.name, who.userName, who.email, who.groups, who.groupsProblem).Scan(&user, &first)
		return user, first, err
	}
	err = tx.QueryRow(ctx, `SELECT id, name, last_sign_in_at IS NULL FROM users
		WHERE provider = $1 AND issuer = $2 AND subject = $3 AND deleted_at IS NULL AND scim_profile IS NOT NULL AND active FOR NO KEY UPDATE`,
		p.ID, p.Issuer, who.subject).Scan(&user, &who.name, &first)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, errNotProvisioned
	}
	if err != nil {
		return "", false, err
	}
	_, err = tx.Exec(ctx, "UPDATE users SET last_sign_in_at = now(), groups = coalesce($2, '{}'::text[]), groups_problem = $3 WHERE id = $1",
		user, who.groups, who.groupsProblem)
	return user, first, err
}

// endCredentials ends the sessions and personal tokens of somebody, and refuses what the identity
// provider has issued to them until now. It returns how many there were, for an event.
func endCredentials(ctx context.Context, tx pgx.Tx, user string) (map[string]any, error) {
	// The transaction can have waited, so its own time is too early.
	if _, err := tx.Exec(ctx, "UPDATE users SET credentials_not_before = clock_timestamp() WHERE id = $1", user); err != nil {
		return nil, err
	}
	sessions, err := tx.Exec(ctx, "DELETE FROM sessions WHERE user_id = $1", user)
	if err != nil {
		return nil, err
	}
	tokens, err := tx.Exec(ctx, "DELETE FROM personal_tokens WHERE user_id = $1", user)
	if err != nil {
		return nil, err
	}
	return map[string]any{"sessions": sessions.RowsAffected(), "personalTokens": tokens.RowsAffected()}, nil
}
