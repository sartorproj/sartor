import { serviceName, severityView } from './alerts';
import type { Difference } from './policies';
import type { Schemas } from './v2/client';

export type AlertRoute = Schemas['AlertRoute'];
export type AlertRouteInput = Schemas['AlertRouteInput'];
type Destination = Schemas['MessageDestination'];

export const MAX_DESTINATIONS = 5;
const MAX_POSITION = 1_000_000;
const NAME = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

export interface DestinationDraft {
  integration: string;
  channel: string;
}

export interface RouteDraft {
  name: string;
  description: string;
  position: string;
  enabled: boolean;
  continue: boolean;
  receivers: string;
  clusters: string;
  namespaces: string;
  severities: string[];
  /** One `name=value` in a line. */
  labels: string;
  destinations: DestinationDraft[];
  fallback: DestinationDraft;
}

const joined = (values: string[] | undefined) => (values ?? []).join(', ');
const draftOf = (d?: Destination): DestinationDraft => ({ integration: d?.integration ?? '', channel: d?.channel ?? '' });

/** After the last one, with room for others in between. */
export const nextPosition = (routes: Pick<AlertRoute, 'position'>[]): number => Math.min(MAX_POSITION, (Math.floor(Math.max(0, ...routes.map((r) => r.position)) / 10) + 1) * 10);

export function routeDraft(route: AlertRoute | undefined, routes: AlertRoute[] = []): RouteDraft {
  return {
    name: route?.name ?? '',
    description: route?.description ?? '',
    position: String(route?.position ?? nextPosition(routes)),
    enabled: route?.enabled ?? true,
    continue: route?.continue ?? false,
    receivers: joined(route?.match.receivers),
    clusters: joined(route?.match.clusters),
    namespaces: joined(route?.match.namespaces),
    severities: route?.match.severities ?? [],
    labels: Object.entries(route?.match.labels ?? {}).map(([name, value]) => `${name}=${value}`).join('\n'),
    destinations: route ? route.destinations.map(draftOf) : [draftOf()],
    fallback: draftOf(route?.fallback),
  };
}

const list = (text: string) => [...new Set(text.split(',').map((v) => v.trim()).filter(Boolean))];

function parseLabels(text: string): { labels: Record<string, string>; error?: string } {
  const labels: Record<string, string> = {};
  for (const line of text.split('\n').map((l) => l.trim()).filter(Boolean)) {
    const at = line.indexOf('=');
    if (at < 1) return { labels, error: `“${line}” needs the form name=value` };
    const name = line.slice(0, at).trim();
    if (Object.hasOwn(labels, name)) return { labels, error: `${name} is there twice` };
    labels[name] = line.slice(at + 1).trim();
  }
  return { labels };
}

const destinationOf = ({ integration, channel }: DestinationDraft): Destination => ({ integration, ...(channel.trim() && { channel: channel.trim() }) });

export type RouteErrors = Partial<Record<'name' | 'position' | 'description' | 'labels' | 'destinations' | 'fallback' | 'match', string>>;

/** The request for a draft, and what is wrong with it. */
export function parseRoute(draft: RouteDraft, others: Pick<AlertRoute, 'name' | 'position'>[], creates: boolean): { input: AlertRouteInput; errors: RouteErrors; valid: boolean } {
  const errors: RouteErrors = {};
  const name = draft.name.trim();
  if (creates && !NAME.test(name)) errors.name = 'Use at most 63 lower-case letters, digits and dashes, with a letter or digit at both ends';
  else if (creates && others.some((r) => r.name === name)) errors.name = `There is already a route ${name}`;
  const position = /^\d+$/.test(draft.position.trim()) ? Number(draft.position) : NaN;
  const holder = others.find((r) => r.position === position && r.name !== name);
  if (!(position >= 1 && position <= MAX_POSITION)) errors.position = 'Use a whole number from 1 to 1,000,000';
  else if (holder) errors.position = `The route ${holder.name} has this position`;
  if (draft.description.length > 1000) errors.description = 'Use at most 1,000 characters';
  const { labels, error } = parseLabels(draft.labels);
  if (error) errors.labels = error;
  const [receivers, clusters, namespaces] = [draft.receivers, draft.clusters, draft.namespaces].map(list);
  if (receivers.length > 20) errors.match = 'A route can name at most 20 services';
  else if (clusters.length > 100 || namespaces.length > 100) errors.match = 'A route can name at most 100 clusters and 100 namespaces';
  const destinations = draft.destinations.map(destinationOf);
  if (destinations.some((d) => !d.integration)) errors.destinations = 'Choose where each message goes, or remove the row';
  else if (new Set(destinations.map((d) => JSON.stringify(d))).size < destinations.length) errors.destinations = 'The same destination is there twice';
  if (!draft.fallback.integration && draft.fallback.channel.trim()) errors.fallback = 'Choose the service of this channel';
  const match: Schemas['AlertMatch'] = {
    ...(receivers.length > 0 && { receivers }),
    ...(clusters.length > 0 && { clusters }),
    ...(namespaces.length > 0 && { namespaces }),
    ...(draft.severities.length > 0 && { severities: draft.severities as Schemas['AlertSeverity'][] }),
    ...(Object.keys(labels).length > 0 && { labels }),
  };
  const input: AlertRouteInput = {
    ...(draft.description.trim() && { description: draft.description.trim() }),
    position,
    enabled: draft.enabled,
    match,
    destinations,
    ...(draft.fallback.integration && { fallback: destinationOf(draft.fallback) }),
    continue: draft.continue,
  };
  return { input, errors, valid: Object.keys(errors).length === 0 };
}

const severityText = (severities: string[]) => {
  const names = severities.filter((s) => s !== 'unknown').map((s, i) => (i === 0 ? severityView(s).label : severityView(s).label.toLowerCase()));
  if (!severities.includes('unknown')) return `${or(names)} alerts`;
  return names.length > 0 ? `${or(names)} alerts and those without a severity` : 'Alerts without a severity';
};

const or = (values: string[]) => (values.length < 2 ? (values[0] ?? '') : `${values.slice(0, -1).join(', ')} or ${values[values.length - 1]}`);

/** "Critical or warning alerts in the cluster prod-east, in the namespace shop, from Alertmanager" */
export function matchText({ receivers, clusters, namespaces, severities, labels }: Schemas['AlertMatch'] = {}): string {
  const parts = [
    clusters?.length && `in the ${clusters.length > 1 ? 'clusters' : 'cluster'} ${or(clusters)}`,
    namespaces?.length && `in the ${namespaces.length > 1 ? 'namespaces' : 'namespace'} ${or(namespaces)}`,
    receivers?.length && `from ${or(receivers.map(serviceName))}`,
    ...Object.entries(labels ?? {}).map(([name, value]) => `with ${name}=${value}`),
  ].filter(Boolean);
  const what = severities?.length ? severityText(severities) : parts.length > 0 ? 'Alerts' : 'All alerts';
  return [what, parts.join(', ')].filter(Boolean).join(' ');
}

export const destinationText = ({ integration, channel }: Destination): string => `${serviceName(integration)}, ${channel ?? 'default channel'}`;

export const destinationsText = (destinations: Destination[]): string => (destinations.length === 0 ? 'No messages' : destinations.map(destinationText).join('; '));

/** What somebody else changed since the form was opened. */
export function routeDifferences(before: AlertRoute, after: AlertRoute): Difference[] {
  const read = (r: AlertRoute): Array<[string, string, string]> => [
    ['position', 'Position', String(r.position)],
    ['description', 'Description', r.description || 'none'],
    ['enabled', 'Enabled', r.enabled ? 'yes' : 'no'],
    ['match', 'Which alerts', matchText(r.match)],
    ['destinations', 'Goes to', destinationsText(r.destinations)],
    ['fallback', 'If that fails', r.fallback ? destinationText(r.fallback) : 'nowhere'],
    ['continue', 'Later routes count too', r.continue ? 'yes' : 'no'],
  ];
  const old = read(before);
  return read(after).flatMap(([name, label, value], i) => (value === old[i][2] ? [] : [{ name, label, before: old[i][2], after: value }]));
}
