import { useMemo, useState } from 'react';
import { useSearchParams } from 'react-router';
import { FilterBar } from '@/components/FilterBar';
import { FilterSelect } from '@/components/FilterSelect';
import { Panel } from '@/components/Page';
import { Pill } from '@/components/ops';
import { ServerMessage } from '@/components/ServerMessage';
import { SearchField } from '@/components/SearchField';
import { State } from '@/components/State';
import { Button } from '@/components/ui/button';
import type { DiscoverySkipped } from '@/lib/api';
import { skipReason } from '@/lib/discovery';
import { DASH, formatCount, pluralCount } from '@/lib/format';
import { withParams } from '@/lib/params';
import { DiscoveryPage } from './NotFollowed';

const PAGE = 100;

/** Those that a complete report would have come first. */
const byImportance = (a: DiscoverySkipped, b: DiscoverySkipped) => Number(skipReason(b.reason).missing ?? false) - Number(skipReason(a.reason).missing ?? false) || a.name.localeCompare(b.name);

function List({ workloads, showCluster }: { workloads: DiscoverySkipped[]; showCluster: boolean }) {
  const [limit, setLimit] = useState(PAGE);
  const rest = workloads.length - limit;
  return (
    <>
      <ul>
        {workloads.slice(0, limit).map((w, i) => {
          const reason = skipReason(w.reason);
          return (
            <li key={i} className="grid gap-x-4 gap-y-1 border-b border-border px-4 py-2.5 last:border-0 sm:grid-cols-[minmax(0,1fr)_minmax(0,1.4fr)]">
              <div className="min-w-0">
                <p className="font-medium [overflow-wrap:anywhere]">{w.name || DASH}</p>
                <p className="text-muted-foreground [overflow-wrap:anywhere]">{[w.namespace, w.kind, showCluster && w.cluster].filter(Boolean).join(' · ')}</p>
              </div>
              <div className="min-w-0">
                <Pill tone={reason.missing ? 'warn' : 'neutral'}>{reason.label}</Pill>
                {w.message && <ServerMessage text={w.message} className="mt-1 text-muted-foreground" />}
              </div>
            </li>
          );
        })}
      </ul>
      {rest > 0 && (
        <div className="border-t border-border p-2">
          <Button variant="ghost" onClick={() => setLimit((n) => n + PAGE)}>
            Show {formatCount(Math.min(rest, PAGE))} more of {formatCount(rest)}
          </Button>
        </div>
      )}
    </>
  );
}

export function LeftOutList({ workloads, showCluster }: { workloads: DiscoverySkipped[]; showCluster: boolean }) {
  const [params, setParams] = useSearchParams();
  const search = params.get('search')?.trim() ?? '';
  const reason = params.get('reason') ?? undefined;
  const sorted = useMemo(() => [...workloads].sort(byImportance), [workloads]);
  const matching = useMemo(() => {
    const wanted = search.toLowerCase();
    return sorted.filter((w) => (!reason || w.reason === reason) && `${w.namespace}/${w.name} ${w.kind} ${w.cluster ?? ''}`.toLowerCase().includes(wanted));
  }, [sorted, search, reason]);
  const reasons = [...new Set([...sorted.map((w) => w.reason), ...(reason ? [reason] : [])])];
  const set = (change: Record<string, string | undefined>) => setParams((current) => withParams(current, change), { replace: true });
  const clear = () => set({ search: undefined, reason: undefined });
  const filtered = search !== '' || reason !== undefined;
  if (workloads.length === 0) {
    return (
      <Panel flush>
        <State kind="empty" title="The scans left nothing out">
          They could analyze every workload they found.
        </State>
      </Panel>
    );
  }
  return (
    <>
      <FilterBar onClear={filtered ? clear : undefined} result={filtered ? `${formatCount(matching.length)} of ${pluralCount(workloads.length, 'workload')}` : undefined}>
        <SearchField label="Search workloads" value={search} onChange={(value) => set({ search: value })} />
        <FilterSelect label="Reason" all="All reasons" value={reason} options={reasons.map((r) => ({ value: r, label: `${skipReason(r).label} (${formatCount(workloads.filter((w) => w.reason === r).length)})` }))} onChange={(value) => set({ reason: value })} />
      </FilterBar>
      <Panel flush>
        {matching.length > 0 ? (
          <List key={params.toString()} workloads={matching} showCluster={showCluster} />
        ) : (
          <State
            kind="noMatch"
            title="No workload matches"
            action={
              <Button variant="outline" onClick={clear}>
                Clear filters
              </Button>
            }
          >
            {pluralCount(workloads.length, 'workload')} {workloads.length === 1 ? 'is' : 'are'} hidden by the filters.
          </State>
        )}
      </Panel>
    </>
  );
}

/** What the scans found and couldn't analyze. */
export default function LeftOut() {
  return (
    <DiscoveryPage sentence={({ leftOut }) => (leftOut.length === 0 ? 'The scans could analyze everything they found.' : `The scans found ${pluralCount(leftOut.length, 'workload')} without a recommendation, so ${leftOut.length === 1 ? 'it isn’t' : 'they aren’t'} part of any total.`)}>
      {(data) => <LeftOutList workloads={data.leftOut} showCluster={data.scans.length > 1} />}
    </DiscoveryPage>
  );
}
