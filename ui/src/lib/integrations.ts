import type { AttentionItem } from '@/areas/types';
import { ago } from './alerts';
import { sentence, type Tone } from './format';
import type { Schemas } from './v2/client';

export type Integration = Schemas['IntegrationStatus'];
type Kind = Schemas['IntegrationKind'];

const STATES: Record<Schemas['IntegrationState'], { label: string; tone: Tone }> = {
  connected: { label: 'Connected', tone: 'good' },
  failed: { label: 'Failed', tone: 'bad' },
  notChecked: { label: 'Not checked yet', tone: 'info' },
  notConfigured: { label: 'Not set up', tone: 'neutral' },
};

/** States that a newer server adds keep their name, and never look connected. */
export const integrationState = (state: string): { label: string; tone: Tone } => (Object.hasOwn(STATES, state) ? STATES[state as Schemas['IntegrationState']] : { label: state, tone: 'neutral' });

export const integrationPath = (id: string): string => `/integrations/${encodeURIComponent(id)}`;

const KINDS: Record<Kind, string> = { alerts: 'Alerts', messaging: 'Messages', metrics: 'Metrics', logs: 'Logs', promotions: 'Promotions', forwarding: 'Forwarding' };

export const kindText = (kinds: string[]): string => kinds.map((k) => (Object.hasOwn(KINDS, k) ? KINDS[k as Kind] : k)).join(', ');

export interface Row {
  id: string;
  name: string;
  state: string;
  /** What was heard last, or what is wrong. */
  text?: string;
  to: string;
}

export interface Group {
  id: string;
  label: string;
  note: string;
  rows: Row[];
}

const GROUPS: Array<{ id: string; label: string; note: string; kinds: string[] }> = [
  { id: 'alerts', label: 'Alerts', note: 'Where alerts and incidents come from', kinds: ['alerts'] },
  { id: 'forwarding', label: 'Forwarding', note: 'Get the alerts of Alertmanager from Sartor', kinds: ['forwarding'] },
  { id: 'messages', label: 'Messages', note: 'Get messages from Sartor', kinds: ['messaging'] },
  { id: 'metrics', label: 'Metrics and logs', note: 'Sartor reads usage and logs there', kinds: ['metrics', 'logs'] },
  { id: 'git', label: 'Git and deployments', note: 'Where changes go, and what brings them into the clusters', kinds: ['promotions'] },
];

const LATEST = (i: Integration) => [i.checkedAt, i.lastSignalAt, i.lastPollAt, ...(i.clusters ?? []).map((c) => c.lastContactAt)].filter((t): t is string => !!t).sort((a, b) => Date.parse(b) - Date.parse(a))[0];

/** A single sentence in a row has no full stop, and more than one do. */
const rowText = (message: string) => sentence(/[.!?] /.test(message) && !/[.!?]$/.test(message) ? `${message}.` : message);

const forwardingText = ({ waiting, failed, lastSentAt }: Schemas['ForwardingStatus'], now: number): string =>
  [lastSentAt ? `Last alert sent ${ago(lastSentAt, now)}` : 'Nothing was sent yet', waiting > 0 && `${waiting} waiting`, failed > 0 && `${failed} given up today`].filter(Boolean).join(', ');

/** One line about an integration: what is wrong, or when Sartor last heard of it. */
export function contactText(i: Integration, now: number): string | undefined {
  if (i.message) return rowText(i.message);
  if (i.state === 'failed') return 'Sartor could not reach it';
  if (i.state === 'notConfigured') return undefined;
  if (i.forwarding) return forwardingText(i.forwarding, now);
  const latest = LATEST(i);
  if (!latest) return i.testable ? 'Nobody has tested it yet' : undefined;
  return i.lastPollAt === latest ? `Read incidents ${ago(latest, now)}` : i.lastSignalAt === latest ? `Last alert ${ago(latest, now)}` : i.checkedAt === latest ? `Checked ${ago(latest, now)}` : `Last contact ${ago(latest, now)}`;
}

const connection = ({ enabled, connected }: Schemas['Integration']) => (!enabled ? 'notConfigured' : connected === undefined ? 'notChecked' : connected ? 'connected' : 'failed');

const GIT_NAMES: Record<string, string> = { github: 'GitHub', gitlab: 'GitLab' };

/** Git, Argo CD, Flux and OpenCost are part of the settings of the server, not of the integrations. */
export function settingsRows(settings: Schemas['Settings'] | undefined): Row[] {
  if (!settings) return [];
  const { gitProvider: git, argoCD, flux, openCost } = settings;
  const to = '/settings';
  return [
    { id: 'git', name: git.type ? (GIT_NAMES[git.type] ?? git.type) : 'Git', state: connection({ enabled: !!git.type, connected: git.connected }), text: !git.type || git.connected !== false ? undefined : rowText(git.message || 'Sartor could not reach it'), to },
    { id: 'argocd', name: 'Argo CD', state: connection(argoCD), to },
    { id: 'flux', name: 'Flux', state: connection(flux), to },
    { id: 'opencost', name: 'OpenCost', state: connection(openCost), to },
  ];
}

/** Each integration once, in the first group that it fits, and the ones that are set up first. */
export function groupIntegrations(items: Integration[], settings: Schemas['Settings'] | undefined, now: number): Group[] {
  const placed = new Map<string, string>();
  for (const i of items) placed.set(i.id, (GROUPS.find((g) => i.kinds.some((k) => g.kinds.includes(k))) ?? { id: 'metrics' }).id);
  const last = (state: string) => (state === 'failed' ? 0 : state === 'notConfigured' ? 2 : 1);
  return GROUPS.map(({ id, label, note }) => ({
    id,
    label,
    note,
    rows: [...items.filter((i) => placed.get(i.id) === id).map((i): Row => ({ id: i.id, name: i.name, state: i.state, text: contactText(i, now), to: integrationPath(i.id) })), ...(id === 'git' ? settingsRows(settings) : [])].sort((a, b) => last(a.state) - last(b.state)),
  })).filter((g) => g.rows.length > 0);
}

type Setting = Schemas['IntegrationSetting'];

/** What a setting is without, when it is an alternative: the others of which one is enough. */
const alternatives = (s: Setting, all: Setting[]): Setting[] => (s.alternative ? all.filter((o) => o.alternative && o.name !== s.name) : []);

export const isMissing = (s: Setting, all: Setting[]): boolean => !s.set && (s.required || (!!s.alternative && !alternatives(s, all).some((o) => o.set)));

export function needText(s: Setting, all: Setting[]): string {
  const others = alternatives(s, all).map((o) => o.name);
  return s.required ? 'Required.' : others.length > 0 ? `Required without ${others.join(' or ')}.` : 'Optional.';
}

/** The variables for a file that becomes a Secret, with places to fill in and never a value. */
export function envFile(settings: Setting[]): string {
  return settings
    .filter((s) => s.required || s.secret)
    .map((s) => `${s.name}=<${s.secret ? 'secret' : (s.default ?? 'value')}>`)
    .join('\n');
}

export const secretCommand = (id: string): string => `kubectl create secret generic sartor-${id} \\\n  --namespace sartor-system \\\n  --from-env-file=sartor-${id}.env`;

export function integrationAttention(items: Integration[]): AttentionItem[] {
  return items
    .filter((i) => i.state === 'failed')
    .map((i) => ({
      id: `integration:${i.id}`,
      title: `${i.name} doesn't work`,
      text: i.message ? sentence(/[.!?]$/.test(i.message) ? i.message : `${i.message}.`) : 'The last check failed.',
      tone: 'warn',
      since: i.checkedAt ? Date.parse(i.checkedAt) : undefined,
      action: { label: 'Open the connection', to: integrationPath(i.id) },
    }));
}
