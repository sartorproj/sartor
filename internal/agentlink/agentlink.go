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

// Package agentlink has what both ends of the connection between the server and
// an agent must agree on, besides the messages themselves.
package agentlink

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/util/version"

	agentv1 "github.com/sartorproj/sartor/api/agent/v1"
	"github.com/sartorproj/sartor/internal/token"
)

// TokenPrefix is how bootstrap tokens begin.
const TokenPrefix = "sbt_"

// TokenID returns the part of a bootstrap token that isn't secret.
func TokenID(secret string) (string, bool) { return token.ID(TokenPrefix, secret) }

// ControllerLease is the name of the Lease that the leader of the controllers holds.
const ControllerLease = "fd3f361c.sartorproj.io"

// KindTailoringStatus is the kind of the objects with what a controller has left
// in the status of a Tailoring. They have the name of the Tailoring.
const KindTailoringStatus = "TailoringStatus"

// KindPodStarts is the kind of the objects with how long new pods of a workload took to
// be ready.
const KindPodStarts = "PodStarts"

// PodStarts is the content of such an object.
type PodStarts struct {
	Starts []PodStart `json:"starts"`
}

// PodStart is one of them. It has no name, because nobody needs it.
type PodStart struct {
	// At is when the pod was created.
	At            time.Time `json:"at"`
	Seconds       int64     `json:"seconds"`
	WaitedForNode bool      `json:"waitedForNode,omitempty"`
}

// PodStartsKey returns the key of the starts of a workload. No object in Kubernetes has
// a name with a colon.
func PodStartsKey(namespace, kind, name string) Key {
	return Key{Group: "autoscaling.sartorproj.io", Kind: KindPodStarts, Namespace: namespace, Name: kind + ":" + name}
}

// What agents can do. A server uses only what an agent has.
const (
	CapabilitySnapshot    = "snapshot/v1"
	CapabilityPromQL      = "query.promql/v1"
	CapabilityClickHouse  = "query.clickhouse/v1"
	CapabilityStatus      = "tailoring-status/v1"
	CapabilityCertificate = "certificate-renewal/v1"
	CapabilityOOMPatching = "oom-patching/v1"
	// CapabilityMark is to keep a mark of the database.
	CapabilityMark = "database-mark/v1"
	// CapabilityNodes is that of an agent that can collect nodes and pods, also when
	// that is turned off, and of a server that stores them.
	CapabilityNodes = "collector.nodes/v1"
	// CapabilityChanges is that of an agent that can record what changes in its
	// cluster, also when that is turned off, and of a server that stores it.
	CapabilityChanges = "recorder.changes/v1"
	// CapabilityPodLogs is that of an agent that can read the logs of a pod, also when
	// that is turned off.
	CapabilityPodLogs = "query.pod-logs/v1"
	// CapabilityKargo is that of the collectors for the promotions of Kargo.
	CapabilityKargo = "collector.kargo/v1"
	// CapabilityApply is that of an agent that can change the cpu and memory of pods, and
	// has everything it needs for it.
	CapabilityApply = "apply/v1"
	// CapabilityResize is that of a cluster whose API can change the cpu and memory of running
	// pods, and CapabilityNoResize of one whose API can't. An agent that has neither hasn't
	// found out, or is older than both.
	CapabilityResize   = "cluster.resize/v1"
	CapabilityNoResize = "cluster.no-resize/v1"
	// CapabilityNewPods is that of a cluster whose API lets an admission policy give new pods
	// other values than their workload has.
	CapabilityNewPods = "cluster.new-pods/v1"
	// CapabilityForecast is that of an agent that answers KEDA with forecasts.
	CapabilityForecast = "forecast.serve/v1"
	// CapabilityDrain is that of an agent that can empty a node. It only has it where that
	// was turned on.
	CapabilityDrain = "drain/v1"
)

// PodLogsNotStarted is the message of an agent for a container that has no log, because
// it hasn't started. The server doesn't show other messages of agents about logs.
const PodLogsNotStarted = "the container hasn't started"

const (
	// MaxMessage is the largest message that is accepted.
	MaxMessage = 1 << 20
	// MaxObject is the largest object that is sent, which leaves room for the
	// rest of the message.
	MaxObject = MaxMessage - 64<<10
	// MaxUnacknowledged is how many messages an agent sends without an Ack. The
	// server keeps no more in memory.
	MaxUnacknowledged = 8

	// HeartbeatInterval is short enough for proxies that close connections after
	// a minute without data.
	HeartbeatInterval = 20 * time.Second
	// SilentIntervals is after how many heartbeat intervals without any message
	// the other side is gone.
	SilentIntervals = 3

	// MaxQueries is how many queries an agent runs at once.
	MaxQueries = 4
	// MaxQueryTime is how long a query can take.
	MaxQueryTime = 60 * time.Second
	// MaxQueryResult is the largest answer to a query.
	MaxQueryResult = 16 << 20
	// MaxQueryTable is the largest table that is sent along with a query, before it is
	// compressed.
	MaxQueryTable = 16 << 20
	// QueryChunk is the largest part of an answer in one message.
	QueryChunk = 256 << 10
)

// Key identifies an object of a cluster.
type Key struct {
	Group, Kind, Namespace, Name string
}

// KeyOf returns the key in a message.
func KeyOf(k *agentv1.ObjectKey) Key {
	return Key{Group: k.GetGroup(), Kind: k.GetKind(), Namespace: k.GetNamespace(), Name: k.GetName()}
}

// Proto returns the key for a message.
func (k Key) Proto() *agentv1.ObjectKey {
	return &agentv1.ObjectKey{Group: k.Group, Kind: k.Kind, Namespace: k.Namespace, Name: k.Name}
}

func (k Key) String() string {
	return fmt.Sprintf("%s %s/%s", k.Kind, k.Namespace, k.Name)
}

// Digest is a hash of a set of objects. The zero value is that of no objects.
type Digest [sha256.Size]byte

// Toggle adds an object with this hash to the set, or removes it.
func (d *Digest) Toggle(k Key, hash []byte) {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(k.Group), []byte(k.Kind), []byte(k.Namespace), []byte(k.Name), hash} {
		_ = binary.Write(h, binary.BigEndian, uint64(len(part)))
		_, _ = h.Write(part)
	}
	for i, b := range h.Sum(nil) {
		d[i] ^= b
	}
}

// supportedBehind is how many minor versions an agent can be behind.
const supportedBehind = 2

// TooOld tells whether the server is too new for an agent, and which version the
// agent needs at least. Versions that aren't numbers, like those of development
// builds, are never too old.
func TooOld(server, agent string) (minimum string, tooOld bool) {
	s, err := version.ParseGeneric(server)
	if err != nil {
		return "", false
	}
	// The minor versions of the last major version aren't known here, so shortly
	// after a new one all of them are accepted.
	oldest := version.MajorMinor(s.Major(), 0)
	switch {
	case s.Minor() >= supportedBehind:
		oldest = version.MajorMinor(s.Major(), s.Minor()-supportedBehind)
	case s.Major() > 0:
		oldest = version.MajorMinor(s.Major()-1, 0)
	}
	minimum = fmt.Sprintf("%d.%d", oldest.Major(), oldest.Minor())
	a, err := version.ParseGeneric(agent)
	return minimum, err == nil && version.MajorMinor(a.Major(), a.Minor()).LessThan(oldest)
}

// Older reports whether an agent is older than the server. ok is false when one
// of the versions isn't a number.
func Older(agent, server string) (older, ok bool) {
	a, agentErr := version.ParseGeneric(agent)
	s, serverErr := version.ParseGeneric(server)
	if agentErr != nil || serverErr != nil {
		return false, false
	}
	return a.LessThan(s), true
}
