import { formatDistance } from 'date-fns';
import { AlertTriangle, CheckCircle, Clock } from 'lucide-react';
import type { TailoringSummary } from '@/lib/api';
import { analysisHealth, describeAnalysis, type AnalysisDescription } from '@/lib/analytics';
import { serverText } from '@/lib/serverText';
import { Pill, type PillTone } from './ops';

const REASON_TONES: Record<AnalysisDescription['kind'], PillTone> = {
  failing: 'bad',
  warning: 'warn',
  pending: 'neutral',
  analyzed: 'neutral',
};

const relative = (date: Date, now: Date) => formatDistance(date, now, { addSuffix: true });

function nextAnalysisText(d: AnalysisDescription, now: Date): string | undefined {
  if (!d.nextAnalysis) return undefined;
  const noun = d.kind === 'failing' ? 'Retry' : 'Next analysis';
  return d.nextAnalysis.overdue
    ? `${noun} overdue (due ${relative(d.nextAnalysis.at, now)})`
    : `${noun} ${relative(d.nextAnalysis.at, now)}`;
}

/** The Last Analysis cell: when it ran, or why it has not, and when it is tried next. */
export function AnalysisCell({ tailoring, now = new Date() }: { tailoring: TailoringSummary; now?: Date }) {
  const d = describeAnalysis(tailoring, now);
  const next = nextAnalysisText(d, now);
  const failures = d.kind === 'failing' && d.consecutiveFailures > 1 ? `${d.consecutiveFailures} failures in a row` : undefined;
  const showReason = !!d.reason && d.kind !== 'analyzed';

  return (
    <div className="min-w-[12rem] space-y-1">
      <div className="whitespace-nowrap text-muted-foreground">{d.lastAnalysis ? relative(d.lastAnalysis, now) : 'Never'}</div>
      {showReason && (
        <Pill tone={REASON_TONES[d.kind]} title={d.message && serverText(d.message).short} tabIndex={d.message ? 0 : undefined} className="max-w-[16rem] cursor-help">
          {(d.kind === 'failing' || d.kind === 'warning') && <AlertTriangle />}
          <span className="truncate">{d.reason}</span>
          {d.message && <span className="sr-only">: {serverText(d.message).short}</span>}
        </Pill>
      )}
      {(next || failures) && (
        <div className="max-w-[15rem] text-xs text-muted-foreground">{[next, failures].filter(Boolean).join(' · ')}</div>
      )}
    </div>
  );
}

/** Counts of analyzed, failing and warning (per reason), and not yet analyzed Tailorings. */
export function AnalysisHealthSummary({ tailorings, now = new Date() }: { tailorings: TailoringSummary[]; now?: Date }) {
  if (tailorings.length === 0) return null;
  const health = analysisHealth(tailorings, now);
  return (
    <div role="status" aria-label="Analysis health" className="flex flex-wrap items-center gap-1.5">
      <Pill tone="good">
        <CheckCircle />
        {health.analyzed} analyzed
      </Pill>
      {health.failing > 0 && (
        <Pill tone="bad">
          <AlertTriangle />
          {health.failing} failing
        </Pill>
      )}
      {health.failingByReason.map(({ reason, count }) => (
        <Pill key={`failing-${reason}`} className="font-normal">
          {reason}: {count}
        </Pill>
      ))}
      {health.warning > 0 && (
        <Pill tone="warn">
          <AlertTriangle />
          {health.warning} with warnings
        </Pill>
      )}
      {health.warningByReason.map(({ reason, count }) => (
        <Pill key={`warning-${reason}`} className="font-normal">
          {reason}: {count}
        </Pill>
      ))}
      {health.pending > 0 && (
        <Pill>
          <Clock />
          {health.pending} not analyzed yet
        </Pill>
      )}
    </div>
  );
}
