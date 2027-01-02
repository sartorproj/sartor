import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { RefreshCw } from 'lucide-react';
import { Link, useParams } from 'react-router';
import { ShowMore } from '@/components/alerts/ShowMore';
import { ApiProblem } from '@/components/ApiProblem';
import { errorMessage } from '@/components/detail/usageQueries';
import { FeatureState, useFeature } from '@/components/FeatureState';
import { SetupGuide } from '@/components/integrations/SetupGuide';
import { Pill } from '@/components/ops';
import { Page, Panel } from '@/components/Page';
import { StageRow } from '@/components/recorded/ChangeRows';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { ago } from '@/lib/alerts';
import { sentence } from '@/lib/format';
import { contactText, integrationState, kindText, type Integration } from '@/lib/integrations';
import { withClusters } from '@/lib/paths';
import { managesAlerts } from '@/lib/rights';
import { useSelectedClusters, useServer } from '@/lib/server';
import { useNow } from '@/lib/useNow';
import { apiV2 } from '@/lib/v2/api';
import { isMissing, isUnavailable, type Schemas } from '@/lib/v2/client';
import { integrationQuery, promotionStagesQuery } from '@/lib/v2/queries';

function Clusters({ clusters, now }: { clusters: Schemas['IntegrationCluster'][]; now: number }) {
  return (
    <Panel title="In your clusters" flush>
      <ul>
        {clusters.map((c) => {
          const state = integrationState(c.state);
          return (
            <li key={c.cluster} className="flex flex-wrap items-start justify-between gap-x-4 gap-y-1 border-t border-border px-4 py-2.5">
              <div className="min-w-0 [overflow-wrap:anywhere]">
                <p className="font-medium">{c.cluster}</p>
                <p className="text-13 text-muted-foreground">{[c.message && sentence(c.message), c.lastContactAt && `Last contact ${ago(c.lastContactAt, now)}`].filter(Boolean).join('. ')}</p>
              </div>
              <Pill tone={state.tone}>{state.label}</Pill>
            </li>
          );
        })}
      </ul>
    </Panel>
  );
}

function Stages() {
  const { data, error, refetch, hasNextPage, fetchNextPage, isFetchingNextPage } = useInfiniteQuery(promotionStagesQuery());
  const stages = data?.pages.flatMap((p) => p.items);
  return (
    <Panel title="Stages" note="They bring new versions into your clusters" flush>
      {!stages ? (
        error ? <ApiProblem error={error} what="the stages" onRetry={refetch} /> : <Loading what="the stages" />
      ) : stages.length === 0 ? (
        <State kind="empty" title="No stages">The agents found none that you may see.</State>
      ) : (
        <ul>
          {stages.map((s) => (
            <StageRow key={[s.cluster, s.project, s.name].join('/')} stage={s} />
          ))}
        </ul>
      )}
      {stages && hasNextPage && <ShowMore shown={stages.length} loading={isFetchingNextPage} onClick={() => fetchNextPage()} />}
    </Panel>
  );
}

/** How many alerts wait or were given up, and what went wrong last. */
function Forwarding({ status: s, now }: { status: Schemas['ForwardingStatus']; now: number }) {
  const facts: Array<[label: string, value: string]> = [
    ['Last sent', s.lastSentAt ? ago(s.lastSentAt, now) : 'Never'],
    ['Waiting', String(s.waiting)],
    ['Given up in the last 24 hours', String(s.failed)],
  ];
  return (
    <Panel title="Forwarding" note="Alerts from Alertmanager, with what Sartor found out about them">
      <dl className="grid grid-cols-[minmax(0,1fr)] gap-3 sm:grid-cols-3">
        {facts.map(([label, value]) => (
          <div key={label}>
            <dt className="text-13 text-muted-foreground">{label}</dt>
            <dd className="font-medium">{value}</dd>
          </div>
        ))}
      </dl>
      {s.lastError && (
        <p className="mt-3 [overflow-wrap:anywhere]">
          <span className="text-13 text-muted-foreground">Last problem{s.lastErrorAt && `, ${ago(s.lastErrorAt, now)}`}</span>
          <span className="block">{sentence(s.lastError)}</span>
        </p>
      )}
      {s.pausedUntil && Date.parse(s.pausedUntil) > now && <p className="mt-3 text-muted-foreground">Sartor waits before it sends anything again.</p>}
    </Panel>
  );
}

function Problem({ integration: i }: { integration: Integration }) {
  const incomplete = i.state === 'connected' && i.message;
  if (i.state !== 'failed' && !incomplete) return null;
  return (
    <Panel flush>
      <State kind="partial" title={incomplete ? `${i.name} works, but not for everything` : `${i.name} doesn't work`}>{i.message ? sentence(i.message) : 'The last check failed.'}</State>
    </Panel>
  );
}

export default function IntegrationDetail() {
  const { integration: id = '' } = useParams();
  const now = useNow();
  const client = useQueryClient();
  const { info } = useServer();
  const [selected] = useSelectedClusters();
  const enabled = useFeature('integrations');
  const promotions = useFeature('promotions');
  const { data, error, refetch } = useQuery({ ...integrationQuery(id), enabled });
  const test = useMutation({
    mutationFn: () => apiV2.testIntegration(id),
    onSuccess: (checked) => {
      client.setQueryData(integrationQuery(id).queryKey, checked);
      return client.invalidateQueries({ queryKey: ['v2', 'integrations'] });
    },
  });
  const list = withClusters('/integrations', selected);
  const state = data && integrationState(data.state);
  const contact = data && data.state !== 'failed' ? contactText(data, now) : data?.checkedAt && `Checked ${ago(data.checkedAt, now)}`;
  const mayTest = !!data?.testable && data.state !== 'notConfigured' && managesAlerts(info);
  return (
    <Page
      title={data?.name ?? 'Integration'}
      crumbs={[{ label: 'Integrations', to: list }]}
      sentence={
        data && state && (
          <span className="flex flex-wrap items-center gap-x-3 gap-y-1.5">
            <Pill tone={state.tone}>{state.label}</Pill>
            <span>{[kindText(data.kinds), contact].filter(Boolean).join('. ')}</span>
          </span>
        )
      }
      actions={
        mayTest && (
          <Button variant="outline" disabled={test.isPending} onClick={() => test.mutate()}>
            <RefreshCw aria-hidden className={test.isPending ? 'animate-spin motion-reduce:animate-none' : undefined} />
            {test.isPending ? 'Testing…' : 'Test the connection'}
          </Button>
        )
      }
    >
      <p role="status" className="empty:hidden [overflow-wrap:anywhere]">
        {test.isSuccess && data && (data.state === 'connected' ? 'The test worked. Nobody got a message.' : data.state === 'failed' ? 'The test failed.' : 'The test told nothing new.')}
      </p>
      {test.isError && (
        <p role="alert" className="text-bad [overflow-wrap:anywhere]">
          {isUnavailable(test.error) ? 'This server can’t test connections yet.' : `Not tested: ${errorMessage(test.error)}`}
        </p>
      )}
      {!data ? (
        <Panel flush>
          {!enabled ? (
            <FeatureState feature="integrations" what="Integrations" />
          ) : isMissing(error) ? (
            <State kind="empty" title={`This server knows no integration “${id}”`} action={<Button asChild variant="outline"><Link to={list}>All integrations</Link></Button>} />
          ) : error ? (
            <ApiProblem error={error} what="the integration" onRetry={refetch} />
          ) : (
            <Loading what="the integration" />
          )}
        </Panel>
      ) : (
        <>
          {!!error && <Panel flush><State kind="away" title="This state may be out of date">The server didn&apos;t answer the last request.</State></Panel>}
          <Problem integration={data} />
          {data.forwarding && <Forwarding status={data.forwarding} now={now} />}
          {!!data.clusters?.length && <Clusters clusters={data.clusters} now={now} />}
          {data.kinds.includes('promotions') && promotions && <Stages />}
          <SetupGuide integration={data} />
        </>
      )}
    </Page>
  );
}
