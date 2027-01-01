import { alertPath, severityView, type Alert } from './alerts';
import { pluralCount, type Tone } from './format';
import type { TimelineEvent, TimelineGap } from './timeline';
import type { Schemas } from './v2/client';

export type ClusterChange = Schemas['ClusterChange'];
export type RecorderGap = Schemas['RecorderGap'];
export type Promotion = Schemas['Promotion'];
type ChangeType = Schemas['ClusterChangeType'];

/** What people and programs changed. */
export const CHANGE_TYPES: ChangeType[] = ['rollout', 'spec', 'config', 'oomPatch'];
/** What Kubernetes reports. */
export const EVENT_TYPES: ChangeType[] = ['kubernetesEvent', 'node'];

const TYPES: Record<ChangeType, { label: string; plural: string; tone: Tone }> = {
  rollout: { label: 'New version', plural: 'rollouts', tone: 'info' },
  spec: { label: 'Settings changed', plural: 'changes of settings', tone: 'info' },
  config: { label: 'ConfigMap changed', plural: 'changes of ConfigMaps', tone: 'info' },
  kubernetesEvent: { label: 'Warning', plural: 'warnings of Kubernetes', tone: 'warn' },
  oomPatch: { label: 'Memory raised', plural: 'memory raises after OOM kills', tone: 'warn' },
  node: { label: 'Node', plural: 'changes of nodes', tone: 'warn' },
};

const typeOf = (type: string) => (Object.hasOwn(TYPES, type) ? TYPES[type as ChangeType] : { label: type, plural: type, tone: 'neutral' as Tone });

/** The tag of an image: "2.15.0", or the start of its digest. */
export function imageVersion(image: string): string | undefined {
  const [name, digest] = image.split('@', 2);
  const tag = name.slice(name.lastIndexOf('/') + 1).split(':', 2)[1];
  return tag ?? digest?.replace(/^sha256:/, '').slice(0, 12);
}

const isImage = ({ path }: Schemas['ChangedField']) => /(^|\.)image$/.test(path);

/** Rollouts also list what stayed the same. */
export const changedFields = (c: ClusterChange) => (c.fields ?? []).filter((f) => f.withheld || f.before === undefined || f.before !== f.after);

/** How a rollout ended. It begins with an entry of its own. */
const ENDS: Record<string, { label: string; tone: Tone }> = {
  Completed: { label: 'is ready', tone: 'good' },
  ProgressDeadlineExceeded: { label: 'is stuck', tone: 'bad' },
};

export const endOf = ({ type, reason }: ClusterChange) => (type === 'rollout' && reason && Object.hasOwn(ENDS, reason) ? ENDS[reason] : undefined);

/** The first and the last change of a Deployment, a ConfigMap and the like, which have no values. */
const LIFE: Record<string, string> = { Created: 'created', Deleted: 'deleted' };

export function changeLabel(c: ClusterChange): string {
  const { label } = typeOf(c.type);
  const life = (c.type === 'spec' || c.type === 'config') && c.reason && Object.hasOwn(LIFE, c.reason) ? ` ${LIFE[c.reason]}` : '';
  switch (c.type) {
    case 'rollout': {
      const end = endOf(c);
      if (end) return `${c.revision ? `Revision ${c.revision}` : label} ${end.label}`;
      const versions = [...new Set(changedFields(c).filter(isImage).flatMap((f) => (f.after ? [imageVersion(f.after)] : [])))];
      return versions.length === 1 && versions[0] ? `Version ${versions[0]}` : c.revision ? `Revision ${c.revision}` : label;
    }
    case 'config':
      return `ConfigMap ${c.object.name}${life}`;
    case 'spec':
      return life ? `${c.object.kind}${life}` : label;
    case 'kubernetesEvent':
      return `${c.reason ?? label}${c.count > 1 ? `, ${c.count}×` : ''}`;
    case 'node':
      return c.reason ? `Node: ${c.reason}` : label;
    default:
      return label;
  }
}

export const fieldText = ({ before, after, withheld }: Schemas['ChangedField']): string =>
  withheld ? 'changed, the agent does not send how' : before === undefined ? `set to ${after ?? 'nothing'}` : after === undefined ? `${before} removed` : `${before} to ${after}`;

/** "app: image" for "spec.template.spec.containers[name=app].image" */
export function fieldName(path: string): string {
  const container = path.match(/ontainers\[name=([^\]]+)\]\.(.+)$/);
  if (container) return `${container[1]}: ${container[2]}`;
  return path.replace(/^spec\.(template\.spec\.)?/, '');
}

export const objectText = ({ kind, namespace, name }: Schemas['ChangedObject']): string => `${kind} ${namespace ? `${namespace}/` : ''}${name}`;

export function changeDetail(c: ClusterChange): string {
  const fields = endOf(c) ? [] : changedFields(c);
  return [
    c.message,
    fields.length > 0 && `${fields.slice(0, 2).map((f) => `${fieldName(f.path)} ${fieldText(f)}`).join('; ')}${fields.length > 2 ? `; and ${fields.length - 2} more` : ''}`,
    objectText(c.object),
    c.manager && `By ${c.manager}`,
    c.backfilled && 'Nobody was watching then, so only the result is known',
  ]
    .filter((part): part is string => !!part)
    .map((part) => (/[.!?]$/.test(part) ? part : `${part}.`))
    .join(' ');
}

export const changeEvent = (c: ClusterChange): TimelineEvent => ({ id: c.id, time: Date.parse(c.at), label: changeLabel(c), detail: changeDetail(c), tone: (endOf(c) ?? typeOf(c.type)).tone });

const GAPS: Record<string, string> = {
  off: 'Recording is turned off',
  noAgent: 'The cluster has no agent',
  agentTooOld: 'The agent is too old to record changes',
  agentAway: 'The agent was not running',
  bufferFull: 'There were more changes than the agent could keep',
  watchFailed: 'The agent got no changes from Kubernetes',
  forbidden: 'The agent may not read them',
  refused: 'The database could not store them',
  expired: 'Changes are kept for 30 days',
};

/** What nobody recorded, and why. Reasons that a newer server adds keep their name. */
export function gapText({ reason, types, dropped, to }: RecorderGap): string {
  const why = reason === 'off' && to ? 'Recording was turned off' : Object.hasOwn(GAPS, reason) ? GAPS[reason] : `Reason: ${reason}`;
  const what = types && types.length > 0 && `Only ${types.map((t) => typeOf(t).plural).join(' and ')} can be missing.`;
  return [`${why}.`, what, dropped && `At least ${pluralCount(dropped, 'change')} ${dropped === 1 ? 'is' : 'are'} missing.`].filter(Boolean).join(' ');
}

/** The gaps in which something of these types can be missing, cut to a time. An open end reaches to the end of it. */
export function gapsBetween(gaps: RecorderGap[], from: number, to: number, types?: ChangeType[]): TimelineGap[] {
  return gaps
    .filter((g) => !g.types?.length || !types || g.types.some((t) => types.includes(t)))
    .map((g) => ({ from: Math.max(from, g.from ? Date.parse(g.from) : from), to: Math.min(to, g.to ? Date.parse(g.to) : to), reason: gapText(g) }))
    .filter((g) => g.to > g.from);
}

const PHASES: Record<string, { label: string; tone: Tone }> = {
  Pending: { label: 'waits', tone: 'neutral' },
  Running: { label: 'runs', tone: 'info' },
  Succeeded: { label: 'done', tone: 'good' },
  Failed: { label: 'failed', tone: 'bad' },
  Errored: { label: 'failed', tone: 'bad' },
  Aborted: { label: 'stopped', tone: 'neutral' },
};

export const promotionPhase = (phase: string): { label: string; tone: Tone } => (Object.hasOwn(PHASES, phase) ? PHASES[phase] : { label: phase, tone: 'neutral' });

/** What was promoted: the versions of the images or charts, else the name that Kargo gave it. */
export function freightText(freight: Schemas['Freight'] | undefined): string | undefined {
  if (!freight) return undefined;
  const versions = [...(freight.images ?? []).map((i) => i.tag ?? i.digest?.replace(/^sha256:/, '').slice(0, 12)), ...(freight.charts ?? []).map((c) => c.version)].filter(Boolean);
  return versions.length > 0 ? [...new Set(versions)].join(', ') : (freight.alias ?? freight.name.slice(0, 12));
}

export function promotionEvent(p: Promotion): TimelineEvent {
  const { label, tone } = promotionPhase(p.phase);
  return {
    id: p.id,
    time: Date.parse(p.startedAt ?? p.createdAt),
    label: `${freightText(p.freight) ?? 'Promotion'} to ${p.stage}`,
    detail: [`Kargo project ${p.project}, ${label}.`, p.message].filter(Boolean).join(' '),
    tone,
  };
}

/** Several agents can report the same promotion. Those that differ in anything one can see all stay. */
export function distinctPromotions(promotions: Promotion[]): Promotion[] {
  const found = new Map<string, Promotion>();
  for (const p of promotions) {
    const key = JSON.stringify([p.project, p.stage, p.name, p.phase, p.startedAt ?? p.createdAt, p.freight?.name, freightText(p.freight), p.message]);
    if (!found.has(key)) found.set(key, p);
  }
  return [...found.values()];
}

export const targetText = ({ repository, branch, path }: { repository: string; branch?: string; path?: string }): string => [repository, path, branch && `on ${branch}`].filter(Boolean).join(' ');

export function alertEvents(a: Alert): TimelineEvent[] {
  const { tone } = severityView(a.severity);
  const event = (id: string, time: string, label: string, eventTone: Tone): TimelineEvent => ({ id: `${a.id}/${id}`, time: Date.parse(time), label, tone: eventTone, to: alertPath(a.id) });
  const fired = { ...event('opened', a.openedAt, a.title, tone), ...(a.generation > 1 && { detail: `Fired ${pluralCount(a.generation, 'time')} since then.` }) };
  if (!a.endedAt) return [fired];
  return [fired, a.state === 'lost' ? event('ended', a.endedAt, `No more news: ${a.title}`, 'neutral') : event('ended', a.endedAt, `Resolved: ${a.title}`, 'good')];
}

/** For a list that is too long to be read to its end: what is older than all that was read. */
export const unreadGap = (times: number[], from: number): TimelineGap[] => {
  const oldest = Math.min(...times);
  return oldest > from && Number.isFinite(oldest) ? [{ from, to: oldest, reason: 'There is more than fits here. Choose a shorter time to see it.' }] : [];
};

/** The API leaves them out without a word, so that only the caller's own limits tell that some can be missing. */
export const PROMOTIONS_LIMITED = "Promotions only show here if your key also covers the Kargo project's namespace.";

export type RecordedRow = { change: ClusterChange; gap?: undefined } | { gap: RecorderGap; change?: undefined };

/** Newest first. A gap stands where it ends; those older than the last loaded change come with the next page. */
export function changesWithGaps(changes: ClusterChange[], gaps: RecorderGap[], more: boolean): RecordedRow[] {
  const end = (g: RecorderGap) => (g.to ? Date.parse(g.to) : Infinity);
  const oldest = more && changes.length > 0 ? Math.min(...changes.map((c) => Date.parse(c.at))) : -Infinity;
  return [...changes.map((change) => ({ time: Date.parse(change.at), row: { change } })), ...gaps.filter((g) => end(g) >= oldest).map((gap) => ({ time: end(gap), row: { gap } }))]
    .sort((a, b) => (a.time === b.time ? 0 : b.time - a.time))
    .map(({ row }) => row);
}
