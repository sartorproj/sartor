import { asList, asRecord, type Tailoring, type TailoringSummary } from './api';
import { isFiniteNumber, type Tone } from './format';
import { formatResource, memoryUnitFor, parseResource, type Resource } from './resourceUnits';
import { windowText, type SummaryWarning } from './tailoringDetail';

/** From this score on, Sartor lowers requests and limits by itself again. */
export const MEDIUM_CONFIDENCE = 50;
const HIGH_CONFIDENCE = 80;

const LEVELS: Record<string, { label: string; tone: Tone }> = {
  high: { label: 'High', tone: 'good' },
  medium: { label: 'Medium', tone: 'neutral' },
  low: { label: 'Low', tone: 'warn' },
};

const REASON_TITLES: Record<string, string> = {
  ShortHistory: 'Short history',
  RecentRollout: 'Recent rollout',
  ShortLivedPods: 'Short-lived pods',
  QuietWindow: 'Quieter than usual',
  WindowsDisagree: 'Busier than usual',
  MissingSignals: 'Missing metrics',
};

export interface ConfidenceLevelView {
  /** 0-100. */
  score: number;
  label: string;
  tone: Tone;
  /** Sartor does not lower anything by itself. */
  held: boolean;
}

export interface ConfidenceReasonView {
  /** undefined for codes of newer servers. */
  title?: string;
  message?: string;
  /** Points taken off the score. */
  impact?: number;
}

export interface WindowUsageView {
  /** "last 7 days". */
  label: string;
  dataFrom?: Date;
}

export const USAGE_COLUMNS = [
  { key: 'p95CPU', label: 'P95 CPU', resource: 'cpu' },
  { key: 'p99CPU', label: 'P99 CPU', resource: 'cpu' },
  { key: 'p95Memory', label: 'P95 memory', resource: 'memory' },
  { key: 'p99Memory', label: 'P99 memory', resource: 'memory' },
] as const satisfies ReadonlyArray<{ key: string; label: string; resource: Resource }>;

export interface ConfidenceView extends ConfidenceLevelView {
  reasons: ConfidenceReasonView[];
  /** The analysis window, then the longer one it was compared with, if any. */
  windows: WindowUsageView[];
  /** values[window][column]; undefined when unknown. */
  containers: Array<{ name: string; values: Array<Array<string | undefined>> }>;
}

function text(value: unknown): string | undefined {
  return typeof value === 'string' && value.trim() ? value.trim() : undefined;
}

function levelView(rawScore: unknown, rawLevel: unknown): ConfidenceLevelView | undefined {
  if (!isFiniteNumber(rawScore)) return undefined;
  const score = Math.min(100, Math.max(0, Math.round(rawScore)));
  const level = text(rawLevel) ?? (score >= HIGH_CONFIDENCE ? 'high' : score >= MEDIUM_CONFIDENCE ? 'medium' : 'low');
  const known = Object.hasOwn(LEVELS, level) ? LEVELS[level] : { label: level, tone: 'neutral' as const };
  return { score, ...known, held: level === 'low' };
}

/** undefined before the first scored analysis and on servers without it. */
export function listConfidence(t: TailoringSummary): ConfidenceLevelView | undefined {
  return levelView(t.confidenceScore, t.confidenceLevel);
}

/** status.lastAnalysis.confidence for display; undefined when the server does not report one. */
export function recommendationConfidence(tailoring: Pick<Tailoring, 'status'>): ConfidenceView | undefined {
  return confidenceView(asRecord(asRecord(tailoring.status).lastAnalysis).confidence);
}

/** A confidence as the server sends it, for display. */
export function confidenceView(value: unknown): ConfidenceView | undefined {
  const raw = asRecord(value);
  const level = levelView(raw.score, raw.level);
  if (!level) return undefined;
  const windows = asList(raw.windows).map(asRecord);
  const byName = windows.map((w) => new Map(asList(w.containers).map(asRecord).map((c) => [text(c.name) ?? '', c])));
  const names = [...new Set(byName.flatMap((m) => [...m.keys()]))];
  return {
    ...level,
    reasons: asList(raw.reasons).flatMap((item) => {
      const r = asRecord(item);
      const code = text(r.code);
      const message = text(r.message);
      const title = code && Object.hasOwn(REASON_TITLES, code) ? REASON_TITLES[code] : message ? undefined : code;
      return title || message ? [{ title, message, impact: isFiniteNumber(r.impact) && r.impact > 0 ? r.impact : undefined }] : [];
    }),
    windows: windows.map((w, i) => {
      const from = Date.parse(text(w.dataFrom) ?? '');
      return { label: windowText(text(w.window)) ?? (i === 0 ? 'analysis window' : 'longer window'), dataFrom: Number.isNaN(from) ? undefined : new Date(from) };
    }),
    containers: names.map((name) => {
      const parsed = byName.map((m) =>
        USAGE_COLUMNS.map(({ key }) => {
          const value = asRecord(m.get(name))[key];
          return typeof value === 'string' || typeof value === 'number' ? parseResource(String(value)) : undefined;
        }),
      );
      return {
        name,
        values: parsed.map((row) =>
          row.map((value, col) => {
            const { resource } = USAGE_COLUMNS[col];
            // One unit per column, so the windows compare at a glance.
            return value === undefined ? undefined : formatResource(resource, value, resource === 'memory' ? memoryUnitFor(...parsed.map((r) => r[col])) : undefined);
          }),
        ),
      };
    }),
  };
}

/** Why nothing is getting smaller, for the summary. */
export function confidenceWarning(c: ConfidenceView | undefined): SummaryWarning[] {
  if (!c?.held) return [];
  return [
    {
      key: 'confidence',
      title: `Low confidence in this recommendation (${c.score} of 100)`,
      detail: ': Sartor does not lower requests or limits automatically for now. Increases are still written.',
    },
  ];
}
