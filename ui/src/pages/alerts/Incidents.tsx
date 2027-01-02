import { useInfiniteQuery } from '@tanstack/react-query';
import { Link, useSearchParams } from 'react-router';
import { Filter } from '@/components/alerts/Filter';
import { ShowMore } from '@/components/alerts/ShowMore';
import { ApiProblem } from '@/components/ApiProblem';
import { ExternalLink } from '@/components/ExternalLink';
import { FeatureState, useFeature } from '@/components/FeatureState';
import { FilterBar } from '@/components/FilterBar';
import { Pill } from '@/components/ops';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table';
import { ago, alertPath, incidentView, PERIODS, serviceName, severityView, sinceDays } from '@/lib/alerts';
import { pluralCount } from '@/lib/format';
import { withClusters } from '@/lib/paths';
import { seesEverything } from '@/lib/rights';
import { useSelectedClusters, useServer } from '@/lib/server';
import { useNow } from '@/lib/useNow';
import type { Schemas } from '@/lib/v2/client';
import { incidentsQuery } from '@/lib/v2/queries';

const STATES = [
  { value: 'firing', label: 'Open' },
  { value: 'resolved', label: 'Resolved' },
  { value: 'unknown', label: 'Private, state unknown' },
] as const;

/** Some services have long random ids, which only fill the row. */
const shownId = (id?: string) => (id && id.length <= 20 ? id : undefined);

function IncidentRow({ incident, now }: { incident: Schemas['Incident']; now: number }) {
  const state = incidentView(incident);
  const [selected] = useSelectedClusters();
  return (
    <TableRow>
      <TableCell className="align-top">
        <ExternalLink href={incident.sourceURL} className="font-medium [overflow-wrap:anywhere]">
          {incident.title}
        </ExternalLink>
        <div className="mt-0.5 text-13 text-muted-foreground [overflow-wrap:anywhere]">
          {[serviceName(incident.receiver), shownId(incident.externalId), !incident.restricted && severityView(incident.severity).label].filter(Boolean).join(' · ')}
        </div>
        {incident.restricted && <p className="mt-0.5 text-13 text-muted-foreground">Private in {serviceName(incident.receiver)}, so Sartor knows no more than this.</p>}
        {incident.alertId && (
          <Link to={withClusters(alertPath(incident.alertId), selected)} className="mt-0.5 inline-block text-13 font-medium text-primary hover:underline">
            Alert in Sartor
          </Link>
        )}
      </TableCell>
      <TableCell className="align-top">
        <Pill tone={state.tone} className="whitespace-normal">{state.label}</Pill>
      </TableCell>
      <TableCell className="hidden align-top sm:table-cell">
        <time dateTime={incident.startedAt} title={new Date(incident.startedAt).toLocaleString()}>
          {ago(incident.startedAt, now)}
        </time>
        {incident.endedAt && <div className="text-13 text-muted-foreground">Ended {ago(incident.endedAt, now)}</div>}
        {incident.state === 'unknown' && <div className="text-13 text-muted-foreground">Last news {ago(incident.lastSeenAt, now)}</div>}
      </TableCell>
    </TableRow>
  );
}

function IncidentList() {
  const now = useNow();
  const [params, setParams] = useSearchParams();
  const state = STATES.find((s) => s.value === params.get('state'))?.value;
  const days = PERIODS.find((p) => p.value === params.get('days'))?.value ?? '';
  const { data, error, refetch, hasNextPage, fetchNextPage, isFetchingNextPage } = useInfiniteQuery(incidentsQuery({ state: state && [state], since: sinceDays(days, now) }));
  const set = (key: string, value: string) =>
    setParams((current) => {
      const next = new URLSearchParams(current);
      if (value) next.set(key, value);
      else next.delete(key);
      return next;
    });
  const incidents = data && [...new Map(data.pages.flatMap((p) => p.items).map((i) => [i.id, i])).values()];
  const total = data?.pages.at(-1)?.total ?? 0;
  return (
    <>
      <FilterBar result={data && pluralCount(total, 'incident')}>
        <Filter label="State" all="All states" value={state ?? ''} options={STATES} onChange={(v) => set('state', v)} />
        <Filter label="Time" value={days} options={PERIODS} onChange={(v) => set('days', v)} />
      </FilterBar>
      <Panel flush>
        {!incidents ? (
          error ? <ApiProblem error={error} what="the incidents" onRetry={refetch} /> : <Loading what="the incidents" />
        ) : incidents.length === 0 ? (
          state || days ? (
            <State kind="noMatch" title="No incident matches">Choose another state or a longer time.</State>
          ) : (
            <State kind="empty" title="No incidents yet">They come from services such as incident.io or PagerDuty, once one of them is connected.</State>
          )
        ) : (
          <Table aria-label="Incidents" className="table-fixed text-sm">
            <TableHeader>
              <TableRow>
                <TableHead>Incident</TableHead>
                <TableHead className="w-32 sm:w-48">State</TableHead>
                <TableHead className="hidden w-44 sm:table-cell">Began</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {incidents.map((i) => (
                <IncidentRow key={i.id} incident={i} now={now} />
              ))}
            </TableBody>
          </Table>
        )}
        {incidents && !!error && <State kind="away" title="These incidents may be out of date">The server didn&apos;t answer the last request.</State>}
        {incidents && hasNextPage && <ShowMore shown={incidents.length} total={total} loading={isFetchingNextPage} onClick={() => fetchNextPage()} />}
      </Panel>
    </>
  );
}

export default function Incidents() {
  const { info } = useServer();
  const enabled = useFeature('alerts');
  return (
    <Page title="Incidents" sentence="What people are working on in the tools for incidents. They aren't about one cluster.">
      {!enabled ? (
        <Panel flush><FeatureState feature="alerts" what="Incidents" /></Panel>
      ) : !seesEverything(info) ? (
        <Panel flush>
          <State kind="forbidden" title="Incidents are only for those who see all clusters">Your access is limited to some clusters or namespaces, and nobody can tell which of them an incident is about.</State>
        </Panel>
      ) : (
        <IncidentList />
      )}
    </Page>
  );
}
