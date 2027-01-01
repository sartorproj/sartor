import { useQuery } from '@tanstack/react-query';
import { Link, useParams } from 'react-router';
import { CausePanel, ChangedBefore, EvidenceParts, WhatHappened } from '@/components/alerts/EvidencePanels';
import { FixPanel } from '@/components/alerts/FixPanel';
import { LogsPanel } from '@/components/alerts/LogsPanel';
import { MessagesPanel } from '@/components/alerts/MessagesPanel';
import { SignalsPanel } from '@/components/alerts/SignalsPanel';
import { ApiProblem } from '@/components/ApiProblem';
import { ExternalLink } from '@/components/ExternalLink';
import { FeatureState, useFeature } from '@/components/FeatureState';
import { Pill } from '@/components/ops';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { serviceName, severityView, stateView } from '@/lib/alerts';
import { pluralCount } from '@/lib/format';
import { withClusters, workloadPath } from '@/lib/paths';
import { seesAllNamespaces } from '@/lib/rights';
import { useSelectedClusters, useServer } from '@/lib/server';
import { useNow } from '@/lib/useNow';
import { isMissing, isUnavailable, type Schemas } from '@/lib/v2/client';
import { alertEvidenceQuery, alertQuery } from '@/lib/v2/queries';

function Sentence({ alert, now }: { alert: Schemas['AlertDetail']; now: number }) {
  const { showClusters } = useServer();
  const [selected] = useSelectedClusters();
  const state = stateView(alert, now);
  const severity = severityView(alert.severity);
  const { workload: w, cluster } = alert;
  return (
    <div className="flex flex-wrap items-center gap-x-3 gap-y-1.5">
      <Pill tone={state.tone}>{state.text}</Pill>
      <Pill tone={severity.tone}>{severity.label}</Pill>
      {w ? (
        <span className="[overflow-wrap:anywhere]">
          <Link to={withClusters(workloadPath(w), selected)} className="font-medium text-primary hover:underline">{w.name}</Link>, {w.namespace}
          {showClusters && ` in ${w.cluster}`}
        </span>
      ) : (
        <span>No workload found{cluster && `, in ${cluster}`}</span>
      )}
      {alert.generation > 1 && <span>Fired {pluralCount(alert.generation, 'time')}</span>}
    </div>
  );
}

function Content({ alert, now, stale }: { alert: Schemas['AlertDetail']; now: number; stale: boolean }) {
  const { info } = useServer();
  const enabled = useFeature('alertEvidence');
  const { data: evidence, error } = useQuery({ ...alertEvidenceQuery(alert), enabled });
  const collected = enabled && !isUnavailable(error);
  const failed = collected && !!error && !evidence;
  return (
    <>
      {stale && <Panel flush><State kind="away" title="This may be out of date">The server didn&apos;t answer the last request.</State></Panel>}
      {alert.description && <p className="max-w-[75ch] whitespace-pre-line [overflow-wrap:anywhere]">{alert.description}</p>}
      <div className="grid grid-cols-[minmax(0,1fr)] items-start gap-4 xl:grid-cols-[minmax(0,1fr)_22rem] xl:grid-rows-[auto_1fr]">
        <FixPanel alert={alert} className="xl:col-start-2 xl:row-start-1" />
        <div className="grid grid-cols-[minmax(0,1fr)] gap-4 xl:col-start-1 xl:row-span-2 xl:row-start-1">
          {!alert.workload && (
            <Panel flush>
              <State kind="off" title="Sartor found no workload for this alert">
                {(alert.unmatched ?? 'Its labels name none that Sartor knows').replace(/\.$/, '')}. So there is no timeline, and nothing is said about changes or usage.
              </State>
            </Panel>
          )}
          {failed && <Panel title="What happened"><ApiProblem error={error} what="what happened around the alert" /></Panel>}
          {collected && !failed && alert.workload && (
            <>
              {!!error && !stale && <Panel flush><State kind="away" title="What happened may be out of date">The server didn&apos;t answer the last request for it.</State></Panel>}
              {evidence && <CausePanel cause={evidence.cause} />}
              <WhatHappened alert={alert} evidence={evidence} now={now} />
              <ChangedBefore alert={alert} evidence={evidence} limited={!!info && !seesAllNamespaces(info, alert.workload.cluster)} />
            </>
          )}
          {alert.workload && <LogsPanel alert={alert} evidence={evidence?.logs} now={now} />}
          <SignalsPanel alert={alert} now={now} />
        </div>
        <div className="grid grid-cols-[minmax(0,1fr)] gap-4 xl:col-start-2">
          <MessagesPanel alert={alert} now={now} />
          {collected && evidence && alert.workload && <EvidenceParts evidence={evidence} />}
        </div>
      </div>
    </>
  );
}

export default function AlertDetail() {
  const { alert: id = '' } = useParams();
  const now = useNow();
  const [selected] = useSelectedClusters();
  const enabled = useFeature('alerts');
  const { data: kept, error, refetch } = useQuery({ ...alertQuery(id), enabled });
  // It can move to a workload that this person may not see while the page is open.
  const data = isMissing(error) ? undefined : kept;
  const list = withClusters('/alerts', selected);
  return (
    <Page
      title={data?.title ?? 'Alert'}
      sentence={data && <Sentence alert={data} now={now} />}
      crumbs={[{ label: 'Alerts', to: list }]}
      actions={data?.sourceURL && <ExternalLink href={data.sourceURL}>Open in {serviceName(data.receiver)}</ExternalLink>}
    >
      {data ? (
        <Content key={data.id} alert={data} now={now} stale={!!error} />
      ) : (
        <Panel flush>
          {!enabled ? (
            <FeatureState feature="alerts" what="Alerts" />
          ) : isMissing(error) ? (
            <State kind="empty" title="This alert isn't there" action={<Button asChild variant="outline"><Link to={list}>All alerts</Link></Button>}>
              Alerts are deleted 90 days after they ended. It can also be about something that you may not see.
            </State>
          ) : error ? (
            <ApiProblem error={error} what="the alert" onRetry={refetch} />
          ) : (
            <Loading what="the alert" />
          )}
        </Panel>
      )}
    </Page>
  );
}
