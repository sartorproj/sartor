import { useState } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Plus } from 'lucide-react';
import { Link } from 'react-router';
import { ApiProblem } from '@/components/ApiProblem';
import { errorMessage } from '@/components/detail/usageQueries';
import { FeatureState, useFeature } from '@/components/FeatureState';
import { TestResult } from '@/components/integrations/TestResult';
import { Pill } from '@/components/ops';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogFooter, DialogTitle, DialogTrigger } from '@/components/ui/dialog';
import { destinationsText, destinationText, matchText, type AlertRoute } from '@/lib/alertRoutes';
import { pluralCount } from '@/lib/format';
import { managesAlerts, seesEverything } from '@/lib/rights';
import { useServer } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import { isOutdated } from '@/lib/v2/client';
import { alertRoutesQuery } from '@/lib/v2/queries';

function DeleteRoute({ route }: { route: AlertRoute }) {
  const client = useQueryClient();
  const [open, setOpen] = useState(false);
  const { mutate, error, isPending, reset } = useMutation({
    mutationFn: () => apiV2.deleteAlertRoute(route.name, route),
    onSuccess: () => setOpen(false),
    onSettled: () => client.invalidateQueries({ queryKey: ['v2', 'alert-routes'] }),
  });
  return (
    <Dialog open={open} onOpenChange={(next) => { setOpen(next); if (next) reset(); }}>
      <DialogTrigger asChild><Button variant="outline" size="sm" aria-label={`Delete ${route.name}`}>Delete</Button></DialogTrigger>
      <DialogContent>
        <DialogTitle>Delete the route {route.name}?</DialogTitle>
        <DialogDescription>{matchText(route.match)} then go where the routes after it say, or to the default channels of the integrations.</DialogDescription>
        {!!error && <p role="alert" className="text-bad [overflow-wrap:anywhere]">{isOutdated(error) ? 'Somebody changed it since this page was loaded, so it was not deleted. Look at it again.' : `Not deleted: ${errorMessage(error)}`}</p>}
        <DialogFooter>
          <DialogClose asChild><Button variant="outline">Cancel</Button></DialogClose>
          <Button variant="destructive" disabled={isPending} onClick={() => mutate()}>{isPending ? 'Deleting…' : 'Delete'}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function TestRoute({ route }: { route: AlertRoute }) {
  const [open, setOpen] = useState(false);
  const { mutate, data, error, isPending, reset } = useMutation({ mutationFn: () => apiV2.testAlertRoute(route.name) });
  return (
    <Dialog open={open} onOpenChange={(next) => { setOpen(next); if (next) reset(); }}>
      <DialogTrigger asChild><Button variant="outline" size="sm" aria-label={`Test ${route.name}`}>Test</Button></DialogTrigger>
      <DialogContent>
        <DialogTitle>{data ? 'Test messages' : `Send a test message with ${route.name}?`}</DialogTitle>
        <DialogDescription>{data ? 'What became of each message.' : `It really goes to: ${destinationsText(route.destinations)}. It says that it is a test.`}</DialogDescription>
        <div role="status">{data && <TestResult messages={data.items} />}</div>
        {!!error && <p role="alert" className="text-bad [overflow-wrap:anywhere]">Not sent: {errorMessage(error)}</p>}
        <DialogFooter>
          <DialogClose asChild><Button variant="outline">{data ? 'Close' : 'Cancel'}</Button></DialogClose>
          {!data && <Button disabled={isPending} onClick={() => mutate()}>{isPending ? 'Sending…' : 'Send it'}</Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function RouteRow({ route: r, manages }: { route: AlertRoute; manages: boolean }) {
  return (
    <li className="grid grid-cols-[minmax(0,1fr)] gap-x-4 gap-y-2 border-t border-border px-4 py-3 md:grid-cols-[4rem_minmax(0,1fr)_auto]">
      <span className="text-13 tabular-nums text-muted-foreground"><span className="md:sr-only">Position </span>{r.position}</span>
      <div className="min-w-0 [overflow-wrap:anywhere]">
        <p className="flex flex-wrap items-center gap-2 font-medium">
          {r.name} {!r.enabled && <Pill>Off</Pill>}
        </p>
        <p>{matchText(r.match)}</p>
        <p className="text-13 text-muted-foreground">
          Goes to: {destinationsText(r.destinations)}
          {r.fallback && `. If that fails: ${destinationText(r.fallback)}`}
          {r.continue && '. Later routes count too'}
        </p>
        {r.description && <p className="mt-1 text-13 text-muted-foreground">{r.description}</p>}
      </div>
      {manages && (
        <div className="flex flex-wrap items-start gap-2">
          {r.destinations.length > 0 && <TestRoute route={r} />}
          <Button asChild variant="outline" size="sm"><Link to={`/integrations/routes/${encodeURIComponent(r.name)}`} aria-label={`Edit ${r.name}`}>Edit</Link></Button>
          <DeleteRoute route={r} />
        </div>
      )}
    </li>
  );
}

export default function AlertRoutes() {
  const { info } = useServer();
  const feature = useFeature('alertRoutes');
  const sees = seesEverything(info);
  const manages = managesAlerts(info);
  const { data, error, refetch } = useQuery({ ...alertRoutesQuery(), enabled: feature && sees });
  const routes = data && [...data.items].sort((a, b) => a.position - b.position);
  const on = routes?.filter((r) => r.enabled).length;
  return (
    <Page
      title="Alert routes"
      sentence={on !== undefined && (on === 0 ? 'No route is on, so messages only go to the default channels of the integrations.' : `${pluralCount(on, 'route')} ${on === 1 ? 'is' : 'are'} on. The first one that matches decides where a message goes.`)}
      actions={feature && manages && <Button asChild><Link to="/new-alert-route"><Plus aria-hidden />Add a route</Link></Button>}
    >
      <Panel flush>
        {!feature ? (
          <FeatureState feature="alertRoutes" what="Alert routes" />
        ) : !sees ? (
          <State kind="forbidden" title="Alert routes are only for those who see all clusters">They are for the alerts of all clusters. Your access is limited to some.</State>
        ) : !routes ? (
          error ? <ApiProblem error={error} what="the alert routes" onRetry={refetch} /> : <Loading what="the alert routes" />
        ) : routes.length === 0 ? (
          <State kind="empty" title="No routes yet">A route says which alerts go to which channel. Without one, they go to the default channel of each integration that has one in its settings.</State>
        ) : (
          <>
            <ol className="[&>li:first-child]:border-t-0">
              {routes.map((r) => (
                <RouteRow key={r.name} route={r} manages={manages} />
              ))}
            </ol>
            <p className="border-t border-border px-4 py-3 text-muted-foreground">All other alerts go to the default channel of each integration that has one in its settings.</p>
          </>
        )}
        {routes && !!error && <State kind="away" title="These routes may be out of date" className="border-t border-border">The server didn&apos;t answer the last request.</State>}
      </Panel>
      {routes && !manages && <p className="text-13 text-muted-foreground">Changing routes needs a key with the role admin for all clusters.</p>}
    </Page>
  );
}
