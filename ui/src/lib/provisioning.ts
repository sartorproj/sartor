import { asList, asRecord, type Tailoring, type TailoringSummary } from './api';
import { formatCount, isFiniteNumber, type Tone } from './format';
import type { Verdict } from './tailoringDetail';

/** The server treats a container as short of CPU from this share of throttled periods, and warns from the lower one. */
export const THROTTLED_SHORT_PERCENT = 25;
export const THROTTLED_WARN_PERCENT = 5;

export const PROVISIONING_LABELS: Record<string, string> = {
  underProvisioned: 'Under-provisioned',
  overProvisioned: 'Over-provisioned',
  ok: 'Right-sized',
  unknown: 'Unknown',
};

const PROVISIONING_TONES: Record<string, Tone> = { underProvisioned: 'warn', overProvisioned: 'good', ok: 'good' };

function text(value: unknown): string | undefined {
  return typeof value === 'string' && value.trim() ? value.trim() : undefined;
}

const nonNegative = (value: unknown) => (isFiniteNumber(value) && value >= 0 ? value : undefined);

/** Values added by newer servers are shown as sent. */
export function provisioningBadge(raw: unknown): Verdict['badge'] | undefined {
  const value = text(raw);
  if (!value) return undefined;
  return {
    label: Object.hasOwn(PROVISIONING_LABELS, value) ? PROVISIONING_LABELS[value] : value,
    tone: Object.hasOwn(PROVISIONING_TONES, value) ? PROVISIONING_TONES[value] : 'neutral',
  };
}

export function throttledTone(percent: number): Tone {
  if (percent >= THROTTLED_SHORT_PERCENT) return 'bad';
  return percent >= THROTTLED_WARN_PERCENT ? 'warn' : 'neutral';
}

export const oomText = (kills: number, atLeast?: boolean) => `${atLeast ? 'At least ' : ''}${formatCount(kills)} OOM ${kills === 1 ? 'kill' : 'kills'}`;
const percentText = (percent: number) => (percent > 0 && percent < 1 ? '<1%' : `${Math.round(percent)}%`);

/* ------------------------------------------------------------------ */
/* Tailoring list                                                      */
/* ------------------------------------------------------------------ */

export interface SizingSummary {
  badge: Verdict['badge'];
  problems: Array<{ text: string; tone: Tone }>;
  /** "no CPU limit" or "0% throttled"; undefined when throttling is a problem or not fully known. */
  throttling?: string;
  /** "OOM kills and throttling unknown"; undefined when both are known for every container. */
  unknown?: string;
}

export type SizingFields = Pick<TailoringSummary, 'provisioning' | 'oomKills' | 'oomKillsAtLeast' | 'maxCpuThrottledPercent' | 'noCPULimit' | 'signalsUnknown'>;

/** undefined before the first analysis and on servers without provisioning. */
export function sizingSummary(t: SizingFields): SizingSummary | undefined {
  const badge = provisioningBadge(t.provisioning);
  if (!badge) return undefined;
  const oomKills = nonNegative(t.oomKills);
  const throttled = nonNegative(t.maxCpuThrottledPercent);
  const problems: SizingSummary['problems'] = [];
  if (oomKills) problems.push({ text: oomText(oomKills, t.oomKillsAtLeast), tone: 'bad' });
  if (throttled !== undefined && throttled >= THROTTLED_WARN_PERCENT) problems.push({ text: `${percentText(throttled)} throttled`, tone: throttledTone(throttled) });
  const noLimit = t.noCPULimit === true;
  const missing = [oomKills === undefined && 'OOM kills', throttled === undefined && !noLimit && 'throttling'].filter(Boolean).join(' and ');
  const partly = t.signalsUnknown === true;
  let throttling: string | undefined;
  if (noLimit) throttling = 'no CPU limit';
  else if (throttled !== undefined && throttled < THROTTLED_WARN_PERCENT && !partly) throttling = `${percentText(throttled)} throttled`;
  let unknown: string | undefined;
  if (missing) unknown = `${missing.charAt(0).toUpperCase()}${missing.slice(1)} unknown`;
  else if (partly) unknown = noLimit ? 'OOM kills partly unknown' : 'OOM kills or throttling partly unknown';
  return { badge, problems, throttling, unknown };
}

/* ------------------------------------------------------------------ */
/* Tailoring detail                                                    */
/* ------------------------------------------------------------------ */

export interface SignalValue {
  text: string;
  detail?: string;
  tone: Tone;
}

export interface ContainerSignals {
  name: string;
  oomKills?: number;
  /** There can be more, because the container restarted several times at once and not only for memory. */
  oomKillsAtLeast?: boolean;
  /** undefined when unknown; see noCPULimit for a container that cannot be throttled. */
  throttledPercent?: number;
  noCPULimit: boolean;
  lastOOMKill?: Date;
  restarts?: number;
}

/** One entry per analysed container; undefined on servers that do not read the signals. */
export function containerSignals(tailoring: Pick<Tailoring, 'status'>): ContainerSignals[] | undefined {
  const status = asRecord(tailoring.status);
  const analysis = asRecord(status.lastAnalysis);
  // The server leaves signals out when it knows nothing about any container.
  if (!Array.isArray(analysis.signals) && !text(status.provisioning)) return undefined;
  const signals = new Map(
    asList(analysis.signals)
      .map(asRecord)
      .map((s) => [text(s.name) ?? '', s]),
  );
  const names = [...new Set([...asList(analysis.containers).map((c) => text(asRecord(c).name) ?? ''), ...signals.keys()])];
  return names.map((name) => parseSignals(name, signals.get(name)));
}

/** A ContainerSignals of the server; without one, everything is unknown. */
export function parseSignals(name: string, raw: unknown): ContainerSignals {
  const s = asRecord(raw);
  const last = Date.parse(text(s.lastOOMKill) ?? '');
  return {
    name,
    oomKills: nonNegative(s.oomKills),
    oomKillsAtLeast: s.oomKillsAtLeast === true ? true : undefined,
    throttledPercent: nonNegative(s.cpuThrottledPercent),
    noCPULimit: s.noCPULimit === true,
    lastOOMKill: Number.isNaN(last) ? undefined : new Date(last),
    restarts: nonNegative(s.restarts),
  };
}

const UNKNOWN: SignalValue = { text: 'Unknown', detail: 'not in the metrics source', tone: 'warn' };

export function throttlingValue(s: ContainerSignals): SignalValue {
  if (s.noCPULimit) return { text: 'No CPU limit', detail: 'cannot be throttled', tone: 'neutral' };
  const p = s.throttledPercent;
  if (p === undefined) return UNKNOWN;
  if (p >= THROTTLED_SHORT_PERCENT) return { text: percentText(p), detail: 'of CPU periods: short of CPU, and its measured usage is capped by the limit', tone: 'bad' };
  if (p >= THROTTLED_WARN_PERCENT) return { text: percentText(p), detail: 'of CPU periods: bursts are slowed down', tone: 'warn' };
  return { text: percentText(p), detail: 'of CPU periods', tone: 'neutral' };
}

export function oomValue(s: ContainerSignals): SignalValue {
  if (s.oomKills === undefined) return UNKNOWN;
  if (s.oomKills === 0) return { text: 'None', tone: 'neutral' };
  return { text: `${s.oomKillsAtLeast ? 'At least ' : ''}${formatCount(s.oomKills)}`, detail: s.lastOOMKill && `last on ${s.lastOOMKill.toLocaleString()}`, tone: 'bad' };
}

function names(signals: ContainerSignals[]): string {
  const shown = signals.slice(0, 2).map((s) => s.name || '(unnamed)');
  return signals.length > 2 ? `${shown.join(', ')} +${signals.length - 2}` : shown.join(' and ');
}

export interface SafetyWarning {
  key: 'oom' | 'throttled' | 'unknown';
  title: string;
  detail: string;
  severe?: boolean;
}

/** What the summary has to say about OOM kills, throttling and missing signals, worst first. */
export function safetyWarnings(signals: ContainerSignals[] | undefined): SafetyWarning[] {
  if (!signals) return [];
  const warnings: SafetyWarning[] = [];
  const killed = signals.filter((s) => (s.oomKills ?? 0) > 0).sort((a, b) => b.oomKills! - a.oomKills!);
  if (killed.length > 0) {
    const total = killed.reduce((sum, s) => sum + s.oomKills!, 0);
    warnings.push({
      key: 'oom',
      title: `${oomText(total, killed.some((s) => s.oomKillsAtLeast))} (${names(killed)})`,
      detail: ': it needs more memory. Sartor does not lower the memory of a container that was OOM-killed in the analysis window.',
      severe: true,
    });
  }
  const throttled = signals
    .filter((s) => !s.noCPULimit && (s.throttledPercent ?? 0) >= THROTTLED_WARN_PERCENT)
    .sort((a, b) => b.throttledPercent! - a.throttledPercent!);
  if (throttled.length > 0) {
    const [worst] = throttled;
    const short = worst.throttledPercent! >= THROTTLED_SHORT_PERCENT;
    warnings.push({
      key: 'throttled',
      title: `CPU throttled in ${percentText(worst.throttledPercent!)} of periods (${worst.name || '(unnamed)'}${throttled.length > 1 ? ` +${throttled.length - 1}` : ''})`,
      detail: short ? ': the CPU limit holds it back, so measured usage is only a lower bound of what it needs.' : ': the CPU limit slows down its bursts.',
      severe: short,
    });
  }
  const unknown = signals.filter((s) => s.oomKills === undefined || (s.throttledPercent === undefined && !s.noCPULimit));
  if (unknown.length > 0) {
    const throttling = unknown.some((s) => s.throttledPercent === undefined && !s.noCPULimit);
    const what = [unknown.some((s) => s.oomKills === undefined) && 'OOM kills', throttling && 'throttling']
      .filter(Boolean)
      .join(' and ');
    warnings.push({
      key: 'unknown',
      title: `${what.charAt(0).toUpperCase()}${what.slice(1)} unknown (${names(unknown)})`,
      detail: `: the metrics source has no data for it, so a shortage would not show here.${throttling ? ' If a CPU limit throttles the container, the recommended CPU is too low.' : ''}`,
    });
  }
  return warnings;
}

/**
 * Aligns the verdict with status.provisioning, which also knows about OOM
 * kills and throttling. The verdict alone only compares requests.
 */
export function withProvisioning(verdict: Verdict, tailoring: Pick<Tailoring, 'status'>): Verdict {
  const status = asRecord(tailoring.status);
  const provisioning = text(status.provisioning);
  const badge = provisioningBadge(provisioning);
  if (!badge) return verdict;
  if (provisioning === 'underProvisioned') {
    const reason = asList(status.conditions).map(asRecord).find((c) => c.type === 'UnderProvisioned')?.reason;
    if (reason === 'OOMKilled') return { ...verdict, badge, headline: 'The workload runs out of memory' };
    if (reason === 'CPUThrottled') return { ...verdict, badge, headline: 'The CPU limit holds the workload back' };
    const requestsSayMore = verdict.badge.label === 'Under-provisioned' || verdict.badge.label === 'Mixed';
    return { ...verdict, badge, headline: requestsSayMore ? verdict.headline : 'A request or memory limit is too low' };
  }
  if (provisioning === 'ok') return { ...verdict, badge, headline: 'Requests are close to what the pods use' };
  if (provisioning === 'unknown') return { ...verdict, badge, headline: 'Requests fit the measured use, but signs of a shortage are unknown' };
  return { ...verdict, badge };
}
