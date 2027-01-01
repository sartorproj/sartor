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

package record

import (
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

const (
	// maxBuffered and maxBufferedBytes are how much is kept while the server is away.
	maxBuffered      = 5000
	maxBufferedBytes = 8 << 20
)

type buffered struct {
	change *agentv1.RecordedChange
	size   int
	// sent is the number of the message it was sent with, or 0.
	sent uint64
}

// buffer has the changes that the server hasn't confirmed, the oldest first.
type buffer struct {
	changes  []buffered
	size     int
	maxCount int
	maxSize  int
	// losses are those that the server hasn't confirmed. One that was sent stays as it is,
	// so that the server knows it again.
	losses []loss
}

// loss is how many changes there was no room for.
type loss struct {
	count    uint64
	from, to time.Time
	// told is whether it was sent on any connection, and sent the number of the message on
	// this one, or 0.
	told bool
	sent uint64
}

func (b *buffer) lose(at time.Time) {
	if n := len(b.losses); n == 0 || b.losses[n-1].told {
		b.losses = append(b.losses, loss{from: at, to: at})
	}
	l := &b.losses[len(b.losses)-1]
	if at.Before(l.from) {
		l.from = at
	}
	if at.After(l.to) {
		l.to = at
	}
	l.count++
}

func newBuffer() buffer { return buffer{maxCount: maxBuffered, maxSize: maxBufferedBytes} }

func (b *buffer) add(c *agentv1.RecordedChange) {
	e := buffered{change: c, size: proto.Size(c) + 4}
	b.changes = append(b.changes, e)
	b.size += e.size
	recorded.WithLabelValues(kindName(c.GetKind())).Inc()
	for len(b.changes) > b.maxCount || b.size > b.maxSize {
		b.drop(b.leastImportant())
	}
	waiting.Set(float64(len(b.changes)))
}

// leastImportant returns the oldest event. What was sent already comes last, because the
// server may have it.
func (b *buffer) leastImportant() int {
	first := -1
	for i, e := range b.changes {
		if e.sent != 0 {
			continue
		}
		if e.change.GetKind() == agentv1.ChangeKind_CHANGE_KIND_KUBERNETES_EVENT {
			return i
		}
		if first < 0 {
			first = i
		}
	}
	return max(first, 0)
}

func (b *buffer) drop(i int) {
	e := b.changes[i]
	b.changes = append(b.changes[:i], b.changes[i+1:]...)
	b.size -= e.size
	b.lose(e.change.GetAt().AsTime())
	lost.Inc()
}

// take puts what wasn't sent into a batch of at most size bytes, which gets the number of
// the message it is sent with. more says that there is something left.
func (b *buffer) take(batch *agentv1.ChangeBatch, size int, number uint64) (more bool) {
	if i := slices.IndexFunc(b.losses, func(l loss) bool { return l.sent == 0 }); i >= 0 {
		l := &b.losses[i]
		batch.Dropped, batch.DroppedFrom, batch.DroppedTo = l.count, timestamppb.New(l.from), timestamppb.New(l.to)
		l.told, l.sent = true, number
		more = i+1 < len(b.losses) // There is room for one in a batch.
	}
	for i := range b.changes {
		e := &b.changes[i]
		if e.sent != 0 {
			continue
		}
		if len(batch.GetChanges()) > 0 && size < e.size {
			return true
		}
		size -= e.size
		e.sent = number
		batch.Changes = append(batch.Changes, e.change)
	}
	return more
}

// confirm forgets what the server has.
func (b *buffer) confirm(number uint64) {
	kept := b.changes[:0]
	for _, e := range b.changes {
		if e.sent != 0 && e.sent <= number {
			b.size -= e.size
			continue
		}
		kept = append(kept, e)
	}
	clear(b.changes[len(kept):])
	b.changes = kept
	b.losses = slices.DeleteFunc(b.losses, func(l loss) bool { return l.sent != 0 && l.sent <= number })
	waiting.Set(float64(len(b.changes)))
}

// again makes everything that wasn't confirmed be sent once more.
func (b *buffer) again() {
	for i := range b.changes {
		b.changes[i].sent = 0
	}
	for i := range b.losses {
		b.losses[i].sent = 0
	}
}
