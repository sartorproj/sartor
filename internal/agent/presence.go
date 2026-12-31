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

package agent

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// presence tells the Tailorings whether results come from the server. A short
// interruption changes nothing about a recommendation, so it isn't mentioned.
type presence struct {
	mu           sync.Mutex
	connectedNow bool
	since        time.Time
	refusal      string
}

func (p *presence) connected() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.connectedNow, p.refusal = true, ""
}

func (p *presence) disconnected() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.connectedNow, p.since = false, time.Now()
}

func (p *presence) refused(message string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refusal = message
}

// state returns what the Tailorings should say, and since when there is no
// connection. known is false while it is too early to say that the server is away.
func (p *presence) state(away time.Duration) (connected bool, message string, since time.Time, known bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.connectedNow:
		return true, "", time.Time{}, true
	case p.refusal != "":
		return false, "The server refused the agent: " + p.refusal, p.since, true
	case time.Since(p.since) >= away:
		return false, fmt.Sprintf("The agent has not been connected to the server since %s.", p.since.UTC().Format(time.RFC3339)), p.since, true
	}
	return false, "", time.Time{}, false
}

func (p *presence) run(ctx context.Context, o Options, t timing) {
	// A result makes a Tailoring say that the agent is connected. So a connection
	// between two rounds counts, even if the text is the same after it.
	type said struct {
		up      bool
		message string
		since   time.Time
	}
	var last *said
	for {
		if up, message, since, known := p.state(t.away); known {
			if now := (said{up, message, since}); last == nil || now != *last {
				if err := o.Status.Connected(ctx, up, message); err == nil {
					last = &now
				} else if ctx.Err() == nil {
					o.Log.Error(err, "Could not write into the Tailorings whether the server is connected")
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(t.sync):
		}
	}
}
