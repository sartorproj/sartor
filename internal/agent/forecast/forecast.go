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

// Package forecast answers KEDA with the pods that a workload needs soon. It keeps what
// the server has sent in ConfigMaps, so that scaling doesn't depend on the server.
package forecast

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"google.golang.org/protobuf/proto"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/agent/collect"
	"github.com/sartorproj/sartor/internal/agentlink"
	load "github.com/sartorproj/sartor/internal/forecast"
)

// CapabilityAnswers is that of the collector with the answers.
const CapabilityAnswers = "collector.forecast-answer/v1"

const (
	// maxSteps is more than the server ever sends.
	maxSteps = 7 * 24 * 60
	// maxValid is how long a forecast counts without the server at most.
	maxValid = 25 * time.Hour
	// keepExpired is how long an expired forecast is kept, to say that it is expired.
	keepExpired = 7 * 24 * time.Hour

	// Clocks that differ by more than clockOff are worth a warning. With more than
	// clockWrong, the forecast is for another time than it seems.
	clockOff   = 5 * time.Minute
	clockWrong = 15 * time.Minute
)

// Options are what a Store needs.
type Options struct {
	// Client reads and writes the ConfigMaps in Namespace. It must not have a cache.
	Client    client.Client
	Namespace string
	// Collectors have the ScaledObjects and their workloads.
	Collectors []*collect.Collector
	// Elected is closed when this is the pod that is connected to the server. Only that
	// one writes, and the others read what it has written.
	Elected <-chan struct{}
	Log     logr.Logger
	Now     func() time.Time
}

// Store has the forecasts.
type Store struct {
	Options
	// Answers has what KEDA gets, for the server.
	Answers *collect.Collector

	// loaded is closed when what is stored was read, and ready when this pod can take
	// new ones.
	loaded, ready chan struct{}

	inputs inputsCache
	timing timing

	mu        sync.RWMutex
	forecasts map[types.NamespacedName]*entry
	reads     map[types.NamespacedName]time.Time
	// offset is how much the clock is ahead of that of the server, or of the API server
	// of the cluster while fromServer is false.
	offset     time.Duration
	fromServer bool
	pieces     [pieces]piece
}

// entry is a forecast and what the agent found out about it.
type entry struct {
	*agentv1.Forecast
	// changed is what agentlink.ScalingInputs returns now if that isn't what the
	// forecast is for, and max the maximum of the ScaledObject.
	changed string
	max     int32
	// other is another ScaledObject that reads this forecast.
	other string
}

// timing is different in tests.
type timing struct {
	// tick is how often the ScaledObjects are looked at, and reload how often a pod
	// that isn't the leader reads what the leader has stored.
	tick, reload time.Duration
	// soon is the time between two writes of a piece when something other than the
	// numbers has changed, and later that when only those have.
	soon, later time.Duration
}

// New returns a Store without forecasts.
func New(o Options) *Store {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Store{
		Options: o, Answers: collect.Own(CapabilityAnswers, agentlink.ForecastAnswerKey("", "").Group, agentlink.KindForecastAnswer),
		loaded: make(chan struct{}), ready: make(chan struct{}), inputs: inputsCache{},
		timing:    timing{tick: 10 * time.Second, reload: time.Minute, soon: time.Minute, later: time.Hour},
		forecasts: map[types.NamespacedName]*entry{}, reads: map[types.NamespacedName]time.Time{},
	}
}

// Seen are the forecasts of a connection.
type Seen map[types.NamespacedName]bool

// Take replaces forecasts by those in m. It returns an error for those it can't use, and
// forgets what it had for them.
func (s *Store) Take(ctx context.Context, m *agentv1.Forecasts, seen Seen) error {
	select {
	case <-s.ready:
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, f := range m.GetForecasts() {
		name := types.NamespacedName{Namespace: f.GetNamespace(), Name: f.GetScaledObject()}
		old := s.forecasts[name]
		err := check(f)
		if err == nil && f.GetValidUntil().AsTime().After(s.Now().Add(-s.offset+maxValid)) {
			err = fmt.Errorf("it would count for more than %s", maxValid)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("the forecast for %s: %w", name, err))
			if old != nil {
				s.remove(name)
			}
			continue
		}
		seen[name] = true
		e := &entry{Forecast: f}
		if old != nil {
			if proto.Equal(old.Forecast, f) {
				continue
			}
			e.max, e.other = old.max, old.other
			if now := cmp.Or(old.changed, old.GetInputs()); now != f.GetInputs() {
				e.changed = now
			}
		}
		s.forecasts[name] = e
		s.touch(name, old == nil || old.GetWithheld() != f.GetWithheld() || old.GetInputs() != f.GetInputs())
	}
	if m.GetComplete() {
		for name := range s.forecasts {
			if !seen[name] {
				s.remove(name)
			}
		}
	}
	stored.Set(float64(len(s.forecasts)))
	return errors.Join(errs...)
}

func (s *Store) remove(name types.NamespacedName) {
	delete(s.forecasts, name)
	s.touch(name, true)
}

// check keeps a server from sending what makes no sense.
func check(f *agentv1.Forecast) error {
	if f.GetNamespace() == "" || f.GetScaledObject() == "" {
		return errors.New("it has no name")
	}
	if f.GetWithheld() != agentv1.ForecastWithheld_FORECAST_WITHHELD_UNSPECIFIED {
		return nil
	}
	if f.GetStep().AsDuration() < time.Minute || !f.GetStart().IsValid() || !f.GetValidUntil().IsValid() {
		return errors.New("it has no time")
	}
	steps := int64(0)
	for _, r := range f.GetRuns() {
		if r.GetSteps() < 1 || r.GetPods() < 0 {
			return errors.New("it has negative numbers")
		}
		steps += int64(r.GetSteps())
	}
	if steps < 1 || steps > maxSteps {
		return fmt.Errorf("it has %d steps", steps)
	}
	return nil
}

// SetServerTime compares the clocks.
func (s *Store) SetServerTime(t time.Time) { s.compareClock(t, true) }

// SetClusterTime compares the clock with that of the API server. Only one pod is
// connected to the server, and the others have clocks of their own.
func (s *Store) SetClusterTime(t time.Time) { s.compareClock(t, false) }

func (s *Store) compareClock(t time.Time, fromServer bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fromServer && !fromServer {
		return
	}
	s.fromServer = fromServer
	before := s.offset
	s.offset = s.Now().Sub(t)
	if s.offset.Abs() > clockOff && before.Abs() <= clockOff {
		s.Log.Info("The clock differs from that of the server. Without a correct one, forecasts are for the wrong time",
			"ahead", s.offset.Round(time.Second).String(), "limit", clockWrong.String())
	}
}

// Answer returns what KEDA gets for a ScaledObject.
func (s *Store) Answer(name types.NamespacedName) load.Answer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.answer(name, s.Now())
}

func (s *Store) answer(name types.NamespacedName, now time.Time) load.Answer {
	f := s.forecasts[name]
	none := func(reason load.AnswerReason) load.Answer {
		return load.Answer{Pods: load.NoForecastPods, Reason: reason}
	}
	switch {
	case f == nil:
		return none(load.AnswerNotReceived)
	case f.GetWithheld() == agentv1.ForecastWithheld_FORECAST_WITHHELD_NOT_ACCURATE:
		return none(load.AnswerNotAccurate)
	case f.GetWithheld() != agentv1.ForecastWithheld_FORECAST_WITHHELD_UNSPECIFIED:
		return none(load.AnswerOff)
	case s.offset.Abs() > clockWrong:
		return none(load.AnswerClockWrong)
	case f.other != "":
		return none(load.AnswerReadByAnother)
	case f.changed != "":
		return none(load.AnswerTargetChanged)
	}
	until := f.GetValidUntil().AsTime()
	pods, ok := podsAt(f.Forecast, now)
	if !ok || !now.Before(until) {
		return none(load.AnswerExpired)
	}
	if f.max > 0 {
		pods = min(pods, f.max)
	}
	return load.Answer{Pods: max(pods, load.NoForecastPods), Reason: load.AnswerForecast, ValidUntil: &until}
}

func podsAt(f *agentv1.Forecast, now time.Time) (int32, bool) {
	since := now.Sub(f.GetStart().AsTime())
	if since < 0 {
		// The clocks can differ a little.
		return f.GetRuns()[0].GetPods(), since > -clockWrong
	}
	step := int64(since / f.GetStep().AsDuration())
	for _, r := range f.GetRuns() {
		if step -= int64(r.GetSteps()); step < 0 {
			return r.GetPods(), true
		}
	}
	return 0, false
}

// read notes that KEDA has asked. Others can ask for any name.
func (s *Store) read(name types.NamespacedName) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, known := s.reads[name]; known || s.forecasts[name] != nil {
		s.reads[name] = s.Now()
	}
}

// Start keeps the forecasts up to date until ctx is done.
func (s *Store) Start(ctx context.Context) error {
	s.loadAll(ctx)
	close(s.loaded)
	elected := s.Elected
	reloaded := s.Now()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-elected:
			// Another pod may have written until now.
			s.loadAll(ctx)
			close(s.ready)
			elected = nil
			s.lead(ctx)
			continue
		case <-time.After(s.timing.tick):
		}
		if elected == nil {
			s.lead(ctx)
		} else if now := s.Now(); now.Sub(reloaded) >= s.timing.reload {
			s.load(ctx)
			reloaded = now
		}
	}
}

func (s *Store) lead(ctx context.Context) {
	if err := s.compare(); err != nil {
		s.Log.Error(err, "Could not compare the forecasts with the ScaledObjects")
	}
	s.save(ctx)
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (*Store) NeedLeaderElection() bool { return false }

// scaled is a ScaledObject.
type scaled struct {
	agentlink.Scaled
	item *collect.Item
}

// compare finds out whether the forecasts are still for the ScaledObjects and workloads
// as they are now, and what the server has to know.
func (s *Store) compare() error {
	s.mu.RLock()
	wanted := make(map[types.NamespacedName]bool, len(s.forecasts))
	for name := range s.forecasts {
		wanted[name] = true
	}
	s.mu.RUnlock()

	var errs []error
	objects := map[types.NamespacedName]*scaled{}
	workloads := map[agentlink.Key]*collect.Item{}
	readers := map[types.NamespacedName]string{}
	known := false
	for _, c := range s.Collectors {
		if c.Capability != collect.CapabilityScaledObject {
			continue
		}
		known = c.Status().State == agentv1.CollectorState_COLLECTOR_STATE_ACTIVE
		c.Items(func(i *collect.Item) {
			o, err := agentlink.ScaledOf(i.Key.Namespace, i.Object.GetContent())
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", i.Key, err))
				return
			}
			if ns, of, ok := agentlink.ForecastOf(o.URL); o.Reads && ok {
				if from, by := (types.NamespacedName{Namespace: ns, Name: of}), nameOf(i.Key); from != by {
					readers[from] = max(readers[from], by.String())
				}
			}
			if name := nameOf(i.Key); wanted[name] || o.Reads {
				objects[name], workloads[o.Workload] = &scaled{o, i}, nil
			}
		})
	}
	if !known {
		return nil // What is known about them stays.
	}
	for _, c := range s.Collectors {
		c.Items(func(i *collect.Item) {
			if _, ok := workloads[i.Key]; ok {
				workloads[i.Key] = i
			}
		})
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.Now()
	for name, f := range s.forecasts {
		if by := readers[name]; by != f.other {
			if by != "" {
				s.Log.Info("Another ScaledObject reads the forecast of this one, so nobody gets it", "scaledObject", name.String(), "other", by)
			}
			s.forecasts[name] = &entry{Forecast: f.Forecast, changed: f.changed, max: f.max, other: by}
			s.touch(name, true)
		}
	}
	answers := make(map[agentlink.Key]collect.OwnObject, len(objects))
	for name, o := range objects {
		inputs, err := s.inputs.of(name, o.item, workloads[o.Workload])
		if err != nil {
			errs = append(errs, err)
		}
		if f := s.forecasts[name]; f != nil && (err == nil && inputs != "" || o.Max != f.max) {
			changed := f.changed
			if inputs != "" {
				if changed = inputs; inputs == f.GetInputs() {
					changed = ""
				}
			}
			if changed != f.changed || o.Max != f.max {
				s.forecasts[name] = &entry{Forecast: f.Forecast, changed: changed, max: o.Max, other: f.other}
				s.touch(name, true)
			}
		}
		if o.Reads {
			answers[agentlink.ForecastAnswerKey(name.Namespace, name.Name)] = s.report(name, o, now)
		}
	}
	s.forget(objects, now)
	return errors.Join(append(errs, s.Answers.Set(answers))...)
}

func (s *Store) report(name types.NamespacedName, o *scaled, now time.Time) collect.OwnObject {
	a := agentlink.ForecastAnswer{Kind: o.Workload.Kind, Name: o.Workload.Name, Reason: string(s.answer(name, now).Reason)}
	if f := s.forecasts[name]; f != nil {
		a.Changed = f.changed
	}
	stable := []any{a, false}
	if at, ok := s.reads[name]; !ok {
		s.reads[name] = time.Time{} // From now on, it is known.
	} else if !at.IsZero() {
		a.LastReadAt = new(at.UTC().Truncate(time.Second))
		stable[1] = true
	}
	return collect.OwnObject{Content: a, Stable: stable}
}

// forget removes what nobody asks for any more.
func (s *Store) forget(objects map[types.NamespacedName]*scaled, now time.Time) {
	gone := func(name types.NamespacedName) bool { return objects[name] == nil && s.forecasts[name] == nil }
	for name, f := range s.forecasts {
		if until := f.GetValidUntil(); until != nil && now.Sub(until.AsTime()) > keepExpired {
			delete(s.forecasts, name)
			s.touch(name, false)
		}
	}
	maps.DeleteFunc(s.reads, func(name types.NamespacedName, _ time.Time) bool { return gone(name) })
	maps.DeleteFunc(s.inputs, func(name types.NamespacedName, _ knownInputs) bool { return gone(name) })
}

func nameOf(k agentlink.Key) types.NamespacedName {
	return types.NamespacedName{Namespace: k.Namespace, Name: k.Name}
}

// inputsCache keeps what doesn't change for thousands of workloads.
type inputsCache map[types.NamespacedName]knownInputs

type knownInputs struct {
	object, workload [32]byte
	inputs           string
}

// of returns the inputs, or an empty text while the workload isn't known.
func (c inputsCache) of(name types.NamespacedName, object, workload *collect.Item) (string, error) {
	if workload == nil {
		return "", nil
	}
	if k := c[name]; k.inputs != "" && k.object == object.Stable && k.workload == workload.Stable {
		return k.inputs, nil
	}
	inputs, err := agentlink.ScalingInputs(object.Object.GetContent(), workload.Object.GetContent())
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	c[name] = knownInputs{object.Stable, workload.Stable, inputs}
	return inputs, nil
}

func sortedNames(m map[types.NamespacedName]*entry) []types.NamespacedName {
	return slices.SortedFunc(maps.Keys(m), func(a, b types.NamespacedName) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
}
