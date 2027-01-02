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

package alertlogs

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/sartorproj/sartor/internal/visible"
)

// maxExcerpts is how many containers an Excerpt has lines of.
const maxExcerpts = 3

// Excerpt has the last lines of some containers of an alert.
type Excerpt []ExcerptItem

// ExcerptItem has lines of one container.
type ExcerptItem struct {
	// From names the container.
	From  string
	Lines []string
}

// Excerpt returns at most this many of the lines that are stored for an alert. Those of containers
// before their last restart come first, because they say why it ended. It reads nothing in the
// cluster. ready is false as long as the logs can still come. Who sends the lines on has to record
// that.
func (s *Store) Excerpt(ctx context.Context, id string, lines int) (out Excerpt, ready bool, err error) {
	if s.Sealer == nil || lines <= 0 {
		return nil, true, nil // Nothing is ever stored.
	}
	a, err := s.Find(ctx, visible.Everything(), id)
	if errors.Is(err, ErrNotFound) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	logs, err := s.Logs(ctx, a)
	if err != nil {
		return nil, false, err
	}
	items := slices.DeleteFunc(slices.Clone(logs.Items), func(i Item) bool { return len(i.Lines) == 0 })
	slices.SortStableFunc(items, func(x, y Item) int {
		return cmp.Or(first(x.BeforeStart, y.BeforeStart), first(!x.Previous, !y.Previous), y.last().Compare(x.last()))
	})
	items = items[:min(len(items), maxExcerpts, lines)]
	for n, i := range items {
		// What one has less than its part is for the others.
		part := min(len(i.Lines), lines/(len(items)-n))
		lines -= part
		e := ExcerptItem{From: i.name().String()}
		for _, l := range i.Lines[len(i.Lines)-part:] {
			e.Lines = append(e.Lines, l.Text)
		}
		out = append(out, e)
	}
	return out, logs.Status != Pending, nil
}

// first puts what isn't so before what is.
func first(x, y bool) int {
	switch {
	case x == y:
		return 0
	case y:
		return -1
	}
	return 1
}
