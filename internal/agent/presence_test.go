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
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

// saidStatus keeps what the Tailorings were told about the connection.
type saidStatus struct{ said []string }

func (s *saidStatus) Write(context.Context, *agentv1.TailoringStatus) error { return nil }

func (s *saidStatus) Connected(_ context.Context, up bool, message string) error {
	if up {
		message = "connected"
	}
	s.said = append(s.said, message)
	return nil
}

// A result that came with a connection between two rounds has made its Tailoring
// say "connected", so the same text has to be written again.
func TestPresence_ConnectionBetweenRounds(t *testing.T) {
	const refused = "The server refused the agent: revoked"
	for name, test := range map[string]struct {
		away time.Duration
		end  func(*presence)
		want string
	}{
		"away in the same second": {0, func(*presence) {}, "The agent has not been connected to the server since 2000-01-01T00:00:00Z."},
		"refused again":           {time.Hour, func(p *presence) { p.refused("revoked") }, refused},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, status := &presence{since: time.Now()}, &saidStatus{}
				test.end(p)
				go p.run(t.Context(), Options{Status: status}, timing{away: test.away, sync: 100 * time.Millisecond})
				time.Sleep(250 * time.Millisecond)
				synctest.Wait()
				assert.Equal(t, []string{test.want}, status.said, "only once without a change")

				p.connected()
				time.Sleep(10 * time.Millisecond)
				p.disconnected()
				test.end(p)
				time.Sleep(250 * time.Millisecond)
				synctest.Wait()
				assert.Equal(t, []string{test.want, test.want}, status.said)
			})
		})
	}
}
