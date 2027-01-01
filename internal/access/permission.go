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

package access

import (
	"net/http"
	"slices"
)

// Action is something that somebody can do. Roles are sets of these.
type Action string

const (
	Read Action = "read"
	// Write is to change how workloads are sized, and to write to Git.
	Write Action = "write"
	// ReadLogs is to read what workloads log, in which there can be secrets.
	ReadLogs Action = "readLogs"
	// Administer is to see and change what is about Sartor itself, such as who
	// did what and where it is sent. It always needs an API key.
	Administer Action = "administer"
	// Approve is to decide about changes that wait for an approval. Only a person who is
	// signed in with a browser can, whatever the role is.
	Approve Action = "approve"
	// Halt is to undo what the agents apply, and to pause or stop it. It only takes back what
	// somebody else approved, so everybody can who has more to do with it than to read.
	Halt Action = "halt"
	// SignIn is for signing in and out, and for what somebody without any right can know about
	// the server.
	SignIn Action = "signIn"
	// Own is for what belongs to the person who is signed in, whatever their role is.
	Own Action = "own"
)

// actions has what each role can do.
var actions = map[Role][]Action{
	Viewer:   {Read},
	Operator: {Read, Write, ReadLogs, Halt},
	Approver: {Read, ReadLogs, Approve, Halt},
	Admin:    {Read, Write, ReadLogs, Administer, Approve, Halt},
}

// May tells whether r can do a.
func (r Role) May(a Action) bool { return slices.Contains(actions[r], a) }

// For returns the weakest role that can do a, for messages.
func For(a Action) Role {
	return Roles[slices.IndexFunc(Roles, func(r Role) bool { return r.May(a) })]
}

// Reach is where somebody needs the right for an operation.
type Reach int

const (
	// Anywhere is for operations that answer only with what is in the scope of the
	// caller, and check the workload that they change.
	Anywhere Reach = iota
	// WholeCluster is for what isn't in a namespace, such as nodes and agents.
	WholeCluster
	// Everywhere is for what isn't in a single cluster.
	Everywhere
)

// Permission is what an operation needs.
type Permission struct {
	Action Action
	Reach  Reach
}

// Within returns the part of s that counts for p. It is nowhere if somebody with the
// scope s can't use the operation at all.
func (p Permission) Within(s Scope) Scope {
	switch {
	case p.Reach == WholeCluster:
		return Scope{places: slices.DeleteFunc(slices.Clone(s.places), func(p Place) bool { return p.Namespaces != nil })}
	case p.Reach == Everywhere && !s.All():
		return Scope{}
	}
	return s
}

// V2 has every operation of the API v2, by its name in the generated code. One that isn't
// here is refused, and fails a test.
var V2 = map[string]Permission{
	"GetServerInfo":    {SignIn, Anywhere},
	"GetSpecification": {SignIn, Anywhere},
	"GetSettings":      {Read, Anywhere},
	"ListStrategies":   {Read, Anywhere},
	"GetStrategy":      {Read, Anywhere},

	"ListClusters":         {Read, Anywhere},
	"GetCluster":           {Read, Anywhere},
	"CreateCluster":        {Administer, Everywhere},
	"CreateBootstrapToken": {Administer, WholeCluster},
	// Without a namespace, the last two need the right for the whole cluster.
	"GetApplying": {Read, Anywhere},
	"SetBrake":    {Halt, Anywhere},
	"EndBrake":    {Administer, Anywhere},

	"ListWorkloads":      {Read, Anywhere},
	"GetWorkload":        {Read, Anywhere},
	"GetRecommendation":  {Read, Anywhere},
	"GetHistory":         {Read, Anywhere},
	"GetMetrics":         {Read, Anywhere},
	"GetForecast":        {Read, Anywhere},
	"GetScalingForecast": {Read, Anywhere},
	"ListChanges":        {Read, Anywhere},
	"GetChange":          {Read, Anywhere},
	"ApproveChange":      {Approve, Anywhere},
	"RejectChange":       {Approve, Anywhere},
	"UndoChange":         {Halt, Anywhere},
	"OpenPullRequest":    {Write, Anywhere},
	"ListFitProfiles":    {Read, Anywhere},
	"GetFitProfile":      {Read, Anywhere},

	"GetSavings":              {Read, Anywhere},
	"GetTopGains":             {Read, Anywhere},
	"GetVerifiedSavings":      {Read, Anywhere},
	"GetFleet":                {Read, Anywhere},
	"GetDiscovery":            {Read, Anywhere},
	"ListDiscoveredWorkloads": {Read, Anywhere},
	"ListSkippedWorkloads":    {Read, Anywhere},
	// Nodes have workloads of any namespace, and so have the numbers and amounts of what holds them.
	"GetConsolidation":          {Read, WholeCluster},
	"ListConsolidationBlockers": {Read, WholeCluster},
	"ListConsolidationNodes":    {Read, WholeCluster},
	// OpenCost knows clusters by other names.
	"GetCosts":        {Read, Everywhere},
	"GetCurrentCosts": {Read, Everywhere},

	"GetEffectiveSettings": {Read, Anywhere},
	"ListPolicyPresets":    {Read, Anywhere},
	"ListPolicies":         {Read, Anywhere},
	"GetPolicy":            {Read, Anywhere},
	"PutPolicy":            {Administer, Anywhere},
	"DeletePolicy":         {Administer, Anywhere},
	"PreviewPolicy":        {Administer, Anywhere},
	"ListOverrides":        {Read, Anywhere},
	"GetOverride":          {Read, Anywhere},
	"PutOverride":          {Write, Anywhere},
	"DeleteOverride":       {Write, Anywhere},
	"PreviewOverride":      {Write, Anywhere},

	"GetSession":      {SignIn, Anywhere},
	"StartLogin":      {SignIn, Anywhere},
	"FinishLogin":     {SignIn, Anywhere},
	"FinishSAMLLogin": {SignIn, Anywhere},
	"GetSAMLMetadata": {SignIn, Anywhere},
	"Logout":          {SignIn, Anywhere},
	"Recover":         {SignIn, Anywhere},

	"ListPersonalTokens":  {Own, Anywhere},
	"CreatePersonalToken": {Own, Anywhere},
	"RevokePersonalToken": {Own, Anywhere},

	"ListUsers":         {Administer, Everywhere},
	"EndUserSessions":   {Administer, Everywhere},
	"ListGroups":        {Administer, Everywhere},
	"ListScimProviders": {Administer, Everywhere},
	"ListAPIKeys":       {Administer, Everywhere},
	"ListAccessRules":   {Administer, Everywhere},
	"GetAccessRule":     {Administer, Everywhere},
	"PutAccessRule":     {Administer, Everywhere},
	"DeleteAccessRule":  {Administer, Everywhere},

	"ListAuditEvents":       {Administer, Anywhere},
	"ExportAuditEvents":     {Administer, Anywhere},
	"ListWebhooks":          {Administer, Anywhere},
	"GetWebhook":            {Administer, Anywhere},
	"PutWebhook":            {Administer, Anywhere},
	"DeleteWebhook":         {Administer, Anywhere},
	"TestWebhook":           {Administer, Anywhere},
	"ListWebhookDeliveries": {Administer, Anywhere},

	// Which clusters are in the answer depends on the caller.
	"ListIntegrations": {Read, Anywhere},
	"GetIntegration":   {Read, Anywhere},
	"TestIntegration":  {Administer, Everywhere},

	"ListAlerts":       {Read, Anywhere},
	"GetAlert":         {Read, Anywhere},
	"GetAlertEvidence": {Read, Anywhere},
	"GetAlertLogs":     {ReadLogs, Anywhere},
	"ProposeAlertFix":  {Write, Anywhere},
	// Services don't say which cluster an incident is about.
	"ListIncidents": {Read, Everywhere},
	"GetIncident":   {Read, Everywhere},
	// Routes name clusters and namespaces, and messages have the texts of all alerts.
	"ListAlertRoutes":  {Read, Everywhere},
	"GetAlertRoute":    {Read, Everywhere},
	"PutAlertRoute":    {Administer, Everywhere},
	"DeleteAlertRoute": {Administer, Everywhere},
	"TestAlertRoute":   {Administer, Everywhere},
	"ListMessages":     {Administer, Everywhere},

	"ListClusterChanges":  {Read, Anywhere},
	"ListPromotionStages": {Read, Anywhere},
	"ListPromotions":      {Read, Anywhere},
}

// Tools has every tool of the MCP server. One that isn't here can't be served.
var Tools = map[string]Permission{
	"list_tailorings":       {Read, Anywhere},
	"get_tailoring":         {Read, Anywhere},
	"get_workload_metrics":  {Read, Anywhere},
	"get_savings_summary":   {Read, Anywhere},
	"list_recommendations":  {Read, Anywhere},
	"apply_recommendations": {Write, Anywhere},
	// As in the API v2.
	"get_consolidation_blockers": {Read, WholeCluster},
	"list_alerts":                {Read, Anywhere},
	"get_alert":                  {Read, Anywhere},
	"list_cluster_changes":       {Read, Anywhere},
	// The report has every cluster in the metrics.
	"get_gpu_report": {Read, Everywhere},
}

// V1 has every route of the API v1. One that isn't here can't be served. None of them
// knows scopes, so all need the right everywhere: to Write for methods that don't only
// read, which are for sync and refresh of Argo CD, or else to Read.
var V1 = []string{
	"/api/v1/tailorings",
	"/api/v1/tailorings/",
	"/api/v1/atelier",
	"/api/v1/dashboard/stats",
	"/api/v1/recommendations/",
	"/api/v1/analytics/savings",
	"/api/v1/analytics/savings/workloads",
	"/api/v1/analytics/top-gains",
	"/api/v1/analytics/verified-savings",
	"/api/v1/analytics/fleet",
	"/api/v1/discovery/report",
	"/api/v1/fitprofiles",
	"/api/v1/fitprofiles/",
	"/api/v1/argocd/apps",
	"/api/v1/argocd/apps/",
	"/api/v1/argocd/detect",
	"/api/v1/strategies",
	"/api/v1/strategies/",
	"/api/v1/metrics/",
	"/api/v1/prometheus/metrics",
	"/api/v1/prometheus/forecast",
	"/api/v1/opencost/allocations",
	"/api/v1/opencost/summary",
	"/api/v1/opencost/namespaces",
	"/api/v1/opencost/controllers",
	"/api/v1/opencost/health",
	"/api/v1/opencost/analytics/resources",
	"/api/v1/opencost/analytics/costs",
	"/api/v1/opencost/analytics/cluster",
	"/api/v1/opencost/namespace/",
	"/api/v1/opencost/metrics",
}

// Reading tells whether requests with this method only read, for those whose operation
// doesn't say it.
func Reading(method string) bool {
	return method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions
}

// Grant is a role in some places.
type Grant struct {
	Role Role `json:"role"`
	// Clusters and Namespaces are as in a Place.
	Clusters   []string `json:"clusters"`
	Namespaces []string `json:"namespaces"`
}

// Scope returns where g gives the right to do a.
func (g Grant) Scope(a Action) Scope {
	if !g.Role.May(a) {
		return Scope{}
	}
	return In(Place{Clusters: g.Clusters, Namespaces: g.Namespaces})
}
