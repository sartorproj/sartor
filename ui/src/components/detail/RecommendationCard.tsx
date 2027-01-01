import { useState } from 'react';
import { AlertTriangle } from 'lucide-react';
import { Scroller } from '@/components/Scroller';
import { TONE_TEXT } from '@/lib/format';
import { formatMemory } from '@/lib/quantity';
import type { VPARecommendationView } from '@/lib/scaling';
import type { RecommendationGroup } from '@/lib/tailoringDetail';
import { cn } from '@/lib/utils';
import { Button } from '../ui/button';
import { BasisTag, Section } from './primitives';

export const COLLAPSED_CONTAINERS = 6;

const th = 'px-3 pb-2 text-left text-xs font-semibold text-muted-foreground whitespace-nowrap';
const td = 'px-3 py-2.5 align-top';

function vpaValues(v: { cpu?: string; memory?: string } | undefined): string {
  if (!v) return 'not set';
  return [v.cpu && `cpu ${v.cpu}`, v.memory && `memory ${formatMemory(v.memory)}`].filter(Boolean).join(' · ') || 'not set';
}

function VpaBounds({ vpa }: { vpa: VPARecommendationView[] }) {
  return (
    <div className="mt-4 space-y-2 border-t border-border pt-3">
      {vpa.map((v, i) => (
        <div key={v.name ?? i} className="text-xs">
          <div className="flex flex-wrap items-center gap-x-2 text-muted-foreground">
            <span className="font-semibold text-foreground">VPA bounds</span>
            {v.name && <span className="font-mono text-vpa">{v.name}</span>}
            <span className="text-muted-foreground">
              {v.writeBack ? 'applied by write-back' : v.updateMode === 'Off' ? 'recommendation only (updateMode Off)' : 'recommendation only, not written back'}
            </span>
          </div>
          {v.containers.length > 0 ? (
            <ul className="mt-1 space-y-0.5 font-mono text-xs text-muted-foreground">
              {v.containers.map((c, j) => (
                <li key={c.name || j} className="[overflow-wrap:anywhere]">
                  {c.name || '(unnamed)'}: min {vpaValues(c.minAllowed)} · max {vpaValues(c.maxAllowed)}
                </li>
              ))}
            </ul>
          ) : (
            <p className="mt-1 text-muted-foreground">No container bounds recommended.</p>
          )}
          {v.reason && <p className="mt-1 text-muted-foreground">{v.reason}</p>}
        </div>
      ))}
    </div>
  );
}

export function RecommendationCard({
  groups,
  totals,
  totalsAt,
  limitWarnings,
  vpa,
}: {
  groups: RecommendationGroup[];
  /** "CPU 20 cores → 2 cores · Memory …" of all pods. */
  totals?: string;
  /** "at 20 pods". */
  totalsAt?: string;
  /** Containers whose recommended CPU limit is below the observed max. */
  limitWarnings: Set<string>;
  vpa: VPARecommendationView[];
}) {
  const [showAll, setShowAll] = useState(false);
  const shown = showAll ? groups : groups.slice(0, COLLAPSED_CONTAINERS);
  const multi = groups.length > 1;
  return (
    <Section id="recommendation" title="Recommendation" description="Per container, per pod. Change is recommended vs current." bodyClassName="p-0 pb-4">
      {groups.length === 0 ? (
        <p className="px-5 pt-4 text-13 text-muted-foreground">The last analysis has no containers.</p>
      ) : (
        <Scroller className="px-2 pt-3">
          <table className="w-full min-w-[34rem] text-13">
            <thead>
              <tr>
                <th className={th}>Resource</th>
                <th className={th}>Current</th>
                <th className={th}>Recommended</th>
                <th className={th}>Change</th>
                <th className={th}>Based on</th>
              </tr>
            </thead>
            {shown.map((g) => (
              <tbody key={g.container}>
                {(multi || g.container) && (
                  <tr>
                    <td colSpan={5} className="px-3 pb-1.5 pt-2 text-xs text-muted-foreground">
                      container <span className="font-mono text-foreground [overflow-wrap:anywhere]">{g.container || '(unnamed)'}</span>
                    </td>
                  </tr>
                )}
                {g.rows.map((row) => {
                  const warn = row.field === 'cpuLimit' && limitWarnings.has(g.container);
                  return (
                    <tr key={row.field} className="border-t border-border">
                      <td className={cn(td, 'whitespace-nowrap text-muted-foreground')}>{row.label}</td>
                      <td className={cn(td, 'whitespace-nowrap font-mono tabular-nums text-muted-foreground')}>{row.currentText}</td>
                      <td className={cn(td, 'whitespace-nowrap font-mono tabular-nums text-foreground')}>
                        {row.recommendedText}
                        {warn && (
                          <AlertTriangle role="img" aria-label="Below the observed max" className="ml-1.5 inline h-3.5 w-3.5 align-[-2px] text-warn" />
                        )}
                      </td>
                      <td className={cn(td, 'font-mono tabular-nums', TONE_TEXT[row.changeTone])}>{row.changeText}</td>
                      <td className={cn(td, 'text-xs text-muted-foreground')}>
                        <div className="flex flex-wrap items-center gap-1.5">
                          {row.basedOn.basis && <BasisTag basis={row.basedOn.basis} />}
                          <span className="[overflow-wrap:anywhere]">{row.basedOn.text}</span>
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            ))}
            {totals && (
              <tfoot>
                <tr className="border-t-2 border-border">
                  <td colSpan={2} className="px-3 py-2.5 text-xs text-muted-foreground">
                    Whole workload {totalsAt}
                  </td>
                  <td colSpan={3} className="px-3 py-2.5 font-mono text-13 text-foreground">
                    {totals}
                  </td>
                </tr>
              </tfoot>
            )}
          </table>
        </Scroller>
      )}
      {groups.length > COLLAPSED_CONTAINERS && (
        <div className="px-5 pt-2">
          <Button variant="outline" size="sm" className="h-7 text-xs" onClick={() => setShowAll((v) => !v)}>
            {showAll ? `Show the first ${COLLAPSED_CONTAINERS} containers` : `Show all ${groups.length} containers`}
          </Button>
        </div>
      )}
      <p className="px-5 pt-3 text-xs text-muted-foreground">m = millicores (1000m = 1 core). Mi and Gi = mebibytes and gibibytes. “none set” means the pod spec has no value today.</p>
      {vpa.length > 0 && (
        <div className="px-5">
          <VpaBounds vpa={vpa} />
        </div>
      )}
    </Section>
  );
}
