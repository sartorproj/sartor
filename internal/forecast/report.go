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

// Package forecast predicts the cpu load of a workload, turns it into a number of
// pods, and tests on past load whether starting pods earlier would have helped. It
// knows neither Kubernetes nor the database.
package forecast

import (
	"time"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
)

// State says what became of the forecast of a workload.
type State string

// The states.
const (
	// StateChecking means that the first check hasn't run yet.
	StateChecking State = "checking"
	// StateNotCovered means that something about the workload has to change first.
	StateNotCovered State = "notCovered"
	// StateWaiting means that something is missing that comes with time.
	StateWaiting State = "waiting"
	// StateNotGoodEnough means that the last check failed.
	StateNotGoodEnough State = "notGoodEnough"
	// StateReady means that all checks passed.
	StateReady State = "ready"
	// StatePaused means that a forecast that was ready became too inaccurate or
	// too expensive. It is ready again when all checks pass.
	StatePaused State = "paused"
)

// Code names a reason. Clients act on codes, so they never change.
type Code string

// The reasons.
const (
	NoAgent             Code = "NoAgent"
	AgentTooOld         Code = "AgentTooOld"
	NoKeda              Code = "NoKeda"
	KedaTooOld          Code = "KedaTooOld"
	PlainHPA            Code = "PlainHPA"
	ScalesToZero        Code = "ScalesToZero"
	HasFormula          Code = "HasFormula"
	Paused              Code = "Paused"
	SeveralAutoscalers  Code = "SeveralAutoscalers"
	FixedReplicas       Code = "FixedReplicas"
	NoCPUTrigger        Code = "NoCPUTrigger"
	Constrained         Code = "Constrained"
	NotEnoughHistory    Code = "NotEnoughHistory"
	NoRepeatingPattern  Code = "NoRepeatingPattern"
	NotAccurate         Code = "NotAccurate"
	NoGain              Code = "NoGain"
	TooManyExtraPods    Code = "TooManyExtraPods"
	StartsTooSlowly     Code = "StartsTooSlowly"
	RequestNotConfirmed Code = "RequestNotConfirmed"
	MetricsUnavailable  Code = "MetricsUnavailable"
)

// The reasons of a Trigger, besides AgentTooOld.
const (
	ForecastNotReady  Code = "ForecastNotReady"
	NoAddress         Code = "NoAddress"
	WriteBackOff      Code = "WriteBackOff"
	NotInGit          Code = "NotInGit"
	NotEditable       Code = "NotEditable"
	SharedFile        Code = "SharedFile"
	PullRequestClosed Code = "PullRequestClosed"
	NotAnalyzed       Code = "NotAnalyzed"
	NotDeployed       Code = "NotDeployed"
	// RemovalProposed means that the open pull request takes the trigger out.
	RemovalProposed Code = "RemovalProposed"
	NeverRead       Code = "NeverRead"
	NotReadAnyMore  Code = "NotReadAnyMore"
)

// Reason says why a forecast isn't ready.
type Reason struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
}

// Method is a way to forecast.
type Method string

// The methods.
const (
	// MethodSameTime takes the load at the same time in the last two weeks.
	MethodSameTime Method = "sameTime"
	MethodSARIMA   Method = "sarima"
)

// LeadSource says where a Lead comes from.
type LeadSource string

// The sources of a Lead.
const (
	LeadMeasured LeadSource = "measured"
	LeadDefault  LeadSource = "default"
)

// Lead is how far ahead pods have to be started.
type Lead struct {
	Minutes int32      `json:"minutes"`
	Source  LeadSource `json:"source"`
	// Pods is how many starts were measured, and WaitedForNode how many of them
	// had to wait for a node.
	Pods          int32 `json:"pods"`
	WaitedForNode int32 `json:"waitedForNode"`
}

// Limits are what a forecast has to keep.
type Limits struct {
	MaxErrorPercent         int32 `json:"maxErrorPercent"`
	MaxExtraPodHoursPercent int32 `json:"maxExtraPodHoursPercent"`
}

// Replay is what the forecast would have changed in a past week.
type Replay struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// BadMinutesBefore are those with too few pods with live load alone, and
	// BadMinutesAfter those with live load and forecast.
	BadMinutesBefore     int32   `json:"badMinutesBefore"`
	BadMinutesAfter      int32   `json:"badMinutesAfter"`
	PodHoursBefore       float64 `json:"podHoursBefore"`
	PodHoursAfter        float64 `json:"podHoursAfter"`
	ExtraPodHoursPercent float64 `json:"extraPodHoursPercent"`
	// ExtraCost depends on the prices, so it is never saved.
	ExtraCost *Cost `json:"extraCost,omitempty"`
}

// Cost is an amount of money.
type Cost struct {
	PerMonth float64 `json:"perMonth"`
	Currency string  `json:"currency,omitempty"`
}

// Report is what is known about the forecast of a workload.
type Report struct {
	Mode         autoscalingv1alpha1.ForecastMode `json:"mode"`
	State        State                            `json:"state"`
	Reasons      []Reason                         `json:"reasons"`
	Method       *Method                          `json:"method,omitempty"`
	ErrorPercent *float64                         `json:"errorPercent,omitempty"`
	Limits       Limits                           `json:"limits"`
	Lead         *Lead                            `json:"lead,omitempty"`
	Replay       *Replay                          `json:"replay,omitempty"`
	Pods         *int32                           `json:"pods,omitempty"`
	CheckedAt    *time.Time                       `json:"checkedAt,omitempty"`
	ForecastAt   *time.Time                       `json:"forecastAt,omitempty"`
	Trigger      *Trigger                         `json:"trigger,omitempty"`
}

// TriggerState says where the trigger for KEDA stands.
type TriggerState string

// The states of a Trigger.
const (
	// TriggerNotAdded means that Git doesn't have it, see the reason.
	TriggerNotAdded TriggerState = "notAdded"
	// TriggerProposed means that the open pull request adds it.
	TriggerProposed TriggerState = "proposed"
	// TriggerStarting means that Git has it and the cluster doesn't yet, or only
	// since a few minutes.
	TriggerStarting TriggerState = "starting"
	TriggerRead     TriggerState = "read"
	TriggerNotRead  TriggerState = "notRead"
	// TriggerRemoved means that somebody has removed it from Git.
	TriggerRemoved TriggerState = "removed"
	// TriggerLeftOver means that it has to go, because the mode isn't write any more.
	TriggerLeftOver TriggerState = "leftOver"
)

// Trigger is what is known about the trigger that lets KEDA scale on the forecast.
type Trigger struct {
	State      TriggerState `json:"state"`
	Reason     *Reason      `json:"reason,omitempty"`
	URL        string       `json:"url,omitempty"`
	LastReadAt *time.Time   `json:"lastReadAt,omitempty"`
	Answer     *Answer      `json:"answer,omitempty"`
	Fallback   *bool        `json:"fallback,omitempty"`
	// FallbackSupported is whether KEDA is new enough for one. Nil when its version isn't known.
	FallbackSupported *bool `json:"fallbackSupported,omitempty"`
}

// AnswerReason says why KEDA gets a number of pods.
type AnswerReason string

// The reasons of an Answer. All but the first come with NoForecastPods.
const (
	AnswerForecast      AnswerReason = "Forecast"
	AnswerNotReceived   AnswerReason = "NotReceived"
	AnswerExpired       AnswerReason = "Expired"
	AnswerOff           AnswerReason = "Off"
	AnswerNotAccurate   AnswerReason = "NotAccurate"
	AnswerTargetChanged AnswerReason = "TargetChanged"
	AnswerClockWrong    AnswerReason = "ClockWrong"
	// AnswerReadByAnother means that another ScaledObject reads this forecast too, for
	// example because two namespaces have the same file.
	AnswerReadByAnother AnswerReason = "ReadByAnother"
)

// NoForecastPods is the answer without a usable forecast. It leaves the decision to the
// other triggers, because the autoscaler has at least 1 pod anyway. With 0, KEDA takes
// a workload down whose minimum is 0, however much load there is: cpu and memory don't
// count for whether it is active.
const NoForecastPods = 1

// Answer is what the agent answers KEDA, at least NoForecastPods.
type Answer struct {
	Pods       int32        `json:"pods"`
	Reason     AnswerReason `json:"reason"`
	ValidUntil *time.Time   `json:"validUntil,omitempty"`
}

// LoadPoint is the load at a time and the pods it needs.
type LoadPoint struct {
	Time     time.Time `json:"time"`
	CPUCores float64   `json:"cpuCores"`
	Pods     int32     `json:"pods"`
}

// MeasuredPoint is a LoadPoint of the past.
type MeasuredPoint struct {
	LoadPoint
	// ForecastCPUCores is what was forecast at least one lead before.
	ForecastCPUCores *float64 `json:"forecastCpuCores,omitempty"`
}

// Point is a LoadPoint of a forecast.
type Point struct {
	LoadPoint
	// PodsAhead is what the highest load from then until the end of the lead needs.
	PodsAhead int32 `json:"podsAhead"`
}

// DayCheck is the check of one day.
type DayCheck struct {
	Day          string   `json:"day"`
	State        State    `json:"state"`
	Reasons      []Reason `json:"reasons"`
	Method       *Method  `json:"method,omitempty"`
	ErrorPercent *float64 `json:"errorPercent,omitempty"`
	Replay       *Replay  `json:"replay,omitempty"`
	Limits       Limits   `json:"limits"`
}

// Series are the last forecast of a workload, the load before it and the checks.
type Series struct {
	// CPUPerPod is the usage in cores of a pod at which the autoscaler has as many
	// pods as it wants.
	CPUPerPod   *float64        `json:"cpuPerPod,omitempty"`
	MinReplicas *int32          `json:"minReplicas,omitempty"`
	MaxReplicas *int32          `json:"maxReplicas,omitempty"`
	Measured    []MeasuredPoint `json:"measured"`
	Forecast    []Point         `json:"forecast"`
	Checks      []DayCheck      `json:"checks"`
}
