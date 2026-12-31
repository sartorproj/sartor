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
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	scimerrors "github.com/elimity-com/scim/errors"
	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/audit"
)

const (
	groupPrefix = "grp_"
	// maxMembers is how many people can be in a group, and maxListedMembers in all groups of an answer.
	maxMembers, maxListedMembers = 50_000, 100_000
	// maxNamedMembers is how many ids an event has.
	maxNamedMembers = 100
)

// scimGroup is a group as the identity provider sees it.
type scimGroup struct {
	ID, Name, ExternalID string
	CreatedAt, UpdatedAt time.Time
	// Members are the ids of people, or nil when nobody asked for them.
	Members []string
}

const scimGroupColumns = "id, name, coalesce(external_id, ''), created_at, updated_at"

func (g *scimGroup) fields() []any {
	return []any{&g.ID, &g.Name, &g.ExternalID, &g.CreatedAt, &g.UpdatedAt}
}

func (g *scimGroup) check() error {
	switch {
	case g.Name == "" || len(g.Name) > maxUserName || plain(g.Name, maxUserName) != g.Name:
		return scimError(scimerrors.ScimErrorInvalidValue, "displayName has from 1 to %d characters, and no control characters", maxUserName)
	case len(g.ExternalID) > maxUserName || plain(g.ExternalID, maxUserName) != g.ExternalID:
		return scimError(scimerrors.ScimErrorInvalidValue, "externalId has at most %d characters, and no control characters", maxUserName)
	case strings.HasPrefix(strings.ToLower(g.ExternalID), groupPrefix):
		// The settings can name a group by either id.
		return scimError(scimerrors.ScimErrorInvalidValue, "externalId can't begin with %s, like the ids that Sartor makes", groupPrefix)
	}
	return nil
}

func (p *provider) groupEvent(action audit.Action, g *scimGroup, added, removed []string) audit.Event {
	details := map[string]any{detailProvider: p.ID}
	if g.ExternalID != "" {
		details["externalId"] = g.ExternalID
	}
	for name, ids := range map[string][]string{"added": added, "removed": removed} {
		if len(ids) > 0 {
			details[name], details[name+"Count"] = ids[:min(len(ids), maxNamedMembers)], len(ids)
		}
	}
	return audit.Event{Action: action, Object: audit.Object{Type: audit.TypeGroup, ID: g.ID, Name: g.Name}, Details: details}
}

func (p *provider) scimGroupIn(ctx context.Context, tx pgx.Tx, id, lock string) (g scimGroup, err error) {
	err = tx.QueryRow(ctx, "SELECT "+scimGroupColumns+" FROM scim_groups WHERE id = $1 AND provider = $2 AND issuer = $3 AND deleted_at IS NULL "+lock,
		id, p.ID, p.Issuer).Scan(g.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, noSuch(id)
	}
	return g, err
}

func membersOf(ctx context.Context, tx pgx.Tx, group string) ([]string, error) {
	rows, err := tx.Query(ctx, "SELECT user_id FROM scim_group_members WHERE group_id = $1 ORDER BY user_id", group)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return append([]string{}, list...), err
}

// scimGroup returns a group that p has sent.
func (s *Service) scimGroup(ctx context.Context, p *provider, id string, members bool) (g scimGroup, err error) {
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		if g, err = p.scimGroupIn(ctx, tx, id, ""); err != nil || !members {
			return err
		}
		g.Members, err = membersOf(ctx, tx, id)
		return err
	})
	return g, err
}

// createGroup adds a group. It never has anything to do with one that was there before.
func (s *Service) createGroup(ctx context.Context, p *provider, g scimGroup) (scimGroup, error) {
	if err := g.check(); err != nil {
		return g, err
	}
	members := g.Members
	err := s.db.InTx(ctx, func(tx pgx.Tx) error {
		// New groups wait for each other here, because the names are compared. Some providers look for a
		// group by its name, and would take another one with the same name for it.
		if _, err := tx.Exec(ctx, "SELECT FROM scim_providers WHERE provider = $1 FOR NO KEY UPDATE", p.ID); err != nil {
			return err
		}
		var used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM scim_groups WHERE provider = $1 AND issuer = $2 AND deleted_at IS NULL
			AND lower(name) = lower($3) AND $4 <> '' AND external_id <> $4)`, p.ID, p.Issuer, g.Name, g.ExternalID).Scan(&used); err != nil {
			return err
		}
		if used {
			return scimError(scimerrors.ScimErrorUniqueness, "There is already a group with this displayName and another externalId. Give each group a name of its own")
		}
		err := tx.QueryRow(ctx, "INSERT INTO scim_groups (id, provider, issuer, external_id, name) VALUES ($1, $2, $3, nullif($4, ''), $5) RETURNING "+scimGroupColumns,
			groupPrefix+strings.ToLower(rand.Text()), p.ID, p.Issuer, g.ExternalID, g.Name).Scan(g.fields()...)
		if err != nil {
			return taken(err, "There is already a group with this externalId")
		}
		added, _, err := p.setMembers(ctx, tx, g.ID, nil, members)
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, p.groupEvent(audit.GroupCreate, &g, added, nil))
	})
	return g, err
}

// changeGroup lets change edit a group that p has sent, with its members. Changes of the same group
// wait for each other.
func (s *Service) changeGroup(ctx context.Context, p *provider, id string, change func(*scimGroup) error) (g scimGroup, err error) {
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		// Whoever removes all members after a restore locks this table first, so either both the old
		// members and the new ones are there, or none.
		if _, err := tx.Exec(ctx, "LOCK TABLE users IN ROW SHARE MODE"); err != nil {
			return err
		}
		old, err := p.scimGroupIn(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if old.Members, err = membersOf(ctx, tx, id); err != nil {
			return err
		}
		g = old
		g.Members = slices.Clone(old.Members)
		if err := change(&g); err != nil {
			return err
		}
		if g.ExternalID != old.ExternalID {
			return scimError(scimerrors.ScimErrorMutability, "externalId can't change or be added later. Delete the group and send a new one")
		}
		if err := g.check(); err != nil {
			return err
		}
		added, removed, err := p.setMembers(ctx, tx, id, old.Members, g.Members)
		if err != nil || len(added)+len(removed) == 0 && g.Name == old.Name {
			return err
		}
		members := g.Members
		if err := tx.QueryRow(ctx, "UPDATE scim_groups SET name = $2, updated_at = now() WHERE id = $1 RETURNING "+scimGroupColumns, id, g.Name).Scan(g.fields()...); err != nil {
			return err
		}
		g.Members = members
		e := p.groupEvent(audit.GroupUpdate, &g, added, removed)
		e.Changes = audit.Compare(map[string]any{attrName: old.Name}, map[string]any{attrName: g.Name})
		return audit.Record(ctx, tx, e)
	})
	return g, err
}

// setMembers changes who is in a group. Everybody in after must be somebody that p has sent.
func (p *provider) setMembers(ctx context.Context, tx pgx.Tx, group string, before, after []string) (added, removed []string, err error) {
	had, has := setOf(before), setOf(after)
	for id := range has {
		if !had[id] {
			added = append(added, id)
		}
	}
	for id := range had {
		if !has[id] {
			removed = append(removed, id)
		}
	}
	slices.Sort(added)
	slices.Sort(removed)
	if len(has) > maxMembers {
		return nil, nil, scimError(scimerrors.ScimErrorInvalidValue, "A group can't have more than %d members", maxMembers)
	}
	if len(removed) > 0 {
		if _, err := tx.Exec(ctx, "DELETE FROM scim_group_members WHERE group_id = $1 AND user_id = ANY($2)", group, removed); err != nil {
			return nil, nil, err
		}
	}
	if len(added) == 0 {
		return nil, removed, nil
	}
	// The lock is for people who are deleted at the same time.
	rows, err := tx.Query(ctx, `INSERT INTO scim_group_members (group_id, user_id) SELECT $1, id FROM (SELECT id FROM users
		WHERE id = ANY($2) AND provider = $3 AND issuer = $4 AND deleted_at IS NULL AND scim_profile IS NOT NULL FOR SHARE) u RETURNING user_id`, group, added, p.ID, p.Issuer)
	if err != nil {
		return nil, nil, err
	}
	known, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, nil, err
	}
	if len(known) != len(added) {
		is := setOf(known)
		i := slices.IndexFunc(added, func(id string) bool { return !is[id] })
		return nil, nil, scimError(scimerrors.ScimErrorInvalidValue, "members: there is no user with the id %q. A group can only have users", plain(added[i], maxPersonName))
	}
	return added, removed, nil
}

func setOf(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// deleteGroup removes a group from everybody. Its row stays, so that another one with the same id at
// the identity provider is known to be new.
func (s *Service) deleteGroup(ctx context.Context, p *provider, id string) error {
	return s.db.InTx(ctx, func(tx pgx.Tx) error {
		g, err := p.scimGroupIn(ctx, tx, id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE scim_groups SET deleted_at = now() WHERE id = $1", id); err != nil {
			return err
		}
		members, err := tx.Exec(ctx, "DELETE FROM scim_group_members WHERE group_id = $1", id)
		if err != nil {
			return err
		}
		e := p.groupEvent(audit.GroupDelete, &g, nil, nil)
		e.Details["members"] = members.RowsAffected()
		return audit.Record(ctx, tx, e)
	})
}

// scimGroups returns a page of the groups that p has sent, and how many there are altogether.
func (s *Service) scimGroups(ctx context.Context, p *provider, conditions []condition, start, count int, members bool) (list []scimGroup, total int, err error) {
	where, args := "provider = $1 AND issuer = $2 AND deleted_at IS NULL", []any{p.ID, p.Issuer}
	for _, c := range conditions {
		args = append(args, c.value)
		n := fmt.Sprintf("$%d", len(args))
		switch c.attribute {
		case "id":
			where += " AND id = " + n
		case attrExternalID:
			where += " AND external_id = " + n
		case attrDisplayName:
			where += " AND lower(name) = lower(" + n + ")"
		case attrMembers, "members.value":
			where += " AND EXISTS (SELECT FROM scim_group_members m WHERE m.group_id = scim_groups.id AND m.user_id = " + n + ")"
		default:
			return nil, 0, scimError(scimerrors.ScimErrorInvalidFilter, "Groups can be found by id, externalId, displayName and members.value")
		}
	}
	err = s.db.InTx(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM scim_groups WHERE "+where, args...).Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, fmt.Sprintf("SELECT %s FROM scim_groups WHERE %s ORDER BY created_at, id OFFSET $%d LIMIT $%d",
			scimGroupColumns, where, len(args)+1, len(args)+2), append(args, start-1, count)...)
		if err != nil {
			return err
		}
		list, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (g scimGroup, err error) { return g, row.Scan(g.fields()...) })
		if err != nil || !members {
			return err
		}
		return addMembers(ctx, tx, list)
	})
	return list, total, err
}

func addMembers(ctx context.Context, tx pgx.Tx, list []scimGroup) error {
	at := map[string]int{}
	for i := range list {
		at[list[i].ID], list[i].Members = i, []string{}
	}
	rows, err := tx.Query(ctx, "SELECT group_id, user_id FROM scim_group_members WHERE group_id = ANY($1) ORDER BY group_id, user_id LIMIT $2",
		slices.Collect(maps.Keys(at)), maxListedMembers+1)
	if err != nil {
		return err
	}
	var group, user string
	found, err := pgx.ForEachRow(rows, []any{&group, &user}, func() error {
		g := &list[at[group]]
		g.Members = append(g.Members, user)
		return nil
	})
	if err == nil && found.RowsAffected() > maxListedMembers {
		return scimError(scimerrors.ScimErrorTooMany, "These groups have too many members for one answer. Ask with excludedAttributes=members or a smaller count")
	}
	return err
}
