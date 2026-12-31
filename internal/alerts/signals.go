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

package alerts

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/visible"
)

// LabelsOf returns the labels of all signals of an alert, and how many of them fire. It reads
// in tx, because who asks can hold locks that others with a connection wait for.
//
// The alert can still have signals that ended before it was known what it is about. They can
// be from another namespace, so they aren't there.
func (a *Alerts) LabelsOf(ctx context.Context, tx pgx.Tx, of Alert) (labels []map[string]string, firing int, err error) {
	own := visible.Everything()
	if of.Cluster != "" {
		place := access.Place{Clusters: []string{of.Cluster}}
		if of.Namespace != "" {
			place.Namespaces = []string{of.Namespace}
		}
		own = access.In(place)
	}
	rows, err := tx.Query(ctx, "SELECT state = 'firing', fingerprint, labels FROM alert_signals WHERE alert_id = $1 ORDER BY fingerprint", of.ID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var fires bool
		var fingerprint string
		var l map[string]string
		if err := rows.Scan(&fires, &fingerprint, &l); err != nil {
			return nil, 0, err
		}
		if fires {
			firing++
		}
		if fires || a.sees(own, of, fingerprint, l) {
			labels = append(labels, l)
		}
	}
	return labels, firing, rows.Err()
}
