import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { Maximize2 } from 'lucide-react';
import { Link } from 'react-router';
import { CausePanel, WhatHappened } from '@/components/alerts/EvidencePanels';
import { FixPanel } from '@/components/alerts/FixPanel';
import { ApprovalPanel } from '@/components/changes/ApprovalPanel';
import { usePlace } from '@/components/changes/usePlace';
import { ChangeValues } from '@/components/detail/ChangeHistoryCard';
import { errorMessage } from '@/components/detail/usageQueries';
import { useFeature } from '@/components/FeatureState';
import { Pill } from '@/components/ops';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import type { Tailoring } from '@/lib/api';
import { stateView, severityView } from '@/lib/alerts';
import { isOther } from '@/lib/approval';
import { differences } from '@/lib/approvalContent';
import { changeHistory } from '@/lib/changeHistory';
import { changePhase } from '@/lib/changePhase';
import type { WorkloadRef } from '@/lib/paths';
import { withClusters, workloadPath } from '@/lib/paths';
import { useSelectedClusters } from '@/lib/server';
import { useNow } from '@/lib/useNow';
import { changeRecord } from '@/lib/v2/adapters';
import { isFinal, isMissing, isUnavailable } from '@/lib/v2/client';
import { alertEvidenceQuery, alertQuery, changeQuery, workloadQuery } from '@/lib/v2/queries';
import { WorkloadFacts } from '../workloads/Workload';
import { workloadView } from '../workloads/view';
import type { HomeCaseRef } from './homeCaseRef';

function CaseShell({ title, sub, fullPage, children }: { title: string; sub?: React.ReactNode; fullPage: string; children: React.ReactNode }) {
  const [selected] = useSelectedClusters();
  return (
    <aside className="flex min-h-[min(70vh,40rem)] flex-col overflow-hidden rounded-lg border border-border bg-panel lg:min-h-0 lg:max-h-[calc(100vh-8rem)]">
      <header className="shrink-0 border-b border-border px-4 py-3">
        <div className="flex items-start gap-2">
          <div className="min-w-0 flex-1">
            <h2 className="font-semibold [overflow-wrap:anywhere]">{title}</h2>
            {sub && <div className="mt-1 text-sm text-muted-foreground">{sub}</div>}
          </div>
          <Button asChild variant="ghost" size="sm" className="shrink-0">
            <Link to={withClusters(fullPage, selected)}>
              <Maximize2 aria-hidden />
              Full page
            </Link>
          </Button>
        </div>
      </header>
      <div className="min-h-0 flex-1 space-y-4 overflow-y-auto p-4">{children}</div>
    </aside>
  );
}

function AlertCase({ id }: { id: string }) {
  const now = useNow();
  const enabled = useFeature('alerts');
  const evidenceOn = useFeature('alertEvidence');
  const { data: alert, error } = useQuery({ ...alertQuery(id), enabled });
  const { data: evidence, error: evidenceError } = useQuery({ ...alertEvidenceQuery(alert!), enabled: evidenceOn && !!alert });
  if (!alert) {
    return error ? <State kind="partial" title="The alert can't be loaded">{errorMessage(error)}</State> : <Loading what="the alert" rows={4} />;
  }
  return (
    <CaseShell
      title={alert.title}
      sub={
        <div className="flex flex-wrap items-center gap-2">
          <Pill tone={stateView(alert, now).tone}>{stateView(alert, now).text}</Pill>
          <Pill tone={severityView(alert.severity).tone}>{severityView(alert.severity).label}</Pill>
        </div>
      }
      fullPage={`/alerts/${encodeURIComponent(id)}`}
    >
      {alert.description && <p className="whitespace-pre-line [overflow-wrap:anywhere]">{alert.description}</p>}
      {evidenceOn && evidence && <CausePanel cause={evidence.cause} />}
      <FixPanel alert={alert} className="[&_section]:border-0 [&_section]:shadow-none" />
      {alert.workload && evidenceOn && evidence && <WhatHappened alert={alert} evidence={evidence} now={now} />}
      {evidenceOn && evidenceError && !isUnavailable(evidenceError) && (
        <p className="text-sm text-warn">What happened around the alert could not be read: {errorMessage(evidenceError)}</p>
      )}
    </CaseShell>
  );
}

function ChangeCase({ id }: { id: string }) {
  const client = useQueryClient();
  const { data: latest, error, refetch, isFetchedAfterMount } = useQuery(changeQuery(id));
  const [shown, setShown] = useState(latest);
  const [version, setVersion] = useState(0);
  const [compared, setCompared] = useState(false);
  const [askedAgain, setAskedAgain] = useState(false);
  const other = !!latest && isOther(shown, latest);
  if (latest && latest !== shown && !other) {
    setShown(latest);
    if (latest.approval?.state !== 'pending') setAskedAgain(false);
    else if (shown?.approval?.state === 'approved' && shown.id === latest.id) setAskedAgain(true);
  }
  if (isFetchedAfterMount && !error && !compared) setCompared(true);
  const change = shown ?? latest;
  usePlace(change ?? undefined);
  if (!change) {
    return error ? <State kind="partial" title="The change can't be loaded">{errorMessage(error)}</State> : <Loading what="the change" rows={5} />;
  }
  const [view] = changeHistory({ status: { changes: [changeRecord(change)] } } as unknown as Pick<Tailoring, 'status'>);
  const { hint } = changePhase(change.phase, !!change.applied?.inCluster);
  const pending = change.approval?.state === 'pending';
  return (
    <CaseShell title={`${view.title} for ${change.workload.name}`} sub={hint} fullPage={`/changes/${encodeURIComponent(id)}`}>
      {change.approval && pending ? (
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
            if (isMissing(error)) client.resetQueries({ queryKey: changeQuery(id).queryKey });
            setShown(isMissing(error) ? undefined : latest);
            setVersion((v) => v + 1);
          }}
          onStale={refetch}
        />
      ) : (
        <ChangeValues change={view} />
      )}
    </CaseShell>
  );
}

function WorkloadCase({ workloadRef }: { workloadRef: WorkloadRef }) {
  const { data, error, refetch, isPending } = useQuery(workloadQuery(workloadRef));
  if (isPending && !data) return <Loading what="the workload" rows={5} />;
  if (!data) {
    return (
      <State kind="partial" title="The workload can't be loaded" action={error && !isFinal(error) ? <Button onClick={() => refetch()}>Try again</Button> : undefined}>
        {error ? errorMessage(error) : 'It may have been removed.'}
      </State>
    );
  }
  return (
    <CaseShell title={data.name} sub={`${data.namespace} · ${data.kind}`} fullPage={workloadPath(workloadRef)}>
      <WorkloadFacts view={workloadView(data)} />
    </CaseShell>
  );
}

function LinkCase({ title, text, href }: { title: string; text: string; href: string }) {
  const [selected] = useSelectedClusters();
  return (
    <CaseShell title={title} sub={text} fullPage={href}>
      <Button asChild>
        <Link to={withClusters(href, selected)}>Open the page</Link>
      </Button>
    </CaseShell>
  );
}

export function HomeCasePanel({ caseRef }: { caseRef: HomeCaseRef | undefined }) {
  if (!caseRef) {
    return (
      <aside className="hidden rounded-lg border border-dashed border-border p-4 text-sm text-muted-foreground lg:block">
        Pick a row to see cause, evidence and what to do next.
      </aside>
    );
  }
  switch (caseRef.kind) {
    case 'alert':
      return <AlertCase id={caseRef.id} />;
    case 'change':
      return <ChangeCase id={caseRef.id} />;
    case 'workload':
      return <WorkloadCase workloadRef={caseRef.ref} />;
    case 'link':
      return <LinkCase title={caseRef.title} text={caseRef.text} href={caseRef.href} />;
  }
}