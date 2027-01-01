import { pluralCount } from './format';
import { GIB, parseResource, type Resource } from './resourceUnits';
import { evidenceNote, hasEvidence, type EvidencePart } from './alerts';
import { CHANGE_TYPES, changeEvent, EVENT_TYPES, gapsBetween, promotionEvent, type ClusterChange, type Promotion, type RecorderGap } from './recorded';
import type { ChartPoint, TimelineEvent, TimelineRow } from './timeline';
import type { Schemas } from './v2/client';

type Change = Schemas['Change'];
type Cause = Schemas['AlertCause'];
type Evidence = Schemas['AlertEvidence'];

const HOUR = 3_600_000;
/** How far back the server looks for changes, and how long after the start it reads the usage. */
export const BEFORE = 2 * HOUR;
const AFTER = HOUR;

export interface Span {
  from: number;
  to: number;
}

export function alertSpan(openedAt: string, now: number): Span {
  const start = Date.parse(openedAt);
  return { from: start - BEFORE, to: Math.max(start + 60_000, Math.min(start + AFTER, now)) };
}

/**
 * The start that the evidence and all its times are about. `openedAt` is the first one, so it says nothing
 * about an alert that fired again. Undefined when the server doesn't know it.
 */
export function evidenceStart({ generation, openedAt }: Pick<Schemas['Alert'], 'generation' | 'openedAt'>, evidence?: Pick<Evidence, 'generation' | 'startsAt'>): number | undefined {
  const at = evidence?.startsAt ?? ((evidence?.generation ?? generation) > 1 ? undefined : openedAt);
  return at === undefined ? undefined : Date.parse(at);
}

/** Without a known start, the evidence of an alert that is over is about the time around its end. Before it is over, all the time from the first start on. */
export function evidenceSpan(alert: Pick<Schemas['Alert'], 'openedAt' | 'endedAt'>, start: number | undefined, now: number): Span {
  if (start !== undefined) return alertSpan(new Date(start).toISOString(), now);
  if (alert.endedAt) return alertSpan(alert.endedAt, now);
  return { from: alertSpan(alert.openedAt, now).from, to: now };
}

const sartorTime = (c: Change) => c.rolledOutAt ?? c.mergedAt ?? c.createdAt;

export function sartorEvents(changes: Change[]): TimelineEvent[] {
  return changes.flatMap((c) => {
    const pr = c.number === undefined ? '' : `, #${c.number}`;
    const event = (time: string | undefined, id: string, label: string, tone: TimelineEvent['tone'] = 'info'): TimelineEvent[] =>
      time ? [{ id: `${c.id}/${id}`, time: Date.parse(time), label: `${label}${pr}`, tone, to: `/changes/${encodeURIComponent(c.id)}` }] : [];
    return [...event(c.createdAt, 'opened', 'Opened', 'neutral'), ...event(c.mergedAt, 'merged', 'Merged'), ...event(c.rolledOutAt, 'rolledOut', 'Rolled out')];
  });
}

/** A row that says why it is empty, if the server could not tell. */
function rowOf(id: string, label: string, part: EvidencePart, events: TimelineEvent[], gaps: TimelineRow['gaps'] = []): TimelineRow {
  const note = evidenceNote(part);
  // With gaps the row shows itself where nobody was watching.
  if (!hasEvidence(part) && gaps.length === 0) return { id, label, events: [], state: note?.row };
  return { id, label, events, gaps, ...(note && events.length === 0 && gaps.length === 0 && { state: note.row }) };
}

/** Longer than this between two samples, a count says nothing about when it was. */
const APART = 10 * 60_000;
const clock = (time: number) => new Date(time).toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });

/** Each count is of the time since the point before, and often there is only one for all the time. */
function restartsRow(containers: Schemas['EvidenceUsage'][]): TimelineRow[] {
  const counts = containers.flatMap(({ container, restarts = [] }) =>
    restarts.flatMap((p, i) => (p.value ? [{ container, value: p.value, at: Date.parse(p.at), since: i > 0 ? Date.parse(restarts[i - 1].at) : undefined }] : [])),
  );
  if (counts.length === 0) return [];
  const row = { id: 'pods', label: 'Pods' };
  if (counts.some((c) => c.since !== undefined && c.at - c.since > APART)) {
    const total = counts.reduce((sum, c) => sum + c.value, 0);
    return [{ ...row, events: [], state: `${pluralCount(total, 'restart')} between ${clock(Math.min(...counts.map((c) => c.since ?? c.at)))} and ${clock(Math.max(...counts.map((c) => c.at)))}` }];
  }
  return [{ ...row, events: counts.map((c): TimelineEvent => ({ id: `${c.container}/${c.at}`, time: c.at, label: pluralCount(c.value, 'restart'), detail: `Container ${c.container}, in all pods.`, tone: 'warn' })) }];
}

export function evidenceRows(alert: Schemas['Alert'], evidence: Evidence | undefined, { from, to }: Span, start?: number): TimelineRow[] {
  const alertRow: TimelineRow = {
    id: 'alert',
    label: 'Alert',
    events: [
      { id: 'opened', time: Date.parse(alert.openedAt), label: alert.generation > 1 ? 'First fired' : 'Fired', tone: 'bad' },
      ...(alert.generation > 1 && start !== undefined && start > Date.parse(alert.openedAt) ? [{ id: 'again', time: start, label: 'Fired again', tone: 'bad' as const }] : []),
      ...(alert.endedAt ? [{ id: 'ended', time: Date.parse(alert.endedAt), label: alert.state === 'lost' ? 'No more news' : 'Resolved', tone: alert.state === 'lost' ? ('neutral' as const) : ('good' as const) }] : []),
    ],
  };
  if (!evidence) return [alertRow];
  const { changes, sartorChanges, promotions, usage } = evidence;
  const ofTypes = (types: string[]) => changes.items.filter((c) => types.includes(c.type)).map(changeEvent);
  const known = [...CHANGE_TYPES, ...EVENT_TYPES] as string[];
  const others = [...new Set(changes.items.map((c) => c.type as string).filter((t) => !known.includes(t)))];
  const gaps = changes.gaps ?? [];
  return [
    alertRow,
    rowOf('changes', 'Changes', changes, ofTypes([...CHANGE_TYPES, ...others]), gapsBetween(gaps, from, to, CHANGE_TYPES)),
    rowOf('kubernetes', 'Kubernetes', changes, ofTypes(EVENT_TYPES), gapsBetween(gaps, from, to, EVENT_TYPES)),
    ...restartsRow(usage.containers),
    rowOf('sartor', 'Sartor', sartorChanges, sartorEvents(sartorChanges.items)),
    // Most clusters have no Kargo, and a row about it would only take space.
    ...(['off', 'notSupported'].includes(promotions.status) ? [] : [rowOf('promotions', 'Promotions', promotions, promotions.items.map(promotionEvent))]),
  ];
}

const CAUSES: Record<Cause['confidence'], { title: string; mark?: string }> = {
  likely: { title: 'Likely cause', mark: 'Likely cause' },
  possible: { title: 'Possible cause', mark: 'Possible cause' },
  unknown: { title: 'Cause not known' },
};

/** A word that a newer server adds is not taken for more than "possible". */
export const causeView = ({ confidence }: Pick<Cause, 'confidence'>) => (Object.hasOwn(CAUSES, confidence) ? CAUSES[confidence] : CAUSES.possible);

export type Nearby = { time: number } & ({ kind: 'change'; change: ClusterChange } | { kind: 'sartor'; change: Change } | { kind: 'promotion'; promotion: Promotion } | { kind: 'gap'; gap: RecorderGap });

/** What changed before the alert, nearest first, or everything when its start isn't known. Warnings of Kubernetes are signs of the problem and not changes, and an open pull request has changed nothing yet. */
export function changedBefore({ cause, changes, sartorChanges, promotions }: Evidence, start: number = Number.MAX_SAFE_INTEGER): Nearby[] {
  const items: Nearby[] = [
    ...changes.items.filter((c) => c.type !== 'kubernetesEvent').map((change): Nearby => ({ kind: 'change', change, time: Date.parse(change.at) })),
    ...sartorChanges.items.filter((c) => c.mergedAt ?? c.rolledOutAt).map((change): Nearby => ({ kind: 'sartor', change, time: Date.parse(sartorTime(change)) })),
    ...promotions.items.map((promotion): Nearby => ({ kind: 'promotion', promotion, time: Date.parse(promotion.startedAt ?? promotion.createdAt) })),
    ...(changes.gaps ?? []).filter((g) => !g.from || Date.parse(g.from) <= start).map((gap): Nearby => ({ kind: 'gap', gap, time: Math.min(start, gap.to ? Date.parse(gap.to) : start) })),
  ];
  // Clocks differ, so what the server takes for the cause can be a few seconds late.
  return items.filter((i) => i.time <= start || (i.kind === 'change' && cause.change === i.change.id)).sort((a, b) => b.time - a.time);
}

export interface UsageLine {
  container: string;
  resource: Resource;
  /** In cores or GiB. */
  points: ChartPoint[];
  limit?: number;
}

const pointsOf = (points: Schemas['EvidencePoint'][] | undefined): ChartPoint[] => (points ?? []).map(({ at, value }) => ({ time: Date.parse(at), value: value ?? null }));

/** The lines that can be shown, the one that the alert is most likely about first. */
export function usageLines({ usage, sizing }: Evidence, fixed?: { container: string; resource: Resource }): UsageLine[] {
  const lines = usage.containers.flatMap((c) =>
    (['memory', 'cpu'] as const).flatMap((resource): UsageLine[] => {
      const points = pointsOf(c[resource]);
      if (!points.some((p) => p.value !== null)) return [];
      const limit = sizing.containers.find((s) => s.container === c.container)?.current?.limits?.[resource];
      const value = parseResource(limit);
      return [{ container: c.container, resource, points, limit: value === undefined ? undefined : resource === 'memory' ? value / GIB : value }];
    }),
  );
  return lines.sort((a, b) => Number(b.container === fixed?.container && b.resource === fixed.resource) - Number(a.container === fixed?.container && a.resource === fixed.resource));
}
