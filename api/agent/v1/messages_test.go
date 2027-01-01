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

package agentv1

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestMessagesToAgents names everything that a server can send to an agent. None of it changes a
// workload. Three are about the cpu and memory of pods, and an agent refuses them unless
// somebody has turned that on in its cluster with --apply-namespaces.
func TestMessagesToAgents(t *testing.T) {
	fields := (&ConnectResponse{}).ProtoReflect().Descriptor().Fields()
	names := make([]string, 0, fields.Len())
	for i := range fields.Len() {
		names = append(names, string(fields.Get(i).Name()))
	}
	assert.ElementsMatch(t, []string{
		"welcome", "refused", "ack", "heartbeat_reply", "resync_request", "settings", "certificate_issued", "query", "cancel_query",
		"tailoring_status", "reconnect", "set_mark",
		// Only a time, since which the agent looks for rollouts.
		"recorder_settings",
		"apply_change", "undo_change", "set_brake",
		// Only numbers that the agent answers KEDA. They count once the ScaledObject has the trigger, which
		// Sartor adds only over Git. KEDA then scales on them without Git, but within the limits of the
		// ScaledObject, and without a formula never to fewer pods than its other triggers ask for.
		"forecasts",
		// They cordon a node and evict its pods, and an agent without --drain-nodes refuses them.
		"start_drain", "stop_drain",
	}, names)
}
