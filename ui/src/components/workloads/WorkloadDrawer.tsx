import { useEffect, useRef, useState } from 'react';
import { useInfiniteQuery, useQuery, useQueryClient } from '@tanstack/react-query';
import { X } from 'lucide-react';
import { Link, useSearchParams } from 'react-router';
import { ApprovalPanel } from '@/components/changes/ApprovalPanel';
import type { Tailoring } from '@/lib/api';
import { isOther } from '@/lib/approval';
import { differences } from '@/lib/approvalContent';
import { changeHistory } from '@/lib/changeHistory';
import { changeRecord } from '@/lib/v2/adapters';
import { isMissing } from '@/lib/v2/client';
import { changeQuery, changesQuery } from '@/lib/v2/queries';
import { errorMessage } from '@/components/detail/usageQueries';
import { Loading } from '@/components/State';
import { TailoringAutoscalers } from '@/components/AutoscalerIndicator';
import { GitOpsCell } from '@/components/GitOps';
import { Facts } from '@/components/Page';
import { ConfidenceCell, SizingCell } from '@/components/TailoringSizing';
import { Pill } from '@/components/ops';
import { Button } from '@/components/ui/button';
import { listConfidence } from '@/lib/confidence';
import { DASH, formatCount, pluralCount } from '@/lib/format';
import { gitOpsView } from '@/lib/gitops';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters } from '@/lib/server';
import { excludedReasonText } from '@/lib/workloadDisplay';
import { isAbsent } from '@/lib/workloadState';
import { withParams } from '@/lib/params';
import { NO_FIT_PROFILE } from '@/pages/workloads/view';
import type { FollowedRow, Place } from '@/pages/workloads/followedRows';
import { rowsOf } from '@/pages/workloads/followedRows';
import { FitGauge } from './FitGauge';

function GaugeFacts({ label, amount, unit }: { label: string; amount: FollowedRow['cpu']; unit: string }) {
  if (!amount) return null;
  const req = amount.requested;
  const rec = amount.recommended;
  return (
    <div className="grid gap-1">
      <p className="text-xs font-medium text-muted-foreground">{label}</p>
      <FitGauge used={amount.used} requested={req} recommended={rec} className="max-w-48" />
      <p className="font-mono text-xs tabular-nums text-muted-foreground">
        {amount.used !== undefined && <span>{amount.used.toFixed(2)} used · </span>}
        {amount.used === undefined && <span className="text-muted-foreground">Used unknown · </span>}
        {req.toFixed(2)} → {rec.toFixed(2)} {unit}
      </p>
    </div>
  );
}

function DrawerApproval({ place }: { place: Place }) {
  const client = useQueryClient();
  const { workload: w } = place;
  const ref = { cluster: w.cluster, namespace: w.namespace, kind: w.kind, name: w.name };
  const list = useInfiniteQuery(changesQuery(ref));
  const pending = list.data?.pages.flatMap((p) => p.items).find((c) => c.approval?.state === 'pending');
  const { data: latest, error, refetch, isFetchedAfterMount } = useQuery({ ...changeQuery(pending?.id ?? ''), enabled: !!pending });
  const [shown, setShown] = useState(latest);
  const [version, setVersion] = useState(0);
  const [compared, setCompared] = useState(false);
  const [askedAgain, setAskedAgain] = useState(false);
  if (!pending) return null;
  const other = !!latest && isOther(shown, latest);
  if (latest && latest !== shown && !other) {
    setShown(latest);
    if (latest.approval?.state !== 'pending') setAskedAgain(false);
    else if (shown?.approval?.state === 'approved' && shown.id === latest.id) setAskedAgain(true);
  }
  if (isFetchedAfterMount && !error && !compared) setCompared(true);
  const change = shown ?? latest;
  if (!change?.approval) return list.isPending ? <Loading what="the open change" rows={2} /> : null;
  const [view] = changeHistory({ status: { changes: [changeRecord(change)] } } as unknown as Pick<Tailoring, 'status'>);
  return (
    <section aria-label="Approval" className="border-t border-border pt-4">
      <ApprovalPanel
        key={`${change.approval.digest}-${version}`}
        change={change}
        approval={change.approval}
        total={view.total}
        outdated={other || isMissing(error)}
        differences={other && latest && !isMissing(error) ? differences(change, latest) : []}
        checking={!compared}
        uncheckedBecause={!compared && error && !isMissing(error) ? errorMessage(error) : undefined}
        askedAgain={askedAgain}
        onNewest={() => {
          if (isMissing(error)) client.resetQueries({ queryKey: changeQuery(pending.id).queryKey });
          setShown(isMissing(error) ? undefined : latest);
          setVersion((v) => v + 1);
        }}
        onStale={refetch}
      />
    </section>
  );
}

function DrawerPlace({ place, row, alone }: { place: Place; row: FollowedRow; alone: boolean }) {
  const [selected] = useSelectedClusters();
  const { workload: w, summary: t, state, path } = place;
  return (
    <section className="grid gap-3 border-t border-border pt-4 first:border-t-0 first:pt-0">
      <div className="flex flex-wrap items-center gap-2">
        <Pill tone={state.tone}>{state.label}</Pill>
        {!alone && (
          <span className="text-sm text-muted-foreground">
            in <strong className="font-medium text-foreground">{w.cluster}</strong>
          </span>
        )}
      </div>
      {state.why && <p className="text-sm text-muted-foreground">{state.why}</p>}
      <div className="grid gap-3 sm:grid-cols-2">
        <GaugeFacts label="CPU, all replicas" amount={row.cpu} unit="cores" />
        <GaugeFacts label="Memory, all replicas" amount={row.memory} unit="GiB" />
      </div>
      <Facts
        facts={[
          ...(isAbsent(w) ? [] : [{ label: 'Requests', value: <SizingCell tailoring={t} /> }]),
          ...(listConfidence(t) ? [{ label: 'Confidence', value: <ConfidenceCell tailoring={t} /> }] : []),
          { label: 'Autoscalers', value: <TailoringAutoscalers summary={t} /> },
          { label: 'Deployed by', value: <GitOpsCell view={gitOpsView(t.gitOps)} /> },
          {
            label: 'Fit profile',
            value: t.fitProfile || (t.strategy ? `${t.strategy} strategy` : DASH),
            note: w.fitProfileFound === false ? NO_FIT_PROFILE : undefined,
          },
          ...(!w.savings.included
            ? [{ label: 'In the savings', value: excludedReasonText({ excludedReason: w.savings.excludedReason ?? null, workloadKind: w.kind }) }]
            : []),
        ]}
      />
      <DrawerApproval place={place} />
      <Button asChild className="w-full sm:w-auto">
        <Link to={withClusters(path, selected)}>Open the workload</Link>
      </Button>
    </section>
  );
}

/** Side panel for one row of the workloads table; address uses `drawer=<row key>`. */
export function WorkloadDrawer({ rows }: { rows: FollowedRow[] }) {
  const [params, setParams] = useSearchParams();
  const key = params.get('drawer')?.trim();
  const row = key ? rows.find((r) => r.key === key) : undefined;
  const closeRef = useRef<HTMLButtonElement>(null);
  const [selected] = useSelectedClusters();

  useEffect(() => {
    if (!row) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setParams((p) => withParams(p, { drawer: undefined }), { replace: true });
    };
    document.addEventListener('keydown', onKey);
    closeRef.current?.focus();
    return () => document.removeEventListener('keydown', onKey);
  }, [row, setParams]);

  if (!row) return null;
  const [{ workload: w, path }] = row.places;
  const alone = row.places.length === 1;

  return (
    <>
      <button
        type="button"
        aria-label="Close the workload panel"
        className="fixed inset-0 z-40 bg-background/60 lg:bg-transparent"
        onClick={() => setParams((p) => withParams(p, { drawer: undefined }), { replace: true })}
      />
      <aside
        role="dialog"
        aria-label={`${w.namespace}/${w.name}`}
        className="fixed inset-y-0 right-0 z-50 flex w-full max-w-md flex-col border-l border-border bg-panel shadow-lg motion-reduce:transition-none lg:top-auto lg:h-[calc(100vh-3rem)]"
      >
        <header className="flex shrink-0 items-start gap-2 border-b border-border px-4 py-3">
          <div className="min-w-0 flex-1">
            <h2 className="truncate font-semibold [overflow-wrap:anywhere]">{w.name}</h2>
            <p className="truncate text-sm text-muted-foreground">{[w.namespace, w.kind].filter(Boolean).join(' · ')}</p>
            {row.places.length > 1 && (
              <p className="text-xs text-muted-foreground">
                {formatCount(row.places.length)} {pluralCount(row.places.length, 'cluster')}
              </p>
            )}
          </div>
          <Button ref={closeRef} type="button" variant="ghost" size="icon" aria-label="Close" onClick={() => setParams((p) => withParams(p, { drawer: undefined }), { replace: true })}>
            <X aria-hidden />
          </Button>
        </header>
        <div className="min-h-0 flex-1 overflow-y-auto px-4 py-4">
          {alone ? (
            <DrawerPlace place={row.places[0]!} row={rowsOf([row.places[0]!])[0]!} alone />
          ) : (
            row.places.map((place) => <DrawerPlace key={place.key} place={place} row={rowsOf([place])[0]!} alone={false} />)
          )}
        </div>
        {alone && (
          <footer className="shrink-0 border-t border-border p-4">
            <Button asChild variant="outline" className="w-full">
              <Link to={withClusters(path, selected)}>Full workload page</Link>
            </Button>
          </footer>
        )}
      </aside>
    </>
  );
}
