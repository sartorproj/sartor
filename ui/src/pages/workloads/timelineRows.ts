import { queryOptions, skipToken } from '@tanstack/react-query';
import type { TimelineSource } from '@/areas/types';
import type { TimelineChart } from '@/components/Timeline';
import type { Tailoring, UsagePoint, UsageSeries } from '@/lib/api';
import { isInCluster } from '@/lib/applying';
import { changeHistory, type ChangeView } from '@/lib/changeHistory';
import { actorText, changePhase } from '@/lib/changePhase';
import { changeRequestLabel } from '@/lib/fleet';
import { formatCount } from '@/lib/format';
import type { WorkloadRef } from '@/lib/paths';
import { oomText, type ContainerSignals } from '@/lib/provisioning';
import { formatResource, GIB, memoryUnitFor, MIB, parseResource, seriesToBase, type MemoryUnit, type Resource } from '@/lib/resourceUnits';
import type { ServerState } from '@/lib/server';
import type { ChartPoint, TimelineEvent, TimelineGap, TimelineRow } from '@/lib/timeline';
import { changeRecord } from '@/lib/v2/adapters';
import { retryUnlessFinal, type Schemas } from '@/lib/v2/client';
import { phaseLabel } from '@/lib/verification';

const HOUR = 3_600_000;
const REFRESH_MS = 60_000;

/** How far back the timeline goes. The metrics of a server reach 31 days. */
export const PERIODS = [
  { value: '5h', label: '5 hours', hours: 5 },
  { value: '24h', label: '1 day', hours: 24 },
  { value: '7d', label: '7 days', hours: 168 },
  { value: '30d', label: '30 days', hours: 720 },
] as const;
export const DEFAULT_PERIOD = PERIODS[2];

export const CANT_READ = "Can't be read now";

/* The rows of other areas */

export interface PlannedSource {
  source: TimelineSource;
  /** Why there can't be events. It is then not loaded. */
  missing?: string;
}

export const planSources = (sources: TimelineSource[], server: ServerState): PlannedSource[] =>
  sources.filter((source) => source.shown?.(server) ?? true).map((source) => ({ source, missing: source.missing?.(server) }));

export const sourceQuery = ({ source, missing }: PlannedSource, workload: WorkloadRef, hours: number) =>
  queryOptions({
    queryKey: ['timeline', source.id, workload, hours],
    queryFn:
      missing === undefined
        ? () => {
            const to = Date.now();
            return source.load(workload, to - hours * HOUR, to);
          }
        : skipToken,
    refetchInterval: REFRESH_MS,
    retry: retryUnlessFinal,
  });

/** What it loaded can come from anywhere, so only https becomes a link. */
const safe = (event: TimelineEvent): TimelineEvent => (event.href && !/^https:\/\//i.test(event.href) ? { ...event, href: undefined } : event);

export function sourceRow({ source: { id, label }, missing }: PlannedSource, { data, error }: { data?: { events: TimelineEvent[]; gaps?: TimelineGap[] }; error?: unknown }): TimelineRow {
  if (missing !== undefined) return { id, label, events: [], state: missing };
  if (data) return { id, label, events: data.events.map(safe), gaps: data.gaps };
  return { id, label, events: [], state: error ? CANT_READ : 'Loading…' };
}

/* What Sartor changed */

const VERDICTS: ReadonlySet<string> = new Set(['Verified', 'Regressed', 'Inconclusive']);

function valuesText({ containers }: ChangeView): string | undefined {
  const parts = containers.flatMap(({ name, values }) =>
    values.filter((v) => v.change !== 'no change').map((v) => `${containers.length > 1 && name ? `${name}: ` : ''}${v.label} from ${v.before} to ${v.written}`),
  );
  return parts.length > 0 ? `${parts.slice(0, 4).join(', ')}${parts.length > 4 ? ` and ${parts.length - 4} more` : ''}.` : undefined;
}

function eventsOf(c: Schemas['Change']): TimelineEvent[] {
  const [view] = changeHistory({ status: { changes: [changeRecord(c)] } } as unknown as Pick<Tailoring, 'status'>);
  const request = c.number === undefined ? undefined : changeRequestLabel({ provider: c.provider ?? '', number: c.number });
  const inCluster = isInCluster(c);
  const undo = c.applied?.undo;
  const of = request ?? 'the change';
  const to = `/changes/${encodeURIComponent(c.id)}`;
  const values = valuesText(view);
  const event = (name: string, time: string | undefined, label: string, detail?: string, tone: TimelineEvent['tone'] = 'info'): TimelineEvent[] => {
    const at = Date.parse(time ?? '');
    return Number.isNaN(at) ? [] : [{ id: `${c.id}/${name}`, time: at, label, detail, tone, to }];
  };
  const { label, hint } = changePhase(c.phase, inCluster);
  // Nothing says when these happened, so the first event does.
  const ended = ['closed', 'ignored', 'withdrawn', 'proposed', 'rejected', 'failed', 'superseded'].includes(c.phase) ? hint && `${hint}.` : undefined;
  const { verification: v, autoscaling } = c;
  const text = (value: unknown) => (typeof value === 'string' ? value : undefined);
  return [
    ...event('created', c.createdAt, request ? `${request} opened` : `Change ${c.phase === 'proposed' ? (inCluster ? 'waits' : 'waits for a pull request') : inCluster && c.applied ? 'sent to the agent' : label.toLowerCase()}`, [values, ended].filter(Boolean).join(' ')),
    ...event('merged', c.mergedAt, inCluster ? 'New pods get the change' : `${request ?? 'Change'} merged`, values),
    ...event('live', c.rolledOutAt, `${request ?? 'Change'} live`, values && `The pods have the new values. ${values}`),
    ...(undo ? event('undone', undo.requestedAt, undo.onlyMore ? 'Sartor undoes the change' : `${actorText(undo.requestedBy)} undoes the change`, undo.message, 'warn') : []),
    ...(autoscaling?.liveAt !== c.rolledOutAt ? event('targets', autoscaling?.liveAt, `Scaling targets of ${of} live`) : []),
    ...(v && VERDICTS.has(v.phase) ? event('verdict', text(v.checkedAt), `${phaseLabel(v.phase).label} after ${of}`, text(v.message), phaseLabel(v.phase).tone) : []),
  ];
}

/** `more` when the server has older ones that were not loaded. */
export function changesRow({ changes, more, error }: { changes?: Schemas['Change'][]; more?: boolean; error?: unknown }): TimelineRow {
  const row = { id: 'sartor', label: 'Sartor' };
  if (!changes) return { ...row, events: [], state: error ? CANT_READ : 'Loading…' };
  const oldest = more && changes.reduce((time, c) => Math.min(time, Date.parse(c.createdAt)), Infinity);
  return { ...row, events: changes.flatMap(eventsOf), gaps: oldest ? [{ from: 0, to: oldest, reason: 'There are older changes, which are in the change history.' }] : undefined };
}

/* What the metrics know */

const pods = (n: number) => `${formatCount(n)} ${n === 1 ? 'pod' : 'pods'}`;

export function scalingRow({ data, error }: { data?: UsageSeries; error?: unknown }): TimelineRow {
  const row = { id: 'scaling', label: 'Scaling' };
  if (!data) return { ...row, events: [], state: error ? CANT_READ : 'Loading…' };
  if (data.podCount.length === 0) return { ...row, events: [], state: 'The metrics have no pod counts' };
  const events = data.podCount.flatMap(({ timestamp, value }, i, all): TimelineEvent[] => {
    const before = all[i - 1]?.value;
    return before === undefined || before === value ? [] : [{ id: `pods-${timestamp}`, time: timestamp * 1000, label: `${formatCount(before)} to ${pods(value)}` }];
  });
  return { ...row, events };
}

export function memoryRow(signals: ContainerSignals[]): TimelineRow {
  const row = { id: 'pods', label: 'Pods' };
  const timed = signals.filter((s) => s.lastOOMKill);
  const kills = signals.reduce((sum, s) => sum + (s.oomKills ?? 0), 0);
  if (timed.length === 0 && kills > 0) return { ...row, events: [], state: `${oomText(kills, signals.some((s) => s.oomKillsAtLeast))}, but not known when` };
  if (timed.length === 0 && signals.every((s) => s.oomKills === undefined)) return { ...row, events: [], state: 'OOM kills are not in the metrics' };
  return {
    ...row,
    events: timed.map((s) => ({
      id: `oom-${s.name}`,
      time: s.lastOOMKill!.getTime(),
      label: 'Out of memory',
      tone: 'bad',
      detail: [`Container ${s.name || '(unnamed)'}.`, s.oomKills === 1 && s.oomKillsAtLeast && 'There can be more OOM kills in the analysis window.', (s.oomKills ?? 0) > 1 && `The last of ${s.oomKillsAtLeast ? 'at least ' : ''}${formatCount(s.oomKills!)} OOM kills in the analysis window; the times of the others are not known.`].filter(Boolean).join(' '),
    })),
  };
}

/* The chart */

const UNIT_SIZE: Record<MemoryUnit, number> = { Mi: MIB, Gi: GIB, Ti: GIB * 1024 };

/** The limit over time, as far as Sartor changed it. */
export function limitSteps(changes: Schemas['Change'][], container: string, resource: Resource, current: number | undefined, analyzedAt: string | undefined): ChartPoint[] {
  const limitOf = (values?: Schemas['NamedResources'][]) => parseResource(values?.find((c) => c.name === container)?.limits?.[resource]);
  const steps: ChartPoint[] = [];
  const live = changes.filter((c) => c.rolledOutAt && limitOf(c.written) !== undefined).sort((a, b) => Date.parse(a.rolledOutAt!) - Date.parse(b.rolledOutAt!));
  for (const c of live) {
    if (steps.length === 0) steps.push({ time: 0, value: limitOf(c.before) ?? null });
    steps.push({ time: Date.parse(c.rolledOutAt!), value: limitOf(c.written)! });
  }
  const now = current ?? null;
  if (steps.length === 0) return now === null ? [] : [{ time: 0, value: now }];
  const seen = Date.parse(analyzedAt ?? '');
  // Somebody else changed it since. When is not known, only when Sartor saw it.
  if (steps.at(-1)!.value !== now && seen > steps.at(-1)!.time) steps.push({ time: seen, value: now });
  return steps;
}

/** The usage of the busiest pod in the unit that reads best; the line stops where no pod ran. */
export function usageChart({ data, resource, container, limit }: { data?: UsageSeries; resource: Resource; /** Undefined when it is the only one. */ container?: string; limit: ChartPoint[] }): TimelineChart {
  const usage = (data?.points ?? []).map((p: UsagePoint) => ({ time: p.timestamp * 1000, value: seriesToBase(resource, p.value) }));
  const highest = [...usage, ...limit].reduce((max, p) => Math.max(max, p.value ?? 0), 0);
  const unit = memoryUnitFor(highest);
  const size = resource === 'memory' ? UNIT_SIZE[unit] : 1;
  const scaled = (p: ChartPoint): ChartPoint => ({ time: p.time, value: p.value === null ? null : p.value / size });
  const sorted: ChartPoint[] = [...usage.map(scaled), ...(data?.gaps ?? []).map((t) => ({ time: t * 1000, value: null }))].sort((a, b) => a.time - b.time);
  const half = ((data?.stepSeconds ?? 60) * 1000) / 2;
  // One sample alone, as of a short run, would be a line without a length.
  const points = sorted.flatMap((p, i) => (p.value !== null && (sorted[i - 1]?.value ?? null) === null && (sorted[i + 1]?.value ?? null) === null ? [p, { ...p, time: p.time + half }] : [p]));
  return {
    label: `${resource === 'cpu' ? 'CPU' : 'Memory'} of the busiest pod${container ? `, container ${container}` : ''}`,
    points,
    limit: limit.map(scaled),
    format: (value) => formatResource(resource, value * size, unit),
  };
}
