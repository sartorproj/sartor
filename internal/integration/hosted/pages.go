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

package hosted

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/sartorproj/sartor/internal/safehttp"
)

const (
	// maxAlone is how large the answer with a single object can be. There is only one of
	// them at a time, so it can be larger than others.
	maxAlone = 8 * safehttp.MaxResponse
	// growAfter is after how many pages a larger one is tried again.
	growAfter = 4
)

// Pages reads lists whose objects can be so large that fewer of them fit in an answer.
type Pages struct {
	api *API
	max int

	mu   sync.Mutex
	size int
	// fitted is how many pages of this size there were.
	fitted int
}

// NewPages returns the lists of an API, with at most this many objects on a page.
func NewPages(api *API, most int) *Pages { return &Pages{api: api, max: most, size: most} }

// Get reads a page with at most this many objects, at the path that it gets for a number of
// them. The error is safehttp.ErrTooLarge when a single object is too large, and start is
// the beginning of that answer. The one after it can be read then.
func (p *Pages) Get(ctx context.Context, most int, path func(size int) (string, error), into any) (at time.Time, start []byte, err error) {
	for {
		size := min(p.next(), most)
		address, err := path(size)
		if err != nil {
			return time.Time{}, nil, err
		}
		limit := safehttp.MaxResponse
		if size == 1 {
			limit = maxAlone
		}
		at, start, err = p.api.get(ctx, address, into, limit)
		p.learn(size, err)
		if size == 1 || !errors.Is(err, safehttp.ErrTooLarge) {
			return at, start, err
		}
	}
}

func (p *Pages) next() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.size
}

func (p *Pages) learn(size int, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch tooLarge := errors.Is(err, safehttp.ErrTooLarge); {
	case tooLarge && size == 1:
		// It was because of this one, which is left out.
		p.size, p.fitted = p.max, 0
	case tooLarge:
		p.size, p.fitted = size/2, 0
	case err == nil && p.size < p.max:
		if p.fitted++; p.fitted >= growAfter {
			p.size, p.fitted = min(p.max, 2*p.size), 0
		}
	}
}
