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
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/audit"
)

// ErrNoSCIM means that an identity provider doesn't exist or doesn't use SCIM.
var ErrNoSCIM = errors.New("there is no such identity provider with scim")

// SCIMStatus is what an identity provider has sent, and what doesn't count because of it.
type SCIMStatus struct {
	ID, Name, BaseURL string
	Users, Groups     int
	LastRequestAt     *time.Time
	// LimitedSince is when the database was restored, if nobody has confirmed a sync since.
	LimitedSince *time.Time
	// IdleRules are the access rules for groups from the sign-in, which have no effect.
	IdleRules int
	// AdminGroup is what is wrong with the group in the settings, or nil.
	AdminGroup *AdminGroupProblem
}

// AdminGroupProblem is why nobody is an admin because of the group in the settings.
type AdminGroupProblem struct{ Code, Message string }

// The codes of an AdminGroupProblem.
const (
	AdminGroupNotSent   = "not_sent"
	AdminGroupDeleted   = "deleted"
	AdminGroupRecreated = "recreated"
	AdminGroupEmpty     = "empty"
)

const adminGroupWayOut = ". Until then, the recovery key or an API key with the role admin still work"

var adminGroupProblems = map[string]string{
	AdminGroupNotSent: "The identity provider hasn't sent the admin group %q. Compare it with the externalId of the group there, and assign the group to Sartor",
	AdminGroupDeleted: "The identity provider has deleted the admin group %q. Name another one in the settings of the sign-in",
	AdminGroupRecreated: "The identity provider has deleted the admin group %q and created another one with the same id, which doesn't become admin by itself. " +
		"If it is the right one, name it by the id that GET /groups has",
	AdminGroupEmpty: "Nobody active is in the admin group %q. Add somebody at the identity provider",
}

// UsesSCIM tells whether an identity provider sends people and groups.
func (s *Service) UsesSCIM() bool {
	if s == nil {
		return false
	}
	for _, p := range s.current.Load().Providers {
		if p.SCIM.Enabled {
			return true
		}
	}
	return false
}

// SCIMProviders returns the state of each identity provider with SCIM.
func (s *Service) SCIMProviders(ctx context.Context) (list []SCIMStatus, err error) {
	current := s.current.Load()
	for _, p := range current.Providers {
		if !p.SCIM.Enabled {
			continue
		}
		status := SCIMStatus{ID: p.ID, Name: p.Name, BaseURL: current.PublicURL + PathSCIM + p.ID}
		err := s.db.Query(ctx, func(rows pgx.Rows) error {
			return rows.Scan(&status.Users, &status.Groups, &status.LastRequestAt, &status.LimitedSince, &status.IdleRules)
		}, `SELECT (SELECT count(*) FROM users WHERE provider = $1 AND issuer = $2 AND deleted_at IS NULL AND scim_profile IS NOT NULL),
				(SELECT count(*) FROM scim_groups WHERE provider = $1 AND issuer = $2 AND deleted_at IS NULL),
				(SELECT last_request_at FROM scim_providers WHERE provider = $1), `+limitedSince("$1")+`,
				(SELECT count(*) FROM access_rules WHERE subject_type = '`+ruleGroup+`' AND subject_provider = $1)`, p.ID, p.Issuer)
		if err != nil {
			return nil, err
		}
		if p.ID == current.AdminGroup.Provider {
			if status.AdminGroup, err = s.adminGroupProblem(ctx, current.settings, &p); err != nil {
				return nil, err
			}
		}
		list = append(list, status)
	}
	return list, nil
}

// adminGroupProblem is for an identity provider with SCIM that has the admin group.
func (s *Service) adminGroupProblem(ctx context.Context, c *settings, p *ProviderConfig) (*AdminGroupProblem, error) {
	code := AdminGroupNotSent
	err := s.db.Query(ctx, func(rows pgx.Rows) error {
		var (
			g       member
			deleted bool
			active  int
		)
		if err := rows.Scan(&g.ID, &g.ExternalID, &g.Recreated, &deleted, &active); err != nil {
			return err
		}
		switch {
		case !deleted && c.isAdmin(p.ID, &g) && active > 0:
			code = ""
		case !deleted && c.isAdmin(p.ID, &g):
			code = AdminGroupEmpty
		case !deleted:
			code = AdminGroupRecreated
		case code == AdminGroupNotSent:
			code = AdminGroupDeleted
		}
		return nil
	}, `SELECT g.id, coalesce(g.external_id, ''), `+recreated+`, g.deleted_at IS NOT NULL,
			(SELECT count(*) FROM scim_group_members m JOIN users u ON u.id = m.user_id WHERE m.group_id = g.id AND u.active AND u.deleted_at IS NULL)
		FROM scim_groups g WHERE g.provider = $1 AND g.issuer = $2 AND (g.id = $3 OR g.external_id = $3) ORDER BY g.deleted_at IS NULL, g.deleted_at`,
		p.ID, p.Issuer, c.AdminGroup.ID)
	if err != nil {
		return nil, err
	}
	if code == "" {
		return nil, nil
	}
	return &AdminGroupProblem{code, fmt.Sprintf(adminGroupProblems[code], c.AdminGroup.ID) + adminGroupWayOut}, nil
}

// ConfirmSync gives the groups of an identity provider their full rights again after the database was
// restored. scope has to be everything.
func (s *Service) ConfirmSync(ctx context.Context, scope access.Scope, id string) error {
	p := s.current.Load().providers[id]
	if p == nil || !p.SCIM.Enabled || !scope.All() {
		return ErrNoSCIM
	}
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		var since *time.Time
		if err := tx.QueryRow(ctx, "SELECT "+limitedSince("$1"), id).Scan(&since); err != nil || since == nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO scim_providers (provider, confirmed_at) VALUES ($1, clock_timestamp())
			ON CONFLICT (provider) DO UPDATE SET confirmed_at = excluded.confirmed_at`, id); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			Action: audit.SCIMConfirmSync, Object: audit.Object{Type: audit.TypeSCIMProvider, ID: id, Name: p.Name},
			Details: map[string]any{"restoredAt": since.UTC()},
		})
	})
}

// SCIMGroup is a group that can be in an access rule.
type SCIMGroup struct {
	ID, Provider, Name, ExternalID string
	// Members are the active ones, and Admin is true for the group in the settings.
	Members   int
	Admin     bool
	CreatedAt time.Time
}

// SCIMGroups returns at most limit groups after that one, by name, that have search in their name or
// external id. provider can be empty for all. scope has to be everything.
func (s *Service) SCIMGroups(ctx context.Context, scope access.Scope, search, provider string, after *UserPosition, limit int) (list []SCIMGroup, err error) {
	if !scope.All() {
		return nil, nil
	}
	var last UserPosition
	if after != nil {
		last = *after
	}
	current := s.current.Load()
	ids, issuers := []string{}, []string{}
	for _, p := range current.Providers {
		if p.SCIM.Enabled && (provider == "" || provider == p.ID) {
			ids, issuers = append(ids, p.ID), append(issuers, p.Issuer)
		}
	}
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var (
			g SCIMGroup
			m member
		)
		err := rows.Scan(&g.ID, &g.Provider, &g.Name, &g.ExternalID, &m.Recreated, &g.CreatedAt, &g.Members)
		m.ID, m.ExternalID = g.ID, g.ExternalID
		g.Admin = current.isAdmin(g.Provider, &m)
		list = append(list, g)
		return err
	}, `SELECT g.id, g.provider, g.name, coalesce(g.external_id, ''), `+recreated+`, g.created_at,
			(SELECT count(*) FROM scim_group_members m JOIN users u ON u.id = m.user_id WHERE m.group_id = g.id AND u.active AND u.deleted_at IS NULL)
		FROM scim_groups g JOIN unnest($6::text[], $7::text[]) AS p (id, issuer) ON p.id = g.provider AND p.issuer = g.issuer
		WHERE g.deleted_at IS NULL AND ($1 OR (g.name COLLATE "C", g.id) > ($2, $3))
			AND ($4 = '' OR strpos(lower(g.name), lower($4)) > 0 OR strpos(lower(coalesce(g.external_id, '')), lower($4)) > 0)
		ORDER BY g.name COLLATE "C", g.id LIMIT $5`, after == nil, last.Name, last.ID, search, limit, ids, issuers)
	return list, err
}

// warn logs what doesn't count because of SCIM, when that is new. known is what it has returned last.
func (s *Service) warn(ctx context.Context, known string) string {
	list, err := s.SCIMProviders(ctx)
	if err != nil {
		return known // The database isn't ready yet, or away.
	}
	now := ""
	for _, p := range list {
		code := ""
		if p.AdminGroup != nil {
			code = p.AdminGroup.Code
		}
		now += fmt.Sprintln(p.ID, p.IdleRules, code, p.LimitedSince)
	}
	if now == known {
		return known
	}
	for _, p := range list {
		if p.IdleRules > 0 {
			s.log.Info("Warning: the identity provider uses SCIM, so these access rules for a group from the sign-in have no effect. "+
				"Add some for a scimGroup instead, and delete them", "provider", p.ID, "rules", p.IdleRules)
		}
		if p.AdminGroup != nil {
			s.log.Info("Warning: the admin group in the settings of the sign-in doesn't count. "+p.AdminGroup.Message, "provider", p.ID, "code", p.AdminGroup.Code)
		}
		if p.LimitedSince != nil {
			s.log.Info("Warning: the database was restored from a backup, so groups from SCIM give at most the role viewer. "+
				"Let the identity provider send everything again, and confirm that in the settings", "provider", p.ID, "since", p.LimitedSince.UTC())
		}
	}
	return now
}
