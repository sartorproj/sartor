import { useState } from 'react';
import { Scroller } from '@/components/Scroller';
import { MEDIUM_CONFIDENCE, USAGE_COLUMNS, type ConfidenceView } from '@/lib/confidence';
import { cn } from '@/lib/utils';
import { Eyebrow, Pill } from '../ops';
import { Button } from '../ui/button';
import { COLLAPSED_CONTAINERS } from './RecommendationCard';
import { ScoreMeter, Section } from './primitives';

const th = 'px-3 pb-2 text-left text-xs font-semibold text-muted-foreground whitespace-nowrap';
const td = 'px-3 py-1.5 align-baseline';

function headline(view: ConfidenceView): string {
  if (view.held) return 'Decreases are on hold';
  return view.reasons.length > 0 ? 'The measured usage may not tell everything' : 'The measured usage represents this workload well';
}

function WindowUsage({ view }: { view: ConfidenceView }) {
  const [showAll, setShowAll] = useState(false);
  const { windows, containers } = view;
  const shown = showAll ? containers : containers.slice(0, COLLAPSED_CONTAINERS);
  return (
    <div className="mt-4 border-t border-border pt-3">
      <h3>
        <Eyebrow>Usage of the busiest pod</Eyebrow>
      </h3>
      {windows.length === 1 && <p className="mt-1 text-xs text-muted-foreground">There is no usage from a longer window to compare it with.</p>}
      <Scroller className="-mx-3 mt-2">
        <table className="w-full min-w-[40rem] text-13">
          <thead>
            <tr>
              <th className={th}>Container</th>
              <th className={th}>Window</th>
              {USAGE_COLUMNS.map((c) => (
                <th key={c.key} className={th}>
                  {c.label}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>
            {shown.map((c) =>
              windows.map((w, i) => (
                <tr key={`${c.name}-${i}`} className={cn(i === 0 && 'border-t border-border')}>
                  {i === 0 && (
                    <th scope="rowgroup" rowSpan={windows.length} className="px-3 py-1.5 text-left align-baseline font-mono font-normal text-foreground [overflow-wrap:anywhere]">
                      {c.name || '(unnamed)'}
                    </th>
                  )}
                  <td className={cn(td, 'whitespace-nowrap text-muted-foreground')}>
                    {w.label}
                    {w.dataFrom && <span className="text-muted-foreground"> · data since {w.dataFrom.toLocaleDateString(undefined, { month: 'short', day: 'numeric' })}</span>}
                  </td>
                  {c.values[i].map((value, col) => (
                    <td key={USAGE_COLUMNS[col].key} className={cn(td, 'font-mono tabular-nums', value === undefined ? 'text-warn' : 'text-foreground')}>
                      {value ?? 'unknown'}
                    </td>
                  ))}
                </tr>
              )),
            )}
          </tbody>
        </table>
      </Scroller>
      {containers.length > COLLAPSED_CONTAINERS && (
        <Button variant="outline" size="sm" className="mt-2 h-7 text-xs" onClick={() => setShowAll((v) => !v)}>
          {showAll ? `Show the first ${COLLAPSED_CONTAINERS} containers` : `Show all ${containers.length} containers`}
        </Button>
      )}
    </div>
  );
}

/** How far the recommendation can be trusted, what lowered the score, and what a low score stops. */
export function ConfidenceCard({ view }: { view: ConfidenceView }) {
  return (
    <Section
      id="confidence"
      title="Recommendation confidence"
      description="How well the measured usage represents this workload. The fit profile has its own pattern confidence."
      actions={<Pill tone={view.tone}>{view.label}</Pill>}
    >
      <div className="flex flex-col gap-4 md:flex-row md:items-start">
        <div className="min-w-0 flex-1">
          <h3 className="text-base font-semibold text-foreground">{headline(view)}</h3>
          {view.held && (
            <p className="mt-1 max-w-[900px] text-13 text-muted-foreground">
              Sartor does not lower requests or limits automatically until the score is at least {MEDIUM_CONFIDENCE}. Increases are still written, and an MCP client can still apply
              decreases with <code className="font-mono text-xs">apply_recommendations</code>.
            </p>
          )}
          {view.reasons.length > 0 && (
            <ul aria-label="What lowered the score" className="mt-3 max-w-[900px] text-13">
              {view.reasons.map((r, i) => (
                <li key={i} className="flex items-baseline justify-between gap-6 border-t border-border/60 py-2">
                  <span className="min-w-0 text-muted-foreground [overflow-wrap:anywhere]">
                    {r.title && <b className="font-semibold text-foreground">{r.title}</b>}
                    {r.title && r.message && '. '}
                    {r.message}
                  </span>
                  {r.impact !== undefined && (
                    <span className="shrink-0 whitespace-nowrap font-mono text-xs tabular-nums text-muted-foreground">
                      −{r.impact} {r.impact === 1 ? 'point' : 'points'}
                    </span>
                  )}
                </li>
              ))}
            </ul>
          )}
        </div>
        <ScoreMeter label="Score" value={view.score} unit="of 100" tone={view.tone} note={view.reasons.length === 0 ? 'nothing lowered it' : undefined} />
      </div>
      {view.containers.length > 0 && <WindowUsage view={view} />}
    </Section>
  );
}
