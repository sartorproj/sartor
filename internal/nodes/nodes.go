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

// Package nodes has what an agent finds out about the nodes of its cluster and
// the pods on them, in the form in which it is sent and stored.
package nodes

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

const (
	// MaxSize is the largest snapshot, compressed. That is far more than a cluster
	// with 5,000 nodes and 150,000 pods has.
	MaxSize = 32 << 20
	// MaxFacts is the largest one before compression.
	MaxFacts = 256 << 20
)

// Snapshot is what was found at one time.
type Snapshot struct {
	// Data is a NodeFacts, compressed with gzip.
	Data []byte
	// CollectedAt is when the agent began to list the pods, by its own clock.
	CollectedAt time.Time
	// Partial is true when the agent couldn't read all kinds.
	Partial bool
}

// Writer builds the data of a snapshot from pieces, so that the whole is never in
// memory uncompressed.
type Writer struct {
	data    bytes.Buffer
	gzip    *gzip.Writer
	written int
}

// NewWriter returns a Writer for one snapshot.
func NewWriter() *Writer {
	w := &Writer{}
	w.gzip = gzip.NewWriter(&w.data)
	return w
}

// Add adds a piece. It can change strings in it that aren't valid UTF-8.
func (w *Writer) Add(piece *agentv1.NodeFacts) error {
	data, err := Marshal(piece)
	if err != nil {
		return err
	}
	w.written += len(data)
	if w.written > MaxFacts {
		return fmt.Errorf("the nodes and pods need more than %d MiB", MaxFacts>>20)
	}
	if _, err := w.gzip.Write(data); err != nil {
		return err
	}
	return w.check()
}

func (w *Writer) check() error {
	if w.data.Len() > MaxSize {
		return fmt.Errorf("the nodes and pods need more than %d MiB, compressed", MaxSize>>20)
	}
	return nil
}

// Finish returns the data.
func (w *Writer) Finish() ([]byte, error) {
	if err := w.gzip.Close(); err != nil {
		return nil, err
	}
	return bytes.Clone(w.data.Bytes()), w.check()
}

// Marshal encodes a message, always in the same way. Kubernetes keeps strings that
// aren't valid UTF-8, which can't be encoded: they are changed in m.
func Marshal(m proto.Message) ([]byte, error) {
	o := proto.MarshalOptions{Deterministic: true}
	data, err := o.Marshal(m)
	if err != nil {
		repair(m.ProtoReflect())
		data, err = o.Marshal(m)
	}
	return data, err
}

// repair makes all strings of a message valid.
func repair(m protoreflect.Message) {
	valid := func(v protoreflect.Value) protoreflect.Value {
		return protoreflect.ValueOfString(strings.ToValidUTF8(v.String(), "\uFFFD"))
	}
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		text, message := f.Kind() == protoreflect.StringKind, f.Message() != nil
		switch {
		case f.IsMap() && f.MapValue().Kind() == protoreflect.StringKind:
			v.Map().Range(func(k protoreflect.MapKey, value protoreflect.Value) bool {
				v.Map().Set(k, valid(value))
				return true
			})
		case f.IsMap():
		case f.IsList():
			for i := range v.List().Len() {
				if text {
					v.List().Set(i, valid(v.List().Get(i)))
				} else if message {
					repair(v.List().Get(i).Message())
				}
			}
		case text:
			m.Set(f, valid(v))
		case message:
			repair(v.Message())
		}
		return true
	})
}

// Check reports whether data can be decompressed completely and isn't too large.
func Check(data []byte) error {
	return decompress(io.Discard, data)
}

func decompress(to io.Writer, data []byte) error {
	if len(data) > MaxSize {
		return errTooLarge
	}
	r, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	n, err := io.Copy(to, io.LimitReader(r, MaxFacts+1))
	if err == nil && n > MaxFacts {
		err = errTooLarge
	}
	return err
}

// Decode returns the facts in the data of a snapshot.
func Decode(data []byte) (*agentv1.NodeFacts, error) {
	var b bytes.Buffer
	if err := decompress(&b, data); err != nil {
		return nil, err
	}
	facts := &agentv1.NodeFacts{}
	if err := proto.Unmarshal(b.Bytes(), facts); err != nil {
		return nil, err
	}
	return facts, nil
}

// Parts returns the messages for a snapshot, with at most size bytes of data each.
func (s *Snapshot) Parts(size int) []*agentv1.NodeSnapshot {
	var parts []*agentv1.NodeSnapshot
	for rest := s.Data; len(rest) > 0; {
		n := min(size, len(rest))
		parts = append(parts, &agentv1.NodeSnapshot{Data: rest[:n:n]})
		rest = rest[n:]
	}
	if len(parts) == 0 {
		return nil
	}
	parts[0].First, parts[0].CollectedAt, parts[0].Partial = true, timestamppb.New(s.CollectedAt), s.Partial
	parts[len(parts)-1].Last = true
	return parts
}

var errTooLarge = errors.New("it is too large")

// Assembler puts snapshots together again.
type Assembler struct {
	// next is the snapshot that is arriving, or nil.
	next *Snapshot
}

// Add takes the next part. It returns the snapshot with the last part, and an
// error when a snapshot can't be used. What still comes of that one is ignored.
func (a *Assembler) Add(part *agentv1.NodeSnapshot) (*Snapshot, error) {
	if part.GetFirst() {
		a.next = nil
		if err := part.GetCollectedAt().CheckValid(); err != nil {
			return nil, fmt.Errorf("it has no time: %w", err)
		}
		a.next = &Snapshot{CollectedAt: part.GetCollectedAt().AsTime(), Partial: part.GetPartial()}
	}
	if a.next == nil {
		return nil, nil
	}
	if len(a.next.Data)+len(part.GetData()) > MaxSize {
		a.next = nil
		return nil, errTooLarge
	}
	a.next.Data = append(a.next.Data, part.GetData()...)
	if !part.GetLast() {
		return nil, nil
	}
	done := a.next
	a.next = nil
	if err := Check(done.Data); err != nil {
		return nil, err
	}
	return done, nil
}
