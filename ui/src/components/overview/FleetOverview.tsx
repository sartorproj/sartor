import { Link } from 'react-router';
import { BadRequestError } from '@/lib/api';
import { FLEET_WINDOW_OPTIONS, scopeLabel } from '@/lib/fleet';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters } from '@/lib/server';
import { listed } from '@/lib/words';
import { Segmented } from '../detail/primitives';
import { CoverageNote } from '../CoverageNote';
import { Scroller } from '../Scroller';
import { FleetHeadline } from './FleetHeadline';
import { FleetSection } from './FleetSection';
import { TrendSection } from './TrendSection';
import { useFleetOverview } from './useFleetOverview';

/** Total requests, limits and usage over time, and what was merged. The namespaces and clusters of the page apply, its other filters don't. */
export function FleetOverview() {
  const { view, scope, workloads, noTailorings, fleet, update } = useFleetOverview();
  const [selected] = useSelectedClusters();

  const report = fleet.data;
  const pricing = report?.savings?.pricing;
  const headline = report ? report.supported : !fleet.error;
  return (
    <section id="over-time" aria-labelledby="over-time-title" className="grid min-w-0 scroll-mt-4 gap-4 pt-4">
      <div className="flex flex-wrap items-end justify-between gap-x-6 gap-y-3">
        <div>
          <h2 id="over-time-title" className="text-base font-semibold">
            Over time
          </h2>
          <p className="text-muted-foreground">
            {view.namespaces.length > 0 ? `Only ${listed(view.namespaces)}. ` : ''}The filters for clusters and namespaces apply here, the others don&apos;t.{' '}
            <Link to={withClusters('/changes', selected)} className="text-primary underline underline-offset-2">
              All changes
            </Link>
          </p>
        </div>
        <div role="group" aria-label="What the charts show" className="flex min-w-0 max-w-full flex-wrap items-center gap-2">
          <Scroller>
            <Segmented
              label="Scope"
              options={[
                { value: 'managed', label: scopeLabel('managed', workloads) },
                { value: 'all', label: scopeLabel('all') },
              ]}
              value={scope}
              onChange={(value) => update({ scope: value })}
            />
          </Scroller>
          <Segmented label="Window" options={FLEET_WINDOW_OPTIONS} value={view.window} onChange={(window) => update({ window })} />
        </div>
      </div>
      {headline && <FleetHeadline report={report} pricing={pricing} />}
      <CoverageNote coverage={report?.coverage} />
      <FleetSection report={report} error={fleet.error} onRetry={fleet.error instanceof BadRequestError ? undefined : () => fleet.refetch()} noTailorings={noTailorings} />
      {report?.supported && <TrendSection report={report} />}
    </section>
  );
}
