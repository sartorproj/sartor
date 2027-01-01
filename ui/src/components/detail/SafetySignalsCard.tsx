import { useState } from 'react';
import { Scroller } from '@/components/Scroller';
import { TONE_TEXT } from '@/lib/format';
import { oomValue, throttlingValue, type ContainerSignals, type SignalValue } from '@/lib/provisioning';
import { cn } from '@/lib/utils';
import { Button } from '../ui/button';
import { COLLAPSED_CONTAINERS } from './RecommendationCard';
import { Section } from './primitives';

const SEVERITY = { bad: 0, warn: 1, info: 2, good: 2, neutral: 2 } as const;
const severity = (s: ContainerSignals) => Math.min(SEVERITY[oomValue(s).tone], SEVERITY[throttlingValue(s).tone]);

const th = 'px-3 pb-2 text-left text-xs font-semibold text-muted-foreground whitespace-nowrap';
const td = 'px-3 py-2.5 align-top';

function Value({ value }: { value: SignalValue }) {
  return (
    <td className={td}>
      <span className={cn('font-mono tabular-nums', value.tone === 'neutral' ? 'text-foreground' : TONE_TEXT[value.tone])}>{value.text}</span>
      {value.detail && <span className="ml-1.5 text-xs text-muted-foreground">{value.detail}</span>}
    </td>
  );
}

/** OOM kills, throttling and restarts per container; unknown and "no CPU limit" are told apart from zero. */
export function SafetySignalsCard({ signals, evidence }: { signals: ContainerSignals[]; /** Why the server calls the workload under-provisioned. */ evidence?: string }) {
  const [showAll, setShowAll] = useState(false);
  const sorted = [...signals].sort((a, b) => severity(a) - severity(b));
  const shown = showAll ? sorted : sorted.slice(0, COLLAPSED_CONTAINERS);
  return (
    <Section id="signals" title="OOM kills and throttling" description="Whether a container ran short of memory or CPU in the analysis window, over all its pods." bodyClassName="p-0 pb-3">
      {evidence && <p className="max-w-[1000px] px-5 pt-3 text-13 text-muted-foreground [overflow-wrap:anywhere]">{evidence}</p>}
      <Scroller className="px-2 pt-3">
        <table className="w-full min-w-[34rem] text-13">
          <thead>
            <tr>
              <th className={th}>Container</th>
              <th className={th}>OOM kills</th>
              <th className={th}>CPU throttling</th>
              <th className={th}>Restarts</th>
            </tr>
          </thead>
          <tbody>
            {shown.map((s, i) => (
              <tr key={s.name || i} className="border-t border-border">
                <td className={cn(td, 'font-mono text-foreground [overflow-wrap:anywhere]')}>{s.name || '(unnamed)'}</td>
                <Value value={oomValue(s)} />
                <Value value={throttlingValue(s)} />
                <Value value={s.restarts === undefined ? { text: 'Unknown', tone: 'warn' } : { text: String(s.restarts), tone: 'neutral' }} />
              </tr>
            ))}
          </tbody>
        </table>
      </Scroller>
      {signals.length > COLLAPSED_CONTAINERS && (
        <div className="px-5 pt-2">
          <Button variant="outline" size="sm" className="h-7 text-xs" onClick={() => setShowAll((v) => !v)}>
            {showAll ? `Show the first ${COLLAPSED_CONTAINERS} containers` : `Show all ${signals.length} containers`}
          </Button>
        </div>
      )}
    </Section>
  );
}
