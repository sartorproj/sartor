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

package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/api/resource"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/server/agents"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	// sendAtOnce is how many results a cluster gets before the others have a turn,
	// and sendTimeout how long the agent has for each.
	sendAtOnce  = 100
	sendTimeout = 10 * time.Second

	minSendBackoff = 10 * time.Second
	maxSendBackoff = time.Hour
)

// sendResults lets the agents that are connected to this server write the short
// form of new results into their clusters.
func (f *Fleet) sendResults(ctx context.Context) error {
	names := f.Agents.Connected(agentlink.CapabilityStatus)
	errs := make([]error, len(names))
	var sending sync.WaitGroup
	for i, name := range names {
		sending.Go(func() { errs[i] = f.sendTo(ctx, name) })
	}
	sending.Wait()
	return errors.Join(errs...)
}

// unsent is a result that the cluster doesn't have yet.
type unsent struct {
	cluster  int64
	revision int64
	failures int
	message  *agentv1.TailoringStatus
	// empty is true without a recommendation, of which the cluster isn't told.
	empty bool
}

func (f *Fleet) sendTo(ctx context.Context, cluster string) error {
	var list []unsent
	err := f.DB.Query(ctx, func(rows pgx.Rows) error {
		u := unsent{message: &agentv1.TailoringStatus{}}
		var status []byte
		if err := rows.Scan(&u.cluster, &u.message.Namespace, &u.message.Name, &u.message.Uid, &status, &u.revision,
			&u.failures, &u.message.Imported); err != nil {
			return err
		}
		var s autoscalingv1alpha1.TailoringStatus
		if err := json.Unmarshal(status, &s); err != nil {
			return err
		}
		u.empty = !summarize(u.message, &s)
		list = append(list, u)
		return nil
	}, `SELECT s.cluster_id, s.namespace, s.name, s.uid, s.status, s.revision, s.send_failures, s.imported
		FROM tailoring_status s JOIN clusters c ON c.id = s.cluster_id
		WHERE c.name = $1 AND s.revision <> s.sent_revision AND s.send_after <= now() AND NOT starts_with(s.uid, $3)
		ORDER BY s.send_after LIMIT $2`, cluster, sendAtOnce, store.PolicyUID)
	if err != nil {
		return err
	}
	for _, u := range list {
		if err := f.send(ctx, cluster, u); err != nil {
			return err
		}
	}
	return nil
}

func (f *Fleet) send(ctx context.Context, cluster string, u unsent) error {
	const where = " WHERE cluster_id = $1 AND namespace = $2 AND name = $3 AND revision = $4"
	args := []any{u.cluster, u.message.GetNamespace(), u.message.GetName(), u.revision}
	if !u.empty {
		limited, cancel := context.WithTimeout(ctx, sendTimeout)
		defer cancel()
		err := f.Agents.SendStatus(limited, cluster, u.message)
		if errors.Is(err, agents.ErrNotConnected) || ctx.Err() != nil {
			return nil // The server that the agent connects to next sends it.
		}
		if err != nil {
			f.Log.V(1).Info("The agent could not write a result into its cluster", "cluster", cluster,
				"namespace", u.message.GetNamespace(), "name", u.message.GetName(), "error", err.Error())
			_, err = f.DB.Exec(ctx, "UPDATE tailoring_status SET send_after = now() + $5::interval, send_failures = send_failures + 1"+where,
				append(args, min(minSendBackoff<<min(u.failures, 10), maxSendBackoff))...)
			return err
		}
	}
	_, err := f.DB.Exec(ctx, "UPDATE tailoring_status SET sent_revision = revision, send_failures = 0"+where, args...)
	return err
}

// summarize adds what a cluster gets of an analysis, and returns false without one.
func summarize(m *agentv1.TailoringStatus, s *autoscalingv1alpha1.TailoringStatus) bool {
	a := s.LastAnalysis
	if a == nil {
		return false
	}
	m.ObservedGeneration, m.AnalyzedAt = s.ObservedGeneration, timestamppb.New(a.Timestamp.Time)
	if a.Confidence != nil {
		m.Confidence = a.Confidence.Score
	}
	for _, c := range a.Containers {
		out := &agentv1.ContainerSummary{Name: c.Name}
		if r := c.Recommended.Requests; r != nil {
			out.CpuRequest, out.MemoryRequest = quantity(r.CPU), quantity(r.Memory)
		}
		if r := c.Recommended.Limits; r != nil {
			out.CpuLimit, out.MemoryLimit = quantity(r.CPU), quantity(r.Memory)
		}
		m.Containers = append(m.Containers, out)
	}
	return true
}

func quantity(q *resource.Quantity) string {
	if q == nil {
		return ""
	}
	return q.String()
}
