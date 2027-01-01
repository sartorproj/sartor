import { useState } from 'react';
import { useInfiniteQuery, useQuery } from '@tanstack/react-query';
import { Link, useSearchParams } from 'react-router';
import { AlertTable } from '@/components/alerts/AlertTable';
import { Filter } from '@/components/alerts/Filter';
import { ShowMore } from '@/components/alerts/ShowMore';
import { ApiProblem } from '@/components/ApiProblem';
import { FeatureState, useFeature } from '@/components/FeatureState';
import { FilterBar } from '@/components/FilterBar';
import { TextField } from '@/components/FormField';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { PERIODS, SEVERITY_OPTIONS, sinceDays, STATES } from '@/lib/alerts';
import { pluralCount } from '@/lib/format';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters } from '@/lib/server';
import { useNow } from '@/lib/useNow';
import type { AlertFilters } from '@/lib/v2/api';
import { alertsQuery, integrationsQuery } from '@/lib/v2/queries';

const TITLES: Record<string, string> = { firing: 'Firing', resolved: 'Resolved', lost: 'No news' };

function Section({ title, filters, now, filtered, empty }: { title: string; filters: AlertFilters; now: number; filtered: boolean; empty: { title: string; text: string } }) {
  const { data, error, refetch, hasNextPage, fetchNextPage, isFetchingNextPage } = useInfiniteQuery(alertsQuery(filters));
  // An alert that opens while pages are read moves the others to the next page.
  const alerts = data && [...new Map(data.pages.flatMap((p) => p.items).map((a) => [a.id, a])).values()];
  const total = data?.pages.at(-1)?.total ?? 0;
  return (
    <Panel title={title} note={data && pluralCount(total, 'alert')} flush>
      {!alerts ? (
        error ? <ApiProblem error={error} what="the alerts" onRetry={refetch} /> : <Loading what="the alerts" />
      ) : alerts.length === 0 ? (
        filtered ? (
          <State kind="noMatch" title="No alert matches">Choose another severity, namespace, cluster or time.</State>
        ) : (
          <State kind="empty" title={empty.title}>{empty.text}</State>
        )
      ) : (
        <AlertTable alerts={alerts} now={now} label={title} />
      )}
      {alerts && !!error && (
        <State kind="away" title="These alerts may be out of date" action={<Button variant="outline" onClick={() => refetch()}>Try again</Button>}>
          The server didn&apos;t answer the last request.
        </State>
      )}
      {alerts && hasNextPage && <ShowMore shown={alerts.length} total={total} loading={isFetchingNextPage} onClick={() => fetchNextPage()} />}
    </Panel>
  );
}

/** Whether no service sends alerts, so that an empty list says nothing. Undefined until it is known. */
function useSilent() {
  const enabled = useFeature('integrations');
  const { data, error } = useQuery({ ...integrationsQuery(), enabled });
  if (!enabled || (!data && error)) return false;
  return data?.items.filter((i) => i.kinds.includes('alerts')).every((i) => i.state === 'notConfigured');
}

function AlertList() {
  const now = useNow();
  const [selected] = useSelectedClusters();
  const [params, setParams] = useSearchParams();
  const known = (key: string, options: readonly { value: string }[]) => options.find((o) => o.value === params.get(key))?.value ?? '';
  const state = known('state', STATES);
  const severity = known('severity', SEVERITY_OPTIONS);
  const days = known('days', PERIODS);
  const namespace = params.get('namespace') ?? '';
  const [typed, setTyped] = useState(namespace);
  const silent = useSilent();

  const set = (changes: Record<string, string>) =>
    setParams((current) => {
      const next = new URLSearchParams(current);
      for (const [key, value] of Object.entries(changes)) {
        if (value) next.set(key, value);
        else next.delete(key);
      }
      return next;
    });
  const clear = () => {
    setTyped('');
    set({ state: '', severity: '', days: '', namespace: '' });
  };

  const common = { clusters: selected, severity: severity ? [severity as 'critical'] : undefined, namespace: namespace || undefined };
  const filtered = !!severity || !!namespace || selected.length > 0;
  const past = { ...common, since: sinceDays(days, now) };
  return (
    <>
      <FilterBar
        onClear={state || severity || days || namespace ? clear : undefined}
        moreActive={namespace ? 1 : 0}
        more={
          <form
            onSubmit={(e) => {
              e.preventDefault();
              set({ namespace: typed.trim() });
            }}
            className="grid gap-3"
          >
            <TextField label="Namespace" value={typed} onChange={setTyped} placeholder="shop" />
            <Button type="submit" variant="outline">Apply</Button>
          </form>
        }
      >
        <Filter label="State" all="All states" value={state} options={STATES} onChange={(v) => set({ state: v })} />
        <Filter label="Severity" all="All severities" value={severity} options={SEVERITY_OPTIONS} onChange={(v) => set({ severity: v })} />
        <Filter label="Time" value={days} options={PERIODS} onChange={(v) => set({ days: v })} />
      </FilterBar>
      {silent && (
        <Panel flush>
          <State kind="off" title="No service sends alerts to Sartor yet" action={<Button asChild variant="outline"><Link to={withClusters('/integrations', selected)}>Open the integrations</Link></Button>}>
            Problems in your clusters can&apos;t show up here until one does.
          </State>
        </Panel>
      )}
      {(!state || state === 'firing') && (
        <Section
          title="Firing"
          filters={{ ...common, state: ['firing'], ...(state && { since: past.since }) }}
          now={now}
          filtered={filtered || (!!state && !!days)}
          empty={{ title: 'No alert is firing', text: silent ? 'Sartor receives none, so this says nothing about your workloads.' : 'None of the alerts that you may see is still going on.' }}
        />
      )}
      {state !== 'firing' && (
        <Section
          title={state ? TITLES[state] : 'Before'}
          filters={{ ...past, state: state ? [state as 'resolved'] : ['resolved', 'lost'] }}
          now={now}
          filtered={filtered || !!days || !!state}
          empty={{ title: 'No alerts before', text: 'Alerts stay here for 90 days after they ended.' }}
        />
      )}
      <p className="text-13 text-muted-foreground">Alerts are kept for 90 days after they ended.</p>
    </>
  );
}

export default function Alerts() {
  const enabled = useFeature('alerts');
  const [selected] = useSelectedClusters();
  const { data } = useInfiniteQuery({ ...alertsQuery({ clusters: selected, state: ['firing'] }), enabled });
  const firing = data?.pages.at(-1)?.total;
  const silent = useSilent();
  return (
    <Page title="Alerts" sentence={firing === undefined ? undefined : firing === 0 ? (silent === false ? 'None is firing.' : undefined) : `${pluralCount(firing, 'alert')} ${firing === 1 ? 'is' : 'are'} firing.`} clusters="switch">
      {enabled ? <AlertList /> : <Panel flush><FeatureState feature="alerts" what="Alerts" /></Panel>}
    </Page>
  );
}
