import type { ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link, useParams } from 'react-router';
import { ApiProblem } from '@/components/ApiProblem';
import { FeatureState, useFeature } from '@/components/FeatureState';
import { RouteForm } from '@/components/integrations/RouteForm';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { managesAlerts } from '@/lib/rights';
import { useServer } from '@/lib/server';
import { isMissing } from '@/lib/v2/client';
import { alertRouteQuery, alertRoutesQuery, integrationsQuery } from '@/lib/v2/queries';

const CRUMBS = [{ label: 'Alert routes', to: '/integrations/routes' }];

/** The form, or why it isn't there. */
function Frame({ title, error, children }: { title: string; error?: unknown; children?: ReactNode }) {
  const { info } = useServer();
  const feature = useFeature('alertRoutes');
  const back = <Button asChild variant="outline"><Link to="/integrations/routes">All routes</Link></Button>;
  const instead = !feature ? (
    <FeatureState feature="alertRoutes" what="Alert routes" />
  ) : !managesAlerts(info) ? (
    <State kind="forbidden" title="You may not change alert routes" action={back}>It needs a key with the role admin for all clusters.</State>
  ) : isMissing(error) ? (
    <State kind="empty" title="There is no such route" action={back}>Somebody may have deleted it.</State>
  ) : error ? (
    <ApiProblem error={error} what="the route" />
  ) : !children ? (
    <Loading what="the route" />
  ) : undefined;
  return <Page title={title} crumbs={CRUMBS}>{instead ? <Panel flush>{instead}</Panel> : children}</Page>;
}

function useLists() {
  const { info } = useServer();
  const enabled = useFeature('alertRoutes') && managesAlerts(info);
  const integrations = useFeature('integrations');
  const routes = useQuery({ ...alertRoutesQuery(), enabled });
  const services = useQuery({ ...integrationsQuery(), enabled: enabled && integrations });
  return { enabled, error: routes.error ?? services.error, routes: routes.data?.items, services: integrations ? services.data?.items : [] };
}

export function NewAlertRoute() {
  const { routes, services, error } = useLists();
  return <Frame title="New alert route" error={routes && services ? undefined : error}>{routes && services && <RouteForm routes={routes} services={services} />}</Frame>;
}

export function EditAlertRoute() {
  const { route: name = '' } = useParams();
  const { enabled, routes, services, error } = useLists();
  // The form starts from what is there now, and after that nothing takes it away.
  const route = useQuery({ ...alertRouteQuery(name), enabled, staleTime: 0, refetchOnWindowFocus: false, refetchOnReconnect: false });
  const ready = route.data && route.isFetchedAfterMount && routes && services;
  return <Frame title={name} error={ready ? undefined : (route.error ?? error)}>{ready && <RouteForm key={route.data.name} route={route.data} routes={routes} services={services} />}</Frame>;
}
