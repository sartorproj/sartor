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

package clusters

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sartorproj/sartor/internal/signin"
)

const restoredMessage = "The database doesn't know what it gave the agent last. It was restored from a backup, or the cluster was removed and " +
	"added again. Before the next write to Git for a workload, Sartor compares what it knows with the pull requests there."

// keepMarks is longer than an agent can be away without a new certificate.
const keepMarks = 400 * 24 * time.Hour

// NewMark returns the next mark for an agent. held is the one it has, or empty. If
// the database doesn't know that one, everything has to be compared with Git again.
func (s *Store) NewMark(ctx context.Context, session Session, held string) (mark string, err error) {
	ended := false
	err = s.inSession(ctx, session, func(tx pgx.Tx) (err error) {
		if ended, err = checkMark(ctx, tx, session, held); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "DELETE FROM agent_marks WHERE cluster_id = $1 AND mark <> $2 AND created_at < now() - $3::interval",
			session.cluster, held, keepMarks); err != nil {
			return err
		}
		var now time.Time
		var key []byte
		if err := tx.QueryRow(ctx, "SELECT clock_timestamp(), mark_key FROM sign_in").Scan(&now, &key); err != nil {
			return err
		}
		mark = signMark(key, session.cluster, strconv.FormatInt(now.UnixMicro(), 10)+"."+rand.Text())
		_, err = tx.Exec(ctx, "INSERT INTO agent_marks (cluster_id, mark, created_at) VALUES ($1, $2, $3)", session.cluster, mark, now)
		return err
	})
	if err == nil && ended {
		s.logRestored(session)
	}
	return mark, err
}

func (s *Store) logRestored(session Session) {
	s.Log.Info("The agent of a cluster has a mark that this database gave it and has lost, so the database was restored from a backup. "+
		"All sessions and personal tokens were ended", "cluster", session.Cluster)
}

// signMark returns a mark for one cluster. text begins with when it was issued.
func signMark(key []byte, cluster int64, text string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "%d.%s", cluster, text)
	return text + "." + hex.EncodeToString(mac.Sum(nil))
}

// issuedAt is when this database, or the one it is a copy of, gave a mark to the
// cluster. It is false for any other text.
func issuedAt(key []byte, cluster int64, mark string) (time.Time, bool) {
	text := mark[:max(0, strings.LastIndexByte(mark, '.'))]
	if !hmac.Equal([]byte(mark), []byte(signMark(key, cluster, text))) {
		return time.Time{}, false
	}
	micros, _, _ := strings.Cut(text, ".")
	n, err := strconv.ParseInt(micros, 10, 64)
	return time.UnixMicro(n), err == nil
}

// checkMark records a problem if the database doesn't know the mark of an agent, and
// that nothing for its cluster was compared with Git. The mark is known from then on.
//
// That is little, so any text is enough for it. Sessions only end, and ended is true, if
// the mark proves that the database was restored: it signed the mark for this cluster, and
// all it knows of the cluster is older. An agent that keeps old marks can't use them later.
func checkMark(ctx context.Context, tx pgx.Tx, session Session, held string) (ended bool, err error) {
	if held == "" {
		return false, nil
	}
	cluster := session.cluster
	// One without any is of a cluster that was added again.
	var newest *time.Time
	var key []byte
	err = tx.QueryRow(ctx, "SELECT mark_key, (SELECT max(created_at) FROM agent_marks WHERE cluster_id = $1) FROM sign_in", cluster).Scan(&key, &newest)
	if err != nil {
		return false, err
	}
	added, err := tx.Exec(ctx, `INSERT INTO agent_marks (cluster_id, mark, created_at)
		VALUES ($1, $2, clock_timestamp()) ON CONFLICT DO NOTHING`, cluster, held)
	if err != nil || added.RowsAffected() == 0 {
		return false, err
	}
	_, err = tx.Exec(ctx, `UPDATE tailoring_status s SET git_checked_at = NULL WHERE git_checked_at IS NOT NULL AND (cluster_id = $1 OR EXISTS (
		SELECT FROM cluster_objects o JOIN clusters c ON c.name = o.content->'spec'->'target'->>'cluster'
		WHERE o.cluster_id = s.cluster_id AND o.api_group = 'autoscaling.sartorproj.io' AND o.kind = 'Tailoring'
			AND o.namespace = s.namespace AND o.name = s.name AND c.id = $1))`, cluster)
	if err != nil {
		return false, err
	}
	if err := setState(ctx, tx, cluster, ProblemDatabaseRestored, restoredMessage); err != nil {
		return false, err
	}
	issued, ok := issuedAt(key, cluster, held)
	if !ok || newest == nil || !issued.After(*newest) {
		return false, nil
	}
	// After what other clusters have, because a request locks its session last.
	return signin.EndRestored(ctx, tx, session.Cluster, issued)
}
