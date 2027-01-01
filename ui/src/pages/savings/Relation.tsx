import type { ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link } from 'react-router';
import { Panel } from '@/components/Page';
import { Skeleton } from '@/components/ops';
import { EndpointUnavailableError } from '@/lib/api';
import { limitText, mayReadNodes, nodeBlockersMissing } from '@/lib/access';
import { totalsByCurrency } from '@/lib/consolidation';
import { pluralCount } from '@/lib/format';
import { withClusters } from '@/lib/paths';
import { formatMoney } from '@/lib/pricing';
import { useSelectedClusters, useServer } from '@/lib/server';
import { isProblem } from '@/lib/v2/client';
import { consolidationQuery, currentCostsQuery, savingsQuery, verifiedSavingsQuery } from '@/lib/v2/queries';
import { possibleSaving, verifiedSaving } from './amounts';

const link = 'text-primary underline underline-offset-2';

function Figure({ title, value, unit, loading, children }: { title: string; value?: string; unit?: string; loading: boolean; children: ReactNode }) {
  return (
    <div className="min-w-0 border-t border-border pt-3 first:border-t-0 first:pt-0 md:border-l md:border-t-0 md:pl-5 md:pt-0 md:first:border-l-0 md:first:pl-0">
      <h3 className="font-medium">{title}</h3>
      {loading ? (
        <Skeleton className="my-2 h-7 w-32" />
      ) : (
        value && (
          <p>
            <span className="text-2xl font-semibold tracking-tight tabular-nums">{value}</span> <span className="text-muted-foreground">{unit}</span>
          </p>
        )
      )}
      <p className="mt-1 text-muted-foreground">{children}</p>
    </div>
  );
}

/** What was saved, what more is possible and what everything costs. They overlap, so no two of them are added up. */
export function Relation() {
  const [selected] = useSelectedClusters();
  const { info } = useServer();
  // OpenCost knows nothing of the clusters of a key.
  const readsCosts = info !== undefined && limitText(info) === undefined;
  const possible = useQuery(savingsQuery(selected));
  const verified = useQuery(verifiedSavingsQuery(selected));
  const costs = useQuery({ ...currentCostsQuery(), enabled: readsCosts });
  const nodes = useQuery({ ...consolidationQuery(selected), enabled: info !== undefined && nodeBlockersMissing(info) === undefined && mayReadNodes(info) });

  const open = possible.data && possibleSaving(possible.data);
  const done = verified.data && verifiedSaving(verified.data);
  const priced = !possible.data || possible.data.totals.cost !== undefined;
  const count = verified.data?.changes.filter((c) => c.phase === 'Verified').length ?? 0;
  const checks = !(verified.error instanceof EndpointUnavailableError);
  const costsPath = withClusters('/savings/costs', selected);
  return (
    <Panel title="How the numbers belong together">
      <div className={readsCosts ? 'grid gap-4 md:grid-cols-3 md:gap-5' : 'grid gap-4 md:grid-cols-2 md:gap-5'}>
        <Figure title="Saved and verified" value={done?.value} unit={done?.but ?? done?.unit} loading={verified.isPending}>
          {done && count === 0 ? (
            'No merged change is verified yet. Sartor checks a workload for 3 days after the rollout, and only then counts it.'
          ) : done ? (
            <>
              {done.less ? 'Less' : 'More'} is requested since {pluralCount(count, 'merged change')} that {count === 1 ? 'was' : 'were'} checked for 3 days. <a href="#verified-savings" className={link}>See which</a>
            </>
          ) : verified.isPending ? (
            'Reading what the merged changes saved.'
          ) : checks ? (
            'It can’t be read right now.'
          ) : (
            'This server doesn’t check merged changes. A newer version does.'
          )}
        </Figure>
        <Figure title={open && !open.less ? 'Still needed' : 'Still possible'} value={open?.value} unit={open?.but ?? open?.unit} loading={possible.isPending}>
          {open ? (
            <>
              {open.none ? 'There is no open recommendation that changes a request.' : `${open.less ? 'Less' : 'More'} would be requested if every open recommendation was applied.`} Workloads that Sartor <Link to={withClusters('/workloads/not-followed', selected)} className={link}>doesn’t follow yet</Link> aren’t part of it.
            </>
          ) : possible.isPending ? (
            'Reading the recommendations.'
          ) : (
            'It can’t be read right now.'
          )}
        </Figure>
        {readsCosts && (
          <Figure title="Costs now" value={costs.data && formatMoney(costs.data.perMonth)} unit="a month" loading={costs.isPending}>
            {costs.data ? (
              <>
                What OpenCost counts for all nodes, storage and load balancers, in the currency it is set to. <Link to={costsPath} className={link}>All costs</Link>
              </>
            ) : costs.isPending ? (
              'Asking OpenCost.'
            ) : isProblem(costs.error, 'opencost_not_found') ? (
              <>
                OpenCost isn’t connected, so Sartor doesn’t know them. <Link to={costsPath} className={link}>Connect it</Link>
              </>
            ) : (
              <>
                OpenCost doesn’t answer. <Link to={costsPath} className={link}>See why</Link>
              </>
            )}
          </Figure>
        )}
      </div>
      <p className="mt-4 max-w-[95ch] border-t border-border pt-3 text-muted-foreground">
        Savings are {priced ? 'the price of the requests that go away' : 'requests that go away, and this server has no prices for them'}. {readsCosts ? 'The costs' : 'What you pay'} only {readsCosts ? 'go' : 'goes'} down when nodes go away too, so {readsCosts ? 'don’t subtract the savings from them' : 'the bill can stay the same at first'}. What is verified is already in place and not part of what is still possible.
        {nodes.data && totalsByCurrency(nodes.data.items).some((t) => t.nodes > 0) && (
          <>
            {' '}
            What could go if nothing kept the nodes is under <Link to={withClusters('/node-blockers', selected)} className={link}>Nodes</Link>. It can be about the same money, so don’t add it to these numbers.
          </>
        )}
      </p>
    </Panel>
  );
}
