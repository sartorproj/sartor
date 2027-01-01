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

// Package fleet analyzes the Tailorings of clusters with an agent on the server.
// Their specs come from what the agents sent, and the results are kept in the
// database.
package fleet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/store"
)

// Settings has what all clusters share. The server's own cluster has it.
type Settings interface {
	Atelier(ctx context.Context) (*autoscalingv1alpha1.Atelier, error)
}

// Store has the Tailorings of one cluster with an agent. A resource version is
// that of the object in the cluster and of the result in the database.
type Store struct {
	Settings
	db      *database.DB
	cluster int64
	// objects are those of the cluster.
	objects client.Reader
	// inTx runs what saves something. An error of it can be that this server
	// isn't the one that may do so any more.
	inTx func(context.Context, func(pgx.Tx) error) error
	// saving returns the context for saving; nil for that of the caller.
	saving func(context.Context) (context.Context, error)
	// record keeps the history in the transaction that saves a status; nil for not
	// doing that. analysis tells whether it is the result of one.
	record func(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring, analysis bool) error
	// recordLeft does the same for what a controller has left.
	recordLeft func(ctx context.Context, tx pgx.Tx, t *autoscalingv1alpha1.Tailoring) error
	// nowCompared is true when what is saved was compared with Git.
	nowCompared bool
}

var _ store.Store = (*Store)(nil)

// NewStore returns the Tailorings of a cluster. objects reads what its agent sent.
func NewStore(db *database.DB, cluster int64, objects client.Reader, settings Settings) *Store {
	return &Store{Settings: settings, db: db, cluster: cluster, objects: objects, inTx: db.InTx}
}

var tailoringResource = schema.GroupResource{Group: autoscalingv1alpha1.GroupVersion.Group, Resource: "tailorings"}

// tailoringsFrom is where a query finds what is analyzed, as o, with the results, as s.
// That is Tailorings and what store.WithoutTailoring is true for.
const tailoringsFrom = `FROM tailorings o LEFT JOIN tailoring_status s ON s.cluster_id = o.cluster_id AND s.namespace = o.namespace
	AND s.name = o.name AND s.uid = o.content->'metadata'->>'uid' WHERE true`

// decode returns the Tailoring of an object and a result, which can be nil.
func decode(content, hash, status []byte, revision *int64) (*autoscalingv1alpha1.Tailoring, error) {
	t := &autoscalingv1alpha1.Tailoring{}
	if err := json.Unmarshal(content, t); err != nil {
		return nil, fmt.Errorf("the Tailoring can't be read: %w", err)
	}
	// A client for Kubernetes leaves it out too, and API v1 returns what it reads.
	t.TypeMeta = metav1.TypeMeta{}
	t.Status = autoscalingv1alpha1.TailoringStatus{}
	if status != nil {
		if err := json.Unmarshal(status, &t.Status); err != nil {
			return nil, fmt.Errorf("the result for the Tailoring %s/%s can't be read: %w", t.Namespace, t.Name, err)
		}
	}
	t.ResourceVersion = resourceVersion(hash, revision)
	return t, nil
}

func resourceVersion(hash []byte, revision *int64) string {
	number := int64(0)
	if revision != nil {
		number = *revision
	}
	return shortHash(hash) + "-" + strconv.FormatInt(number, 10)
}

func shortHash(hash []byte) string { return hex.EncodeToString(hash[:min(len(hash), 16)]) }

// Tailoring implements store.Store.
func (s *Store) Tailoring(ctx context.Context, key types.NamespacedName) (t *autoscalingv1alpha1.Tailoring, err error) {
	err = s.db.Query(ctx, func(rows pgx.Rows) error {
		var content, hash, status []byte
		var revision *int64
		if err := rows.Scan(&content, &hash, &status, &revision); err != nil {
			return err
		}
		t, err = decode(content, hash, status, revision)
		return err
	}, "SELECT o.content, o.hash, s.status, s.revision "+tailoringsFrom+" AND o.cluster_id = $1 AND o.namespace = $2 AND o.name = $3",
		s.cluster, key.Namespace, key.Name)
	if err == nil && t == nil {
		err = notFound(key)
	}
	return t, err
}

func notFound(key types.NamespacedName) error {
	return apierrors.NewNotFound(tailoringResource, key.String())
}

// Tailorings implements store.Store, but without what the analyses found, which
// an analysis of another one doesn't need.
func (s *Store) Tailorings(ctx context.Context, f store.Filter) ([]autoscalingv1alpha1.Tailoring, error) {
	list := &autoscalingv1alpha1.TailoringList{}
	opts := []client.ListOption{client.InNamespace(f.Namespace)}
	if f.Labels != nil {
		opts = append(opts, client.MatchingLabelsSelector{Selector: f.Labels})
	}
	err := s.objects.List(ctx, list, opts...)
	return list.Items, err
}

// FitProfile implements store.Store.
func (s *Store) FitProfile(ctx context.Context, key types.NamespacedName) (*autoscalingv1alpha1.FitProfile, error) {
	p := &autoscalingv1alpha1.FitProfile{}
	return p, s.objects.Get(ctx, key, p)
}

// FitProfiles implements store.Store.
func (s *Store) FitProfiles(ctx context.Context, namespace string) ([]autoscalingv1alpha1.FitProfile, error) {
	list := &autoscalingv1alpha1.FitProfileList{}
	err := s.objects.List(ctx, list, client.InNamespace(namespace))
	return list.Items, err
}

// CheckStatus implements store.Store. The database takes every status.
func (s *Store) CheckStatus(context.Context, *autoscalingv1alpha1.Tailoring) error { return nil }

// Unchanged implements store.Store.
func (s *Store) Unchanged(ctx context.Context, read *autoscalingv1alpha1.Tailoring) (bool, error) {
	current, err := s.Tailoring(ctx, client.ObjectKeyFromObject(read))
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return current.UID == read.UID && current.ResourceVersion == read.ResourceVersion, nil
}

// SaveStatus implements store.Store.
func (s *Store) SaveStatus(ctx context.Context, t *autoscalingv1alpha1.Tailoring) error {
	return s.save(ctx, t, false)
}

// SaveAnalysis implements store.Store. The result isn't in the object, so an
// edited spec can't get in its way.
func (s *Store) SaveAnalysis(ctx context.Context, t, _ *autoscalingv1alpha1.Tailoring) error {
	return s.save(ctx, t, true)
}

const (
	saveRetry    = 200 * time.Millisecond
	maxSaveRetry = 15 * time.Second
)

// save goes on while the database is away, because the result of minutes of
// queries is only here. ctx must have an end.
func (s *Store) save(ctx context.Context, t *autoscalingv1alpha1.Tailoring, edited bool) error {
	if s.saving != nil {
		var err error
		if ctx, err = s.saving(ctx); err != nil {
			return err
		}
	}
	for wait := saveRetry; ; wait = min(2*wait, maxSaveRetry) {
		err := s.saveOnce(ctx, t, edited)
		if !errors.Is(err, database.ErrUnavailable) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}

func (s *Store) saveOnce(ctx context.Context, t *autoscalingv1alpha1.Tailoring, edited bool) error {
	key := client.ObjectKeyFromObject(t)
	status, err := json.Marshal(t.Status)
	if err != nil {
		return err
	}
	conflict := func(why string) error { return apierrors.NewConflict(tailoringResource, key.String(), errors.New(why)) }
	version := ""
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		var uid string
		var hash []byte
		err := tx.QueryRow(ctx, `SELECT content->'metadata'->>'uid', hash FROM tailorings
			WHERE cluster_id = $1 AND namespace = $2 AND name = $3`, s.cluster, t.Namespace, t.Name).Scan(&uid, &hash)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && uid != string(t.UID) {
			return notFound(key)
		}
		if err != nil {
			return err
		}
		readHash, readRevision, err := parseVersion(t.ResourceVersion)
		if err != nil {
			return err
		}
		if !edited && shortHash(hash) != readHash {
			return conflict("the Tailoring was edited")
		}
		if there, err := lockResult(ctx, tx, place{s.cluster, key}, uid, readRevision); err != nil {
			return err
		} else if !there {
			return conflict("the result was changed or belongs to another Tailoring now")
		}
		var revision int64
		err = tx.QueryRow(ctx, `INSERT INTO tailoring_status AS old (cluster_id, namespace, name, uid, status, pull_request, git_checked_at, applied_change)
			VALUES ($1, $2, $3, $4, $5, $7, CASE WHEN $8 THEN now() END, $9)
			ON CONFLICT (cluster_id, namespace, name) DO UPDATE SET uid = excluded.uid, status = excluded.status, updated_at = now(),
				pull_request = excluded.pull_request, applied_change = excluded.applied_change,
				revision = old.revision + 1, send_after = now(), send_failures = 0,
				imported = CASE WHEN old.uid = excluded.uid THEN old.imported ELSE '' END,
				git_checked_at = COALESCE(excluded.git_checked_at, CASE WHEN old.uid = excluded.uid THEN old.git_checked_at END)
			WHERE old.uid <> excluded.uid OR old.revision = $6
			RETURNING revision`, s.cluster, t.Namespace, t.Name, uid, string(status), readRevision, tracked(t), s.nowCompared, followed(t)).Scan(&revision)
		if errors.Is(err, pgx.ErrNoRows) {
			return conflict("another result was saved")
		}
		version = resourceVersion(hash, &revision)
		if err != nil || s.record == nil {
			return err
		}
		return s.record(ctx, tx, t, edited)
	})
	if err == nil {
		t.ResourceVersion = version
	}
	return err
}

// lockResult tells whether the result that was read with this revision is still there, and
// keeps it until the end of tx. Without that, a result that was taken over in the
// meantime would come back. Revision 0 means that there was none.
func lockResult(ctx context.Context, tx pgx.Tx, key place, uid string, revision int64) (bool, error) {
	if revision == 0 {
		return true, nil
	}
	tag, err := tx.Exec(ctx, `SELECT FROM tailoring_status WHERE cluster_id = $1 AND namespace = $2 AND name = $3 AND uid = $4 AND revision = $5 FOR UPDATE`,
		key.cluster, key.Namespace, key.Name, uid, revision)
	return tag.RowsAffected() > 0, err
}

func parseVersion(version string) (hash string, revision int64, err error) {
	hash, number, ok := strings.Cut(version, "-")
	if ok {
		revision, err = strconv.ParseInt(number, 10, 64)
	}
	if !ok || err != nil {
		return "", 0, fmt.Errorf("the resource version %q isn't one of the database", version)
	}
	return hash, revision, nil
}

// UpdateStatus implements store.Store.
func (s *Store) UpdateStatus(ctx context.Context, key types.NamespacedName, change func(*autoscalingv1alpha1.Tailoring)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := s.Tailoring(ctx, key)
		if err != nil {
			return err
		}
		change(current)
		return s.saveOnce(ctx, current, false)
	})
}

// UpdatePullRequest implements store.Store.
func (s *Store) UpdatePullRequest(
	ctx context.Context, checked *autoscalingv1alpha1.Tailoring, change func(*autoscalingv1alpha1.TailoringStatus),
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := s.Tailoring(ctx, client.ObjectKeyFromObject(checked))
		if err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != checked.UID || current.Status.PRNumber != checked.Status.PRNumber || current.Status.PRUrl != checked.Status.PRUrl {
			return nil
		}
		before := current.Status.DeepCopy()
		change(&current.Status)
		if equality.Semantic.DeepEqual(before, &current.Status) {
			return nil
		}
		return client.IgnoreNotFound(s.saveOnce(ctx, current, false))
	})
}
