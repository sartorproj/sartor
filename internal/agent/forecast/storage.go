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

package forecast

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"time"

	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"

	"github.com/sartorproj/sartor/internal/agentlink"
)

const (
	// pieces is how many ConfigMaps there are at most. Their names are in the role of
	// the agent, so that it can't read others.
	pieces      = 8
	pieceName   = "sartor-agent-forecasts-%d"
	pieceField  = "forecasts.json.gz"
	maxPiece    = 512 << 10
	maxUnpacked = 64 << 20

	requestTimeout = 10 * time.Second
	loadTries      = 6
)

// errContent means that a ConfigMap was read, but not what is in it.
var errContent = errors.New("the content can't be read")

// ConfigMaps returns their names.
func ConfigMaps() []string {
	names := make([]string, pieces)
	for i := range names {
		names[i] = fmt.Sprintf(pieceName, i)
	}
	return names
}

// piece is one of the ConfigMaps.
type piece struct {
	// changed is whether it has to be written, and soon whether that can't wait long.
	changed, soon bool
	tried         time.Time
	full          bool
}

// storedForecast is an entry in a ConfigMap.
type storedForecast struct {
	Forecast []byte `json:"forecast"`
	Changed  string `json:"changed,omitempty"`
	Max      int32  `json:"max,omitempty"`
	Other    string `json:"other,omitempty"`
}

func pieceOf(name types.NamespacedName) int {
	h := fnv.New32a()
	_, _ = io.WriteString(h, name.String())
	return int(h.Sum32() % pieces)
}

// touch notes that a forecast is another one than the stored one.
func (s *Store) touch(name types.NamespacedName, soon bool) {
	p := &s.pieces[pieceOf(name)]
	p.changed, p.soon = true, p.soon || soon
}

// loadAll is load that tries a few times while the API server doesn't answer. Without
// the stored forecasts, there would be none for any of them.
func (s *Store) loadAll(ctx context.Context) {
	for try := 1; !s.load(ctx) && try < loadTries; try++ {
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.timing.tick):
		}
	}
}

// load reads what is stored, and returns false when the API server didn't answer. What
// can't be read stays as it is.
func (s *Store) load(ctx context.Context) bool {
	answered := true
	for i := range pieces {
		list, err := s.loadPiece(ctx, i)
		if err != nil {
			s.Log.Error(err, "Could not read stored forecasts")
			answered = answered && errors.Is(err, errContent)
			continue
		}
		s.mu.Lock()
		for name := range s.forecasts {
			if pieceOf(name) == i && list[name] == nil {
				delete(s.forecasts, name)
			}
		}
		for name, e := range list {
			s.forecasts[name] = e
		}
		stored.Set(float64(len(s.forecasts)))
		s.mu.Unlock()
	}
	return answered
}

func (s *Store) loadPiece(ctx context.Context, i int) (map[types.NamespacedName]*entry, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var m corev1.ConfigMap
	name := fmt.Sprintf(pieceName, i)
	err := s.Client.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: name}, &m)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the ConfigMap %s: %w", name, err)
	}
	out, err := unpack(m.BinaryData[pieceField])
	if err != nil {
		return nil, fmt.Errorf("the ConfigMap %s: %w: %w", name, errContent, err)
	}
	return out, nil
}

func unpack(data []byte) (map[types.NamespacedName]*entry, error) {
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	text, err := io.ReadAll(io.LimitReader(r, maxUnpacked))
	if err != nil {
		return nil, err
	}
	var list []storedForecast
	if err := json.Unmarshal(text, &list); err != nil {
		return nil, err
	}
	out := make(map[types.NamespacedName]*entry, len(list))
	for _, item := range list {
		f := &agentv1.Forecast{}
		if err := proto.Unmarshal(item.Forecast, f); err != nil {
			return nil, err
		}
		if err := check(f); err != nil {
			return nil, fmt.Errorf("the forecast for %s/%s: %w", f.GetNamespace(), f.GetScaledObject(), err)
		}
		out[types.NamespacedName{Namespace: f.GetNamespace(), Name: f.GetScaledObject()}] = &entry{
			Forecast: f, changed: item.Changed, max: item.Max, other: item.Other,
		}
	}
	return out, nil
}

// save writes the pieces that are due.
func (s *Store) save(ctx context.Context) {
	for i := range pieces {
		s.mu.Lock()
		p := &s.pieces[i]
		wait := s.timing.later
		if p.soon {
			wait = s.timing.soon
		}
		now := s.Now()
		if !p.changed || now.Sub(p.tried) < wait {
			s.mu.Unlock()
			continue
		}
		before := *p
		data, left, err := s.pack(i)
		if left > 0 && !p.full {
			s.Log.Info("There are too many forecasts to store all of them. After a restart, the agent has the others when it is connected to the server",
				"left", left)
		}
		*p = piece{tried: now, full: left > 0}
		s.mu.Unlock()
		if err == nil {
			err = s.write(ctx, fmt.Sprintf(pieceName, i), data)
		}
		if err != nil {
			s.Log.Error(err, "Could not store forecasts, trying again")
			s.mu.Lock()
			p.changed, p.soon = true, p.soon || before.soon
			s.mu.Unlock()
		}
	}
}

// pack returns the content of a piece, and how many forecasts have no room in it.
func (s *Store) pack(i int) (data []byte, left int, err error) {
	var list []storedForecast
	for _, name := range sortedNames(s.forecasts) {
		if pieceOf(name) != i {
			continue
		}
		e := s.forecasts[name]
		f, err := proto.MarshalOptions{Deterministic: true}.Marshal(e.Forecast)
		if err != nil {
			return nil, 0, err
		}
		list = append(list, storedForecast{Forecast: f, Changed: e.changed, Max: e.max, Other: e.other})
	}
	for {
		data, err = compressed(list)
		if err != nil || len(data) <= maxPiece {
			return data, left, err
		}
		fits := len(list) * maxPiece / len(data) * 9 / 10
		left += len(list) - fits
		list = list[:fits]
	}
}

func compressed(v any) ([]byte, error) {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		return nil, err
	}
	err := w.Close()
	return b.Bytes(), err
}

func (s *Store) write(ctx context.Context, name string, data []byte) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	var m corev1.ConfigMap
	err := s.Client.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: name}, &m)
	switch {
	case apierrors.IsNotFound(err):
		m = corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: name, Labels: map[string]string{agentlink.ManagedByLabel: agentlink.ManagedByAgent}},
			BinaryData: map[string][]byte{pieceField: data},
		}
		err = s.Client.Create(ctx, &m)
	case err == nil && bytes.Equal(m.BinaryData[pieceField], data):
		return nil
	case err == nil:
		m.BinaryData = map[string][]byte{pieceField: data}
		err = s.Client.Update(ctx, &m)
	}
	if err != nil {
		return fmt.Errorf("the ConfigMap %s: %w", name, err)
	}
	return nil
}
