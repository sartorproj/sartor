import { alertPath } from './alerts';
import type { Tone } from './format';
import { integrationPath } from './integrations';
import { workloadPath } from './paths';
import type { AuditFilters } from './v2/api';
import type { Schemas } from './v2/client';

export type AuditEvent = Schemas['AuditEvent'];

const ACTIONS: Record<string, string> = {
  'api_key.create': 'Created an API key',
  'api_key.revoke': 'Revoked an API key',
  'access_rule.create': 'Created an access rule',
  'access_rule.update': 'Changed an access rule',
  'access_rule.delete': 'Deleted an access rule',
  'access.refused': 'Was refused',
  'session.create': 'Signed in',
  'session.end': 'Signed out',
  'session.refused': 'Could not sign in',
  'session.recover': 'Signed in with the recovery key',
  'session.end_all': 'Ended all sessions and personal tokens',
  'personal_token.create': 'Created a personal token',
  'personal_token.revoke': 'Revoked a personal token',
  'user.end_sessions': 'Ended the sessions and personal tokens of a person',
  'user.create': 'Added a person',
  'user.update': 'Changed a person',
  'user.disable': 'Disabled a person',
  'user.enable': 'Enabled a person',
  'user.delete': 'Deleted a person',
  'group.create': 'Added a group',
  'group.update': 'Changed a group',
  'group.delete': 'Deleted a group',
  'scim.remove_members': 'Emptied the groups of an identity provider after a restore',
  'audit_log.export': 'Downloaded the audit log',
  'audit_log.prune': 'Deleted old audit events',
  'settings.update': 'Started the server with other settings',
  'cluster.create': 'Added a cluster',
  'cluster.update': 'Changed a cluster',
  'cluster.revoke': 'Revoked the access of a cluster',
  'cluster.remove': 'Removed a cluster',
  'cluster.register': 'Registered a cluster',
  'cluster_token.create': 'Created a token for a cluster',
  'argocd.sync': 'Asked Argo CD to sync',
  'argocd.refresh': 'Asked Argo CD to refresh',
  'recommendation.apply': 'Wrote a recommendation to Git',
  'webhook.create': 'Created a webhook',
  'webhook.update': 'Changed a webhook',
  'webhook.delete': 'Deleted a webhook',
  'webhook.test': 'Tested a webhook',
  'policy.create': 'Created a policy',
  'policy.update': 'Changed a policy',
  'policy.delete': 'Deleted a policy',
  'override.create': 'Created an override',
  'override.update': 'Changed an override',
  'override.delete': 'Deleted an override',
  'approval.requested': 'Asked for an approval',
  'approval.approve': 'Approved a change',
  'approval.reject': 'Rejected a change',
  'approval.ended': 'An approval ended unused',
  'integration.test': 'Tested an integration',
  'alert_route.create': 'Created an alert route',
  'alert_route.update': 'Changed an alert route',
  'alert_route.delete': 'Deleted an alert route',
  'fix.propose': 'Sent a fix to Git',
  'alert.fired': 'Alert fired',
  'alert.resolved': 'Alert resolved',
  'alert.logs_read': 'Read the logs of an alert',
  'change.opening': 'Is writing a change to Git',
  'change.opened': 'Pull request opened',
  'change.reopened': 'Pull request reopened',
  'change.merged': 'Pull request merged',
  'change.closed': 'Pull request closed',
  'change.verified': 'Change verified',
  'change.regressed': 'Change made it worse',
  'change.applying': 'Is asking an agent for a change',
  'change.accepted': 'The agent has the change',
  'change.applied': 'New pods get the change',
  'change.rolled_out': 'All pods have the change',
  'change.failed': 'The agent gave up on the change',
  'change.superseded': 'The change was superseded',
  'change.undo': 'Asked to undo a change',
  'change.undone': 'Change undone',
  'changes.pause': 'Paused the changes without Git',
  'changes.stop': 'Stopped the changes without Git',
  'changes.resume': 'Let the changes without Git go on',
  'change.inconclusive': 'Effect of the change unknown',
  'drain.settings': 'Changed how nodes are emptied',
  'drain.request': 'Asked for a plan to empty a node',
  'drain.starting': 'Is asking an agent to empty a node',
  'drain.started': 'The agent empties a node',
  'drain.stop': 'Asked to stop emptying a node',
  'drain.ended': 'Emptying a node ended',
};

const lookUp = (names: Record<string, string>, name: string) => (Object.hasOwn(names, name) ? names[name] : name);

/** Actions of a newer server keep their name. */
export const actionText = (action: string): string => lookUp(ACTIONS, action);

const GROUPS: Record<string, string> = {
  'access.refused': 'Refused requests',
  'access_rule.*': 'Access rules',
  'alert.*': 'Alerts',
  'alert_route.*': 'Alert routes',
  'api_key.*': 'API keys',
  'approval.*': 'Approvals',
  'argocd.*': 'Argo CD',
  'audit_log.*': 'Audit log',
  'change.*': 'Changes',
  'changes.*': 'Pauses and stops',
  'cluster.*': 'Clusters',
  'cluster_token.*': 'Tokens of clusters',
  'drain.*': 'Emptying nodes',
  'fix.*': 'Fixes in Git',
  'integration.*': 'Integrations',
  'group.*': 'Groups',
  'override.*': 'Overrides',
  'personal_token.*': 'Personal tokens',
  'policy.*': 'Policies',
  'recommendation.*': 'Recommendations',
  'scim.*': 'Sending people and groups',
  'session.*': 'Signing in and out',
  'settings.*': 'Settings of the server',
  'user.*': 'People',
  'webhook.*': 'Webhooks',
};

const TYPES: Record<string, string> = {
  accessRule: 'Access rule',
  alert: 'Alert',
  alertRoute: 'Alert route',
  apiKey: 'API key',
  argocdApplication: 'Argo CD application',
  auditLog: 'Audit log',
  change: 'Change',
  cluster: 'Cluster',
  integration: 'Integration',
  group: 'Group',
  node: 'Node',
  operation: 'Operation',
  personalToken: 'Personal token',
  policy: 'Policy',
  scimProvider: 'Identity provider',
  session: 'Session',
  settings: 'Settings',
  user: 'Person',
  webhook: 'Webhook',
  workload: 'Workload',
};

const RESULTS: Record<string, { label: string; tone: Tone }> = {
  succeeded: { label: 'Succeeded', tone: 'good' },
  failed: { label: 'Failed', tone: 'bad' },
  started: { label: 'Started', tone: 'info' },
};

export const resultOf = (result: string): { label: string; tone: Tone } => (Object.hasOwn(RESULTS, result) ? RESULTS[result] : { label: result, tone: 'neutral' });

export const typeText = (type: string): string => lookUp(TYPES, type);

interface Choice {
  value: string;
  label: string;
}

/** The choices of a filter, with the one from the address if it isn't among them. */
const choices = (all: string, names: Record<string, string>, current: string, text = (v: string) => v): Choice[] => [
  { value: '', label: all },
  ...Object.entries(names).map(([value, label]) => ({ value, label })),
  ...(current && !Object.hasOwn(names, current) ? [{ value: current, label: text(current) }] : []),
];

export const actionChoices = (current: string) => choices('Everything', GROUPS, current, actionText);
export const typeChoices = (current: string) => choices('Anything', TYPES, current);
export const resultChoices = (current: string) =>
  choices('Any', Object.fromEntries(Object.entries(RESULTS).map(([value, { label }]) => [value, label])), current);

export const RANGES = [
  { value: '', label: 'Any time', hours: 0 },
  { value: '1h', label: 'Last hour', hours: 1 },
  { value: '24h', label: 'Last 24 hours', hours: 24 },
  { value: '7d', label: 'Last 7 days', hours: 7 * 24 },
  { value: '30d', label: 'Last 30 days', hours: 30 * 24 },
  { value: 'custom', label: 'From and to…', hours: 0 },
] as const;

/** The filters in the address of the page, besides the clusters. */
export const FILTERS = ['range', 'from', 'to', 'action', 'result', 'objectType', 'object', 'actor', 'namespace', 'operationId'] as const;
export type FilterName = (typeof FILTERS)[number];

const time = (text: string | null) => (text && !Number.isNaN(Date.parse(text)) ? new Date(text).toISOString() : undefined);

export function auditFilters(params: URLSearchParams, clusters: string[], now: number): { filters: AuditFilters; range: string; error?: string } {
  const get = (name: FilterName) => params.get(name)?.trim() || undefined;
  const one = (name: FilterName) => (get(name) ? [get(name)!] : undefined);
  const given = { from: time(params.get('from')), to: time(params.get('to')) };
  const chosen = RANGES.find((r) => r.value === get('range'));
  const range = chosen?.value ?? (given.from || given.to ? 'custom' : '');
  const hours = chosen?.hours ?? 0;
  const { from, to } = hours ? { from: new Date(now - hours * 3_600_000).toISOString(), to: undefined } : range === 'custom' ? given : {};
  return {
    range,
    error: from && to && from >= to ? 'The time from which events are shown has to be before the one to which they are.' : undefined,
    filters: {
      from,
      to,
      cluster: clusters.length > 0 ? clusters : undefined,
      namespace: one('namespace'),
      action: get('action'),
      result: one('result') as AuditFilters['result'],
      objectType: one('objectType'),
      object: get('object'),
      actor: get('actor'),
      operationId: get('operationId'),
    },
  };
}

/** A time as the browser's field for it has it, in the time zone of the browser. */
export function localTime(iso: string | undefined): string {
  if (!iso) return '';
  const at = new Date(iso);
  return new Date(at.getTime() - at.getTimezoneOffset() * 60_000).toISOString().slice(0, 16);
}

export const fromLocal = (text: string): string => time(text) ?? '';

/** What an event is about, in the words of its time. */
export function objectText({ type, id, namespace, kind, name, component }: AuditEvent['object']): string {
  if ((type === 'workload' || type === 'alert') && name) return [[namespace, name, component].filter(Boolean).join('/'), kind && `(${kind})`].filter(Boolean).join(' ');
  return name || id || '';
}

/** The page of what an event is about, if there is one. It may be gone. */
export function objectPath({ type, id, cluster, namespace, group, kind, name, component }: AuditEvent['object']): string | undefined {
  if (type === 'policy' && name) return `/policies/${encodeURIComponent(name)}`;
  if (type === 'accessRule' && name) return `/access/${encodeURIComponent(name)}`;
  if (type === 'alert' && id) return alertPath(id);
  if (type === 'alertRoute' && id) return `/integrations/routes/${encodeURIComponent(id)}`;
  if (type === 'integration' && id) return integrationPath(id);
  if (type === 'change' && id) return `/changes/${encodeURIComponent(id)}`;
  if (type === 'workload' && cluster && namespace && kind && name) return workloadPath({ cluster, namespace, group, kind, name, component });
  return undefined;
}

export function valueText(value: unknown): string {
  if (value === undefined) return 'not set';
  if (value === '') return '""';
  return typeof value === 'string' ? value : JSON.stringify(value);
}

/** A request that is refused again and again is recorded once a minute, with how often it came. */
export function attempts({ action, details }: AuditEvent): number {
  const more = details?.attempts;
  return (action === 'access.refused' || action === 'session.refused') && typeof more === 'number' && more > 0 ? more : 0;
}

/** After a restore of the database. Somebody in two groups counts twice. */
export function removedMembers({ action, details }: AuditEvent): number | undefined {
  const members = details?.members;
  return action === 'scim.remove_members' && typeof members === 'number' ? members : undefined;
}

/** Without what is on two pages because new events came in between. */
export const uniqueEvents = (pages: Schemas['AuditEventList'][]): AuditEvent[] => [...new Map(pages.flatMap((p) => p.items).map((e) => [e.id, e])).values()];
