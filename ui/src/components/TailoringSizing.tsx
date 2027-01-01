import { AlertTriangle } from 'lucide-react';
import type { TailoringSummary } from '@/lib/api';
import { listConfidence } from '@/lib/confidence';
import { sizingSummary, type SizingSummary } from '@/lib/provisioning';
import { Pill } from './ops';

/** The Sizing cell: too much, too little or right, with the OOM kills and throttling behind it. */
export function SizingCell({ tailoring }: { tailoring: TailoringSummary }) {
  return <Sizing summary={sizingSummary(tailoring)} />;
}

export function Sizing({ summary: s }: { summary: SizingSummary | undefined }) {
  if (!s) return <span className="text-muted-foreground">-</span>;
  return (
    <div className="space-y-1">
      <Pill tone={s.badge.tone}>{s.badge.label}</Pill>
      {s.problems.length > 0 && (
        <div className="flex flex-wrap gap-1">
          {s.problems.map((p) => (
            <Pill key={p.text} tone={p.tone} className="font-normal">
              {p.text}
            </Pill>
          ))}
        </div>
      )}
      {s.throttling && <div className="whitespace-nowrap text-xs text-muted-foreground">{s.throttling}</div>}
      {s.unknown && <div className="whitespace-nowrap text-xs text-warn">{s.unknown}</div>}
    </div>
  );
}

/** How far the recommendation can be trusted; a low score also stops automatic decreases. */
export function ConfidenceCell({ tailoring }: { tailoring: TailoringSummary }) {
  const c = listConfidence(tailoring);
  if (!c) return <span className="text-muted-foreground">-</span>;
  return (
    <div className="whitespace-nowrap" title={c.held ? 'Sartor does not lower requests or limits automatically while the confidence is low' : undefined}>
      <Pill tone={c.tone}>
        {c.label} <span className="font-mono tabular-nums">{c.score}</span>
      </Pill>
      {c.held && <div className="mt-1 text-xs text-muted-foreground">decreases on hold</div>}
    </div>
  );
}

export function UnderProvisionedCount({ tailorings }: { tailorings: TailoringSummary[] }) {
  const n = tailorings.filter((t) => t.provisioning === 'underProvisioned').length;
  if (n === 0) return null;
  return (
    <Pill tone="warn">
      <AlertTriangle />
      {n} under-provisioned
    </Pill>
  );
}
