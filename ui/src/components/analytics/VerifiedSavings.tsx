import { useMemo, useState } from 'react';
import { ExternalLink } from 'lucide-react';
import { Link } from 'react-router';
import { EndpointUnavailableError, type VerifiedChange, type VerifiedSavingsReport } from '@/lib/api';
import { clusterLabel, type QueryView } from '@/lib/analytics';
import { webUrl } from '@/lib/changeHistory';
import { changeRequestLabel } from '@/lib/fleet';
import { changeTone, DASH, formatAmount, formatCompactAmount, formatCount, pluralCount, TONE_TEXT } from '@/lib/format';
import { formatMoney } from '@/lib/pricing';
import { useServer } from '@/lib/server';
import { cn } from '@/lib/utils';
import { PHASE_ORDER, phaseLabel } from '@/lib/verification';
import { tailoringName } from '@/lib/paths';
import { ErrorNote } from '../AnalyticsNotes';
import { CoverageNote } from '../CoverageNote';
import { PricingNote } from '../PricingNote';
import { Segmented } from '../detail/primitives';
import { Pill, StatTile } from '../ops';
import { Panel } from '../Page';
import { Scroller } from '../Scroller';
import { Loading, State } from '../State';
import { Button } from '../ui/button';
import { TailoringLink } from '../TailoringLink';
import { Tiles } from './Tiles';

const FIRST_ROWS = 6;
const MORE_ROWS = 50;
const ALL = 'all';

const count = (changes: VerifiedChange[], phase: string) => changes.filter((c) => c.phase === phase).length;

function Total({ label, value, text = formatCompactAmount(value), unit, title }: { label: string; value: number; text?: string; unit: string; title: string }) {
  return (
    <StatTile
      label={label}
      title={title}
      value={
        <span className={TONE_TEXT[changeTone(-value)]}>
          {text}
          <span className="ml-1 font-sans text-xs text-muted-foreground">{unit}</span>
        </span>
      }
      detail="still in place"
    />
  );
}

function Totals({ report }: { report: VerifiedSavingsReport }) {
  const { totals, changes } = report;
  const verified = changes.filter((c) => c.phase === 'Verified');
  const unsized = verified.filter((c) => c.cpuCores === undefined).length;
  const regressed = count(changes, 'Regressed');
  const title = 'Decrease of the requests by the verified changes, times the replicas at the merge (for a job, its pods running on average), as far as it is still in place';
  return (
    <Tiles aria-label="Verified savings totals" className="rounded-md border">
      <Total label="CPU requests saved" value={totals.cpuCores} unit="cores" title={title} />
      <Total label="Memory requests saved" value={totals.memoryGiB} unit="GiB" title={title} />
      {totals.costPerMonth !== undefined && (
        <Total label="Cost saved" value={totals.costPerMonth} text={formatMoney(totals.costPerMonth, report.pricing?.currency)} unit="/ month" title="The saved requests at the prices below" />
      )}
      <StatTile
        label="Verified changes"
        value={formatCount(verified.length)}
        title="Merged changes after which the workload still had enough CPU and memory"
        detail={`of ${formatCount(changes.length)} merged${unsized > 0 ? ` · ${formatCount(unsized)} of unknown size` : ''}`}
      />
      <StatTile
        label="Regressed changes"
        value={<span className={regressed > 0 ? 'text-bad' : undefined}>{formatCount(regressed)}</span>}
        title="Merged changes followed by more OOM kills or CPU throttling than before"
        detail="short of CPU or memory"
      />
    </Tiles>
  );
}

function Saved({ change, value, unit }: { change: VerifiedChange; value: number | undefined; unit: string }) {
  const counted = change.phase === 'Verified';
  let title = counted ? 'What is still in place' : 'What was written; not part of the total';
  if (value === undefined) title = 'The size of this change is not known';
  return (
    <td className={cn('whitespace-nowrap px-3 py-2 text-right align-top font-mono tabular-nums', counted && value !== undefined ? TONE_TEXT[changeTone(-value)] : 'text-muted-foreground')} title={title}>
      {value === undefined ? DASH : `${formatAmount(value)} ${unit}`}
    </td>
  );
}

function ChangesTable({ changes, showCluster }: { changes: VerifiedChange[]; showCluster: boolean }) {
  const th = 'h-8 whitespace-nowrap px-3 font-semibold';
  return (
    <table className="w-full min-w-[44rem] text-13">
      <thead>
        <tr className="border-b border-border bg-panel text-left text-xs text-muted-foreground">
          <th className={th}>Merged</th>
          <th className={th}>Workload</th>
          {showCluster && <th className={th}>Cluster</th>}
          <th className={th}>Request</th>
          <th className={cn(th, 'w-full')}>After the merge</th>
          <th className={cn(th, 'text-right')}>CPU saved</th>
          <th className={cn(th, 'text-right')}>Memory saved</th>
        </tr>
      </thead>
      <tbody>
        {changes.map((c, i) => {
          const phase = phaseLabel(c.phase);
          const url = webUrl(c.prUrl);
          const title = c.inCluster ? 'Without Git' : changeRequestLabel({ provider: c.provider, number: c.prNumber ?? 0 });
          const merged = c.mergedAt ? new Date(c.mergedAt) : undefined;
          return (
            <tr key={`${c.cluster}/${c.namespace}/${c.tailoring}/${c.prNumber}/${i}`} className="border-b border-border/60 last:border-0 hover:bg-muted/50">
              <td className="whitespace-nowrap px-3 py-2 align-top text-muted-foreground">
                {merged && !Number.isNaN(merged.getTime()) ? merged.toLocaleDateString(undefined, { dateStyle: 'medium' }) : DASH}
              </td>
              <td className="whitespace-nowrap px-3 py-2 align-top">
                <TailoringLink of={c} className="font-medium text-primary hover:underline">
                  {tailoringName(c)}
                </TailoringLink>
              </td>
              {showCluster && <td className="whitespace-nowrap px-3 py-2 align-top text-muted-foreground">{clusterLabel(c.cluster)}</td>}
              <td className="whitespace-nowrap px-3 py-2 align-top font-mono text-xs">
                {c.changeId ? (
                  <Link to={`/changes/${encodeURIComponent(c.changeId)}`} className="text-primary hover:underline">
                    {title}
                  </Link>
                ) : url ? (
                  <a href={url} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 text-primary hover:underline">
                    {title}
                    <ExternalLink className="h-3 w-3" />
                  </a>
                ) : (
                  title
                )}
              </td>
              <td className="min-w-[16rem] px-3 py-2 align-top">
                <Pill tone={phase.tone}>{phase.label}</Pill>
                {c.message && <p className="mt-1 text-xs text-muted-foreground [overflow-wrap:anywhere]">{c.message}</p>}
              </td>
              <Saved change={c} value={c.cpuCores} unit="cores" />
              <Saved change={c} value={c.memoryGiB} unit="GiB" />
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}

function Changes({ changes }: { changes: VerifiedChange[] }) {
  const { showClusters } = useServer();
  const [phase, setPhase] = useState(ALL);
  const [limit, setLimit] = useState(FIRST_ROWS);
  const options = useMemo(() => {
    const present = [...new Set([...PHASE_ORDER, ...changes.map((c) => c.phase)])].filter((p) => count(changes, p) > 0);
    return [{ value: ALL, label: `All ${formatCount(changes.length)}` }, ...present.map((p) => ({ value: p, label: `${phaseLabel(p).label} ${formatCount(count(changes, p))}` }))];
  }, [changes]);
  // A phase can empty out on a refresh while it is selected.
  const selected = options.some((o) => o.value === phase) ? phase : ALL;
  const matching = selected === ALL ? changes : changes.filter((c) => c.phase === selected);
  const rest = matching.length - limit;
  return (
    <div className="mt-4">
      {options.length > 2 && (
        <Scroller className="mb-3">
          <Segmented label="Result after the merge" options={options} value={selected} onChange={setPhase} />
        </Scroller>
      )}
      <Scroller className="rounded-md border border-border">
        <ChangesTable changes={matching.slice(0, limit)} showCluster={showClusters && changes.some((c) => c.cluster)} />
      </Scroller>
      {rest > 0 && (
        <Button variant="ghost" size="sm" className="mt-2" onClick={() => setLimit((n) => n + MORE_ROWS)}>
          Show {formatCount(Math.min(rest, MORE_ROWS))} more of {formatCount(rest)}
        </Button>
      )}
    </div>
  );
}

/** What merged changes saved, counted once the workload is known to have enough CPU and memory; nothing on servers that do not check. */
export function VerifiedSavings({ query, clusters = [] }: { query: QueryView<VerifiedSavingsReport>; clusters?: string[] }) {
  const { data, error } = query;
  if (error instanceof EndpointUnavailableError) return null;
  return (
    <Panel id="verified-savings" title="Saved and verified" className="scroll-mt-4">
      <p className="mb-4 max-w-[90ch] text-muted-foreground">
        Merged changes of all workloads{clusters.length > 0 && ` in ${clusters.join(', ')}`}, whatever the filters above. Each workload is watched for OOM kills and CPU throttling for 3 days after the rollout, and only then counts as saved.
        {data && data.changes.length > 0 && ` ${pluralCount(data.changes.length, 'merged change')}; every workload keeps its last 10.`}
      </p>
      <CoverageNote coverage={data?.coverage} className="mb-3" />
      {data ? (
        data.changes.length === 0 ? (
          <State kind="empty" title="No merged pull or merge requests yet" className="px-0">
            The controller only notices a merge with <code className="font-mono">--track-pull-requests</code>.
          </State>
        ) : (
          <>
            <Totals report={data} />
            <PricingNote pricing={data.pricing} className="mt-2" />
            <Changes changes={data.changes} />
          </>
        )
      ) : error ? (
        <ErrorNote error={error} onRetry={query.refetch} what="verified savings" />
      ) : (
        <Loading what="the verified savings" />
      )}
    </Panel>
  );
}
