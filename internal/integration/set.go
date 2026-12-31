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

package integration

import (
	"iter"
	"slices"
)

// Set has what became of every provider on this server.
type Set struct{ all []Configured }

// Load configures the providers. One with wrong settings doesn't stop the others: its
// error is in Configured.Err.
func Load(providers []Provider, lookup func(string) (string, bool), deps Deps) *Set {
	s := &Set{}
	for _, p := range providers {
		own := deps
		own.Log = deps.Log.WithName(p.Descriptor.ID)
		s.all = append(s.all, p.Configure(lookup, own))
	}
	return s
}

// All returns every provider, also those that aren't configured. A nil Set has none.
func (s *Set) All() []Configured {
	if s == nil {
		return nil
	}
	return slices.Clone(s.all)
}

// Get returns the provider with this id.
func (s *Set) Get(id string) (Configured, bool) {
	for _, c := range s.All() {
		if c.Descriptor.ID == id {
			return c, true
		}
	}
	return Configured{}, false
}

// Each returns the ids and instances of those that are configured and implement T, such
// as Messenger.
func Each[T any](s *Set) iter.Seq2[string, T] {
	return func(yield func(string, T) bool) {
		for _, c := range s.All() {
			if i, ok := c.Instance.(T); ok && !yield(c.Descriptor.ID, i) {
				return
			}
		}
	}
}

// Find returns the instance with this id as T, if it is configured and implements it.
func Find[T any](s *Set, id string) (instance T, ok bool) {
	for other, i := range Each[T](s) {
		if other == id {
			return i, true
		}
	}
	return instance, false
}
