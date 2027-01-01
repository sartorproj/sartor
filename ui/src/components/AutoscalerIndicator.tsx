import { AlertTriangle } from 'lucide-react';
import type { TailoringSummary } from '@/lib/api';
import { listAutoscalers, type AutoscalerOverview } from '@/lib/scaling';
import { conflictCountLabel } from '@/lib/workloadDisplay';
import { Pill, type PillTone } from './ops';

const KIND_TONES: Record<string, PillTone> = { HPA: 'hpa', KEDA: 'keda', VPA: 'vpa' };

/** HPA / KEDA / VPA badges; unknown kinds are shown as reported. */
export function AutoscalerKindBadges({ kinds }: { kinds: string[] }) {
  return (
    <>
      {kinds.map((kind) => (
        <Pill key={kind} tone={Object.hasOwn(KIND_TONES, kind) ? KIND_TONES[kind] : 'neutral'} className="max-w-[8rem] truncate">
          {kind}
        </Pill>
      ))}
    </>
  );
}

export interface AutoscalerIndicatorProps {
  overview?: AutoscalerOverview;
  /** Conflicts known only by number, from the list endpoint. */
  conflictCount?: number;
  loading?: boolean;
  /** The Tailoring could not be loaded; the overview is a fallback from the list. */
  failed?: boolean;
}

/** Compact HPA / KEDA / VPA badges and a warning icon when autoscalers conflict. */
export function AutoscalerIndicator({ overview, conflictCount = 0, loading, failed }: AutoscalerIndicatorProps) {
  const kinds = overview?.kinds ?? [];
  const conflicts = overview?.conflicts ?? [];
  if (loading && kinds.length === 0) {
    return (
      <span className="text-sm text-muted-foreground" aria-label="Loading autoscalers">
        …
      </span>
    );
  }
  const names = overview?.names ?? [];
  const title = failed
    ? 'Could not load the autoscalers of this workload'
    : names.length > 0
      ? names.join(', ')
      : kinds.length === 0
        ? 'No autoscaler detected'
        : undefined;
  const conflictLabel =
    conflicts.length > 0
      ? `${conflicts.length === 1 ? 'Autoscaler conflict' : `${conflicts.length} autoscaler conflicts`}: ${conflicts.join('; ')}`
      : conflictCount > 0
        ? conflictCountLabel(conflictCount)
        : undefined;
  return (
    <div className="flex items-center gap-1 whitespace-nowrap" title={title}>
      {kinds.length === 0 && <span className="text-sm text-muted-foreground">{failed ? '?' : '-'}</span>}
      <AutoscalerKindBadges kinds={kinds} />
      {conflictLabel && (
        <span
          role="img"
          tabIndex={0}
          aria-label={conflictLabel}
          title={conflicts.length > 0 ? conflicts.join('\n') : conflictLabel}
          className="inline-flex cursor-help text-warn"
        >
          <AlertTriangle className="w-4 h-4" />
        </span>
      )}
    </div>
  );
}

/** The autoscaler indicator of a Tailorings list row. */
export function TailoringAutoscalers({ summary }: { summary: TailoringSummary }) {
  const listed = listAutoscalers(summary);
  if (!listed) return null;
  return <AutoscalerIndicator overview={{ kinds: listed.kinds, names: [], conflicts: [] }} conflictCount={listed.conflicts} />;
}
