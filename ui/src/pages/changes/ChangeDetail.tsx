import { useState } from 'react';
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { ExternalLink } from 'lucide-react';
import { Link, useParams } from 'react-router';
import { AppliedPanel } from '@/components/changes/AppliedPanel';
import { ApprovalPanel } from '@/components/changes/ApprovalPanel';
import { PhasePill } from '@/components/changes/PhasePill';
import { usePlace } from '@/components/changes/usePlace';
import { ChangeValues } from '@/components/detail/ChangeHistoryCard';
import { errorMessage } from '@/components/detail/usageQueries';
import { Pill } from '@/components/ops';
import { Facts, Page, Panel, type Fact } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import type { Tailoring } from '@/lib/api';
import { isInCluster, isPartlyUndone, stageOf } from '@/lib/applying';
import { isOther, isPullRequest, requestedByText } from '@/lib/approval';
import { when } from '@/lib/format';
import { differences } from '@/lib/approvalContent';
import { changeHistory, triggerPhaseHint } from '@/lib/changeHistory';
import { actorText, changePhase, waitText } from '@/lib/changePhase';
import { changeRequestLabel } from '@/lib/fleet';
import { withClusters, workloadPath } from '@/lib/paths';
import { useSelectedClusters, useServer } from '@/lib/server';
import { changeRecord } from '@/lib/v2/adapters';
import { isFinal, isMissing, isUnavailable, type Schemas } from '@/lib/v2/client';
import { changeQuery } from '@/lib/v2/queries';

/** Somebody else does this at the Git provider, so its time is when Sartor noticed it. */
const NOTICED: ReadonlySet<string> = new Set(['closed', 'ignored']);

function Events({ change: { events, phase, applyWith }, hint }: { change: Schemas['ChangeDetail']; /** Of its phase now. */ hint?: string }) {
  const inCluster = isInCluster({ applyWith });
  if (events.length === 0) return <p className="text-muted-foreground">Nothing was recorded for this change.</p>;
  return (
    <ol className="ml-1.5 border-l border-border">
      {events.map((e, i) => {
        const again = e.phase === 'opened' && events.slice(0, i).some((before) => NOTICED.has(before.phase));
        const message = e.message ?? (again ? 'The pull request was opened again' : i === events.length - 1 && e.phase === phase ? hint : undefined);
        return (
          <li key={`${e.time}-${i}`} className="relative pb-4 pl-5 last:pb-0">
            <span aria-hidden className="absolute -left-[5px] top-1.5 h-2.5 w-2.5 rounded-full border border-border bg-muted-foreground" />
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-13">
              <PhasePill phase={e.phase} inCluster={inCluster} />
              <time dateTime={e.time} title={new Date(e.time).toLocaleString()} className="text-muted-foreground">
                {when(e.time)}
              </time>
              <span className="min-w-0 text-muted-foreground [overflow-wrap:anywhere]">{again || NOTICED.has(e.phase) ? 'noticed by' : 'by'} {actorText(e.actor)}</span>
            </div>
            {message && <p className="mt-1 text-muted-foreground [overflow-wrap:anywhere]">{message}</p>}
          </li>
        );
      })}
    </ol>
  );
}

/** A server without this endpoint answers like for a change that isn't there, except for the text. */
const tooOld = (error: unknown) => isUnavailable(error) || (isMissing(error) && errorMessage(error) === 'There is nothing at this path');

export default function ChangeDetail() {
  const { change: id = '' } = useParams();
  return <ChangePage key={id} id={id} />;
}

function ChangePage({ id }: { id: string }) {
  const client = useQueryClient();
  const { showClusters, info } = useServer();
  const [selected] = useSelectedClusters();
  const { data: latest, error, refetch, isFetchedAfterMount } = useQuery(changeQuery(id));
  // While somebody can be about to approve it, nothing on the page changes by itself.
  const [shown, setShown] = useState(latest);
  const [version, setVersion] = useState(0);
  const [compared, setCompared] = useState(false);
  const other = !!latest && isOther(shown, latest);
  const [askedAgain, setAskedAgain] = useState(false);
  if (latest && latest !== shown && !other) {
    setShown(latest);
    if (latest.approval?.state !== 'pending') setAskedAgain(false);
    else if (shown?.approval?.state === 'approved' && shown.id === latest.id) setAskedAgain(true);
  }
  if (isFetchedAfterMount && !error && !compared) setCompared(true);
  const change = shown;
  const { place } = usePlace(change);
  const all = withClusters('/changes', selected);
  const crumbs = [{ label: 'Changes', to: all }];
  if (!change) {
    return (
      <Page title="Change" crumbs={crumbs}>
        <Panel flush>
          {!error ? (
            <Loading what="the change" />
          ) : tooOld(error) ? (
            <State
              kind="outdated"
              title="This server can't show a single change"
              action={
                <Button asChild variant="outline">
                  <Link to={all}>All changes</Link>
                </Button>
              }
            >
              It needs a newer version of Sartor. The list and the page of each workload show its changes.
            </State>
          ) : isMissing(error) ? (
            <State
              kind="noMatch"
              title="There is no such change"
              action={
                <Button asChild variant="outline">
                  <Link to={all}>All changes</Link>
                </Button>
              }
            >
              It may have been removed, or you may not see it. If it updated a pull request that was already open, look for that one in the list.
            </State>
          ) : (
            <State kind="away" title="The change can't be loaded" action={!isFinal(error) && <Button onClick={() => refetch()}>Try again</Button>}>
              {errorMessage(error)}
            </State>
          )}
        </Panel>
      </Page>
    );
  }
  const [view] = changeHistory({ status: { changes: [changeRecord(change)] } } as unknown as Pick<Tailoring, 'status'>);
  const w = change.workload;
  const name = `${w.name}${w.component ? `/${w.component}` : ''}`;
  const request = change.number === undefined ? undefined : changeRequestLabel({ provider: change.provider ?? '', number: change.number });
  const inCluster = isInCluster(change);
  // The phase is the same while it is being undone, after that, and when Sartor undid only a part of it.
  const partly = isPartlyUndone(place?.entry);
  const undoing = change.phase === 'undone' && (partly || change.applied?.phase === 'Undoing') ? stageOf(change.applied?.phase, partly) : undefined;
  const triggerOnly = view.containers.length === 0 && !!view.trigger;
  const { label: phaseLabel, hint: valuesHint } = changePhase(change.phase, inCluster);
  const phaseHint = triggerOnly ? (triggerPhaseHint(view.trigger!, change.phase) ?? valuesHint) : valuesHint;
  const { label, hint } = undoing ? { label: undoing.label, hint: undefined } : { label: phaseLabel, hint: phaseHint };
  const requestedBy = requestedByText(change);
  const facts: Fact[] = [
    { label: 'State', value: undoing ? <Pill tone={undoing.tone}>{undoing.label}</Pill> : <PhasePill phase={change.phase} inCluster={inCluster} /> },
    {
      label: w.kind,
      value: (
        <Link to={withClusters(workloadPath(w), selected)} className="text-primary hover:underline">
          {w.namespace}/{name}
        </Link>
      ),
    },
    ...(showClusters ? [{ label: 'Cluster', value: w.cluster }] : []),
    // For a way that this UI doesn't know, the approval says which.
    ...(inCluster ? [{ label: 'Applied by', value: change.applied?.automatic ? 'The agent, without an approval' : 'The agent, without Git' }] : !view.url && change.approval && !isPullRequest(change.approval) ? [] : [{
      label: 'Pull request',
      value: view.url ? (
        <a href={view.url} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 text-primary hover:underline">
          {view.title} <ExternalLink aria-hidden className="size-3.5" />
          <span className="sr-only"> (opens in a new tab)</span>
        </a>
      ) : request ? (
        view.title
      ) : change.phase === 'withdrawn' || change.phase === 'rejected' ? (
        'None'
      ) : (
        'None yet'
      ),
    }]),
    { label: 'Created', value: when(change.createdAt) },
    ...(requestedBy ? [{ label: 'Requested by', value: requestedBy }] : []),
  ];
  return (
    <Page title={`${request ?? 'Change'} for ${name}`} sentence={`${hint ?? label}.`} crumbs={crumbs}>
      <Panel>
        <Facts facts={facts} />
      </Panel>
      {change.waitingFor && !(change.waitingFor.code === 'approval' && change.approval) && (
        <Panel flush>
          <State kind="partial" title="Sartor waits with this change">
            {waitText(change.waitingFor)}
            {change.waitingFor.until && ` Sartor goes on within a few minutes after ${when(change.waitingFor.until)}.`}
          </State>
        </Panel>
      )}
      {inCluster && <AppliedPanel change={change} />}
      {change.approval && (
        <ApprovalPanel
          // Another request starts without the comment and the problems of the one before.
          key={`${change.approval.digest} ${version}`}
          change={change}
          approval={change.approval}
          total={view.total}
          outdated={other || isMissing(error)}
          differences={other && !isMissing(error) ? differences(change, latest) : undefined}
          checking={!compared}
          uncheckedBecause={!compared && error && !isMissing(error) ? errorMessage(error) : undefined}
          askedAgain={askedAgain}
          onNewest={() => {
            // What is kept of a change that is gone must not be shown again while the server is asked.
            if (isMissing(error)) client.resetQueries({ queryKey: changeQuery(id).queryKey });
            setShown(isMissing(error) ? undefined : latest);
            setVersion((v) => v + 1);
          }}
          onStale={refetch}
        />
      )}
      {/* The approval has the exact values. These are rounded, and only one of the two is approved. */}
      {change.approval?.state !== 'pending' && (
        <Panel title={triggerOnly ? 'Forecast trigger' : 'Requests and limits'} note={view.total}>
          <ChangeValues change={view} />
        </Panel>
      )}
      <Panel title="What happened" note={info?.database === 'none' ? 'Without a database only the times of the change are known.' : 'The oldest first'}>
        <Events change={change} hint={phaseHint} />
        {change.events.at(-1)?.phase !== change.phase && <p className="mt-3 text-muted-foreground">{[label, hint].filter(Boolean).join(': ')}</p>}
      </Panel>
    </Page>
  );
}
