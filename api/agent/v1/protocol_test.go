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

package agentv1_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
)

// Think twice before adding a message to this list: an agent does what it says with its
// own permissions. Only the last five can change pods or nodes.
func TestProtocol_WhatTheServerCanAsk(t *testing.T) {
	fields := (&agentv1.ConnectResponse{}).ProtoReflect().Descriptor().Oneofs().ByName("message").Fields()
	got := make([]string, 0, fields.Len())
	for i := range fields.Len() {
		got = append(got, string(fields.Get(i).Name()))
	}
	assert.ElementsMatch(t, []string{
		"welcome", "refused", "ack", "heartbeat_reply", "resync_request", "settings", "certificate_issued",
		"query", "cancel_query", "tailoring_status", "reconnect", "set_mark", "recorder_settings", "forecasts",
		"apply_change", "undo_change", "set_brake", "start_drain", "stop_drain",
	}, got)
}
