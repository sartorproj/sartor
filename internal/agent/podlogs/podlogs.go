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

// Package podlogs reads the last lines of containers for alerts. It decides itself what
// can be read and how much, because the server that asks could be compromised.
package podlogs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agentlink"
	"github.com/sartorproj/sartor/internal/integration"
)

// What the agent allows, whatever the server asks for.
const (
	maxLineSize = integration.MaxLogLine
	// maxAge is how long ago the time can be that is asked for.
	maxAge = 24 * time.Hour
	// maxTime is how long a read can take.
	maxTime = 20 * time.Second
	// maxAtOnce is how many reads there are at a time. After maxBurst of them there are
	// only maxPerMinute.
	maxAtOnce    = 2
	maxBurst     = 120
	maxPerMinute = 30
)

// spare is how many lines are read besides those that are wanted. The first one can be
// the end of a longer one.
const spare = 2

// shortlyBefore is how long before the start a log is read again if there was too much in
// it to get there.
const shortlyBefore = 2 * time.Minute

// Reader reads logs of pods.
type Reader struct {
	client     kubernetes.Interface
	namespaces []string
	log        logr.Logger

	slots   chan struct{}
	limiter *rate.Limiter
	timeout time.Duration
}

// New returns a Reader for these namespaces, or for all if there are none.
func New(cfg *rest.Config, namespaces []string, log logr.Logger) (*Reader, error) {
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return newReader(client, namespaces, log), nil
}

func newReader(client kubernetes.Interface, namespaces []string, log logr.Logger) *Reader {
	return &Reader{
		client: client, namespaces: namespaces, log: log, slots: make(chan struct{}, maxAtOnce), timeout: maxTime,
		limiter: rate.NewLimiter(rate.Every(time.Minute/maxPerMinute), maxBurst),
	}
}

// ParseNamespaces returns the names in a list with commas.
func ParseNamespaces(list string) ([]string, error) {
	var out []string
	for name := range strings.SplitSeq(list, ",") {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if len(validation.IsDNS1123Label(name)) > 0 {
			return nil, fmt.Errorf("%q is not the name of a namespace", name)
		}
		out = append(out, name)
	}
	if list != "" && len(out) == 0 {
		return nil, errors.New("it names no namespace") // which must not mean all of them
	}
	return out, nil
}

// failure is why there are no logs. Its message is never from a container or the kubelet.
type failure struct {
	reason  agentv1.QueryError
	message string
}

func (f *failure) Error() string { return f.message }

func (f *failure) answer(id uint64) *agentv1.QueryResult {
	return &agentv1.QueryResult{Id: id, Error: f.reason, Message: f.message, Last: true}
}

var (
	errDisabled  = &failure{agentv1.QueryError_QUERY_ERROR_DISABLED, "reading logs is turned off for this namespace"}
	errForbidden = &failure{agentv1.QueryError_QUERY_ERROR_FORBIDDEN, "the agent has no permission to read logs in this namespace"}
	errNotFound  = &failure{agentv1.QueryError_QUERY_ERROR_NOT_FOUND, "there is no such pod or container, or it has no log"}
	errWaiting   = &failure{agentv1.QueryError_QUERY_ERROR_NOT_FOUND, agentlink.PodLogsNotStarted}
	errTooMany   = &failure{agentv1.QueryError_QUERY_ERROR_TOO_MANY, "logs were read too often in a short time"}
	errTimeout   = &failure{agentv1.QueryError_QUERY_ERROR_TIMEOUT, "Kubernetes took too long to send the log"}
	errAway      = &failure{agentv1.QueryError_QUERY_ERROR_UNREACHABLE, "Kubernetes could not send the log"}
	errInvalid   = &failure{agentv1.QueryError_QUERY_ERROR_UNSUPPORTED, "the agent does not answer such a question about logs"}
)

// Run answers a query with calls of send. It sends nothing more after ctx is done or
// send has failed.
func (r *Reader) Run(ctx context.Context, q *agentv1.Query, send func(*agentv1.QueryResult) error) {
	timeout := r.timeout
	if t := q.GetTimeout().AsDuration(); t > 0 {
		timeout = min(timeout, t) // Nobody waits longer.
	}
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	began, ask := time.Now(), q.GetPodLogs()
	logs, err := r.read(limited, ask, began)
	if ctx.Err() != nil {
		return
	}
	log := r.log.WithValues("previous", ask.GetPrevious(), "duration", time.Since(began))
	if !errors.Is(err, errInvalid) {
		// The names are those of something in Kubernetes, and not just any text.
		log = log.WithValues("namespace", ask.GetNamespace(), "pod", ask.GetPod(), "container", ask.GetContainer())
	}
	if err != nil {
		var f *failure
		if !errors.As(err, &f) {
			f = errAway
			if limited.Err() != nil {
				f = errTimeout
			}
		}
		log.Info("Did not read a log for the server", "reason", f.message)
		_ = send(f.answer(q.GetId()))
		return
	}
	log.Info("Read a log for the server", "lines", len(logs.GetLines()), "redacted", logs.GetRedacted())
	data, err := proto.Marshal(logs)
	if err != nil {
		_ = send(errAway.answer(q.GetId()))
		return
	}
	for {
		part := data[:min(len(data), agentlink.QueryChunk)]
		data = data[len(part):]
		last := len(data) == 0
		if err := send(&agentv1.QueryResult{Id: q.GetId(), Status: http.StatusOK, Data: part, Last: last}); err != nil || last {
			return
		}
	}
}

func (r *Reader) read(ctx context.Context, q *agentv1.PodLogsQuery, now time.Time) (*agentv1.PodLogs, error) {
	since, askedUntil := q.GetSince().AsTime(), q.GetUntil().AsTime()
	if q.GetUntil() == nil {
		askedUntil = now
	}
	until := askedUntil
	if until.After(now) {
		until = now
	}
	switch {
	case len(validation.IsDNS1123Label(q.GetNamespace())) > 0, len(validation.IsDNS1123Subdomain(q.GetPod())) > 0,
		len(validation.IsDNS1123Label(q.GetContainer())) > 0, q.GetSince() == nil, !since.Before(until),
		until.Sub(since) > integration.MaxLogTime, now.Sub(since) > maxAge,
		q.GetMaxLines() <= 0, q.GetMaxBytes() <= 0,
		q.GetStart() != nil && (q.GetStart().AsTime().Before(since) || q.GetStart().AsTime().After(askedUntil)):
		return nil, errInvalid
	case len(r.namespaces) > 0 && !slices.Contains(r.namespaces, q.GetNamespace()):
		return nil, errDisabled
	case !r.limiter.AllowN(now, 1):
		return nil, errTooMany
	}
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	maxLines := min(int(q.GetMaxLines()), integration.MaxLogLines)
	options := &corev1.PodLogOptions{
		Container: q.GetContainer(), Previous: q.GetPrevious(), Timestamps: true, SinceTime: &metav1.Time{Time: since},
	}
	// Without lines after until, the last ones are enough.
	lines := int64(maxLines + spare)
	recent := now.Sub(until) < time.Minute
	// What a line is part of depends on those before it.
	asked := lines + maxItems
	if recent {
		options.TailLines = &asked
		until = now.Add(maxTime + time.Minute) // The clock of the node can be ahead.
	}
	t, err := r.tail(ctx, q, options, until, int(lines))
	if err != nil {
		return nil, err
	}
	beforeStart := false
	if start := q.GetStart().AsTime(); q.GetStart() != nil && t.endsBefore(start) {
		t, beforeStart = r.closer(ctx, q, options, t, start, until, int(lines))
	}
	if recent && t.parts >= int(asked) && len(t.lines) > 0 {
		// Kubernetes counts the parts of a long line, so the first one can be the end of one.
		t.lines, t.more = t.lines[1:], true
	}
	out, err := t.clean(ctx, maxLines, min(int(q.GetMaxBytes()), integration.MaxLogBytes))
	if err != nil {
		return nil, err
	}
	out.BeforeStart = beforeStart
	return out, nil
}

// tail asks Kubernetes for a log, and returns its last lines up to until.
func (r *Reader) tail(ctx context.Context, q *agentv1.PodLogsQuery, options *corev1.PodLogOptions, until time.Time, lines int) (*tail, error) {
	stream, err := r.client.CoreV1().Pods(q.GetNamespace()).GetLogs(q.GetPod(), options).Stream(ctx)
	if err != nil {
		return nil, reasonOf(err)
	}
	defer func() { _ = stream.Close() }()
	t, err := readTail(ctx, stream, options.SinceTime.Truncate(time.Second), until, lines)
	if errors.Is(err, errNoLog) {
		return nil, errNotFound
	}
	return t, err
}

// closer reads a log again from shortly before start, because first, what was read of it
// from an earlier time on, ends before that. It returns first if that brings nothing, and
// whether what it returns still ends before start.
func (r *Reader) closer(ctx context.Context, q *agentv1.PodLogsQuery, options *corev1.PodLogOptions, first *tail, start, until time.Time, lines int) (*tail, bool) {
	since := start.Add(-shortlyBefore)
	if !since.After(options.SinceTime.Time) || !r.limiter.Allow() {
		return first, true
	}
	if end, ok := ctx.Deadline(); ok {
		// The rest of the time is for cleaning, at least what is there already.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, end.Add(-time.Until(end)/2))
		defer cancel()
	}
	again := options.DeepCopy()
	again.SinceTime = &metav1.Time{Time: since}
	t, err := r.tail(ctx, q, again, until, lines)
	if err != nil || len(t.lines) == 0 {
		return first, true // What came after first isn't known.
	}
	t.more = true
	return t, t.endsBefore(start)
}

// reasonOf says in own words why Kubernetes sent no log.
func reasonOf(err error) error {
	switch {
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return errForbidden
	case apierrors.IsNotFound(err):
		return errNotFound
	case apierrors.IsBadRequest(err) && strings.Contains(err.Error(), "is waiting to start"):
		return errWaiting
	case apierrors.IsBadRequest(err):
		return errNotFound // The container, or its earlier run.
	case apierrors.IsTooManyRequests(err):
		return errTooMany
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), errors.Is(err, context.DeadlineExceeded):
		return errTimeout
	}
	return errAway
}
