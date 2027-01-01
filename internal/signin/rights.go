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

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
)

// Configured tells whether people can sign in. A nil Service is that of a server without it.
func (s *Service) Configured() bool { return s != nil }

// May tells whether the person with the id user can do this in a cluster and namespace now, with
// their groups at the moment and the current rules. The answer stays true until tx ends:
// whoever takes the right away at the same time waits for tx, or this waits for them and then
// sees what they did. It says nothing about sessions: somebody whose sessions were ended has
// lost no right.
//
// The recovery key and API keys aren't people, so the answer for their ids is false.
func (s *Service) May(ctx context.Context, tx pgx.Tx, user string, a access.Action, cluster, namespace string) (bool, error) {
	if s == nil {
		return false, nil
	}
	var p person
	// In several steps, because the groups that were waited for decide which rules count.
	err := tx.QueryRow(ctx, "SELECT "+userColumns+" FROM users u WHERE u.id = $1 FOR SHARE", user).Scan(p.userFields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	rows, err := tx.Query(ctx, "SELECT g.id, g.name, coalesce(g.external_id, ''), "+recreated+" FROM users u "+inGroups+
		" WHERE u.id = $1 ORDER BY g.id FOR SHARE OF m", user)
	if err != nil {
		return false, err
	}
	if p.members, err = pgx.CollectRows(rows, pgx.RowToStructByPos[member]); err != nil {
		return false, err
	}
	in := []string{}
	for _, g := range p.members {
		in = append(in, g.ID)
	}
	rows, err = tx.Query(ctx, `SELECT subject_type, role, clusters, namespaces FROM access_rules r WHERE `+rulesOf("$1", "$2", "$3", "$4")+
		` ORDER BY name FOR SHARE`, p.ID, p.Provider, p.Groups, in)
	if err != nil {
		return false, err
	}
	p.rules, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (r rule, err error) {
		err = row.Scan(&r.Type, &r.Role, &r.Clusters, &r.Namespaces)
		return r, err
	})
	if err != nil {
		return false, err
	}
	grants, _ := s.current.Load().grants(&p)
	var scope access.Scope
	for _, g := range grants {
		scope = scope.Or(g.Scope(a))
	}
	return scope.Includes(cluster, namespace), nil
}

// Approvers returns where anybody who has signed in before can approve changes, with the groups
// from their last sign-in and the current rules.
func (s *Service) Approvers(ctx context.Context) (access.Scope, error) {
	var scope access.Scope
	if s == nil {
		return scope, nil
	}
	current := s.current.Load()
	err := s.db.Query(ctx, func(rows pgx.Rows) error {
		var p person
		if err := rows.Scan(p.fields()...); err != nil {
			return err
		}
		grants, _ := current.grants(&p)
		for _, g := range grants {
			scope = scope.Or(g.Scope(access.Approve))
		}
		return nil
	}, "SELECT "+personColumns+" FROM users u")
	return scope, err
}
