import type { ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { errorMessage } from '@/components/detail/usageQueries';
import { ClusterNodeNotes } from '@/components/nodes/ClusterNodeNotes';
import { NodeTotals } from '@/components/nodes/NodeTotals';
import { Page, Panel } from '@/components/Page';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { mayReadNodes, nodeBlockersMissing } from '@/lib/access';
import { clusterNotes, totalsByCurrency, whyNoBlockers, type ClusterNodes } from '@/lib/consolidation';
import { formatCount, pluralCount } from '@/lib/format';
import { useSelectedClusters, useServer } from '@/lib/server';
import { isFinal, isMissing, isUnavailable } from '@/lib/v2/client';
import { consolidationQuery } from '@/lib/v2/queries';

const PURPOSE = 'What keeps Karpenter and the Cluster Autoscaler from removing nodes. Sartor only reports it.';

function sentenceOf(items: ClusterNodes[]): string {
  const reports = items.flatMap(({ report }) => report ?? []);
  const nodes = reports.reduce((n, { totals }) => n + totals.nodes, 0);
  if (nodes === 0) return PURPOSE;
  const blocked = reports.reduce((n, { totals }) => n + totals.blocked, 0);
  return `${blocked > 0 ? formatCount(blocked) : 'None'} of ${pluralCount(nodes, 'node')} ${blocked === 1 ? 'has' : 'have'} something that keeps the autoscaler from removing ${blocked === 1 ? 'it' : 'them'}. Sartor only reports it.`;
}

/** The frame of both tabs. The lists come only where a report exists, because without one they say nothing. */
export function NodesFrame({ title, children }: { title: string; children: (clusters: ClusterNodes[]) => ReactNode }) {
  const { info, showClusters } = useServer();
  const [selected] = useSelectedClusters();
  const missing = nodeBlockersMissing(info);
  const allowed = !info || mayReadNodes(info);
  const { data, error, refetch, dataUpdatedAt } = useQuery({ ...consolidationQuery(selected), enabled: allowed && missing === undefined });
  const items = allowed && missing === undefined ? data?.items : undefined;

  let body;
  if (!allowed) {
    body = (
      <Panel flush>
        <State kind="forbidden" title="Nodes need access to a whole cluster">
          Nodes are shared by all namespaces of a cluster. Your access rules are only for some namespaces.
        </State>
      </Panel>
    );
  } else if (missing !== undefined) {
    body = (
      <Panel flush>
        <State kind="off" title="This server can't check the nodes">
          {missing}
        </State>
      </Panel>
    );
  } else if (!items) {
    // A cluster that isn't there is no error, so 404 is a server without the endpoint.
    const outdated = isUnavailable(error) || isMissing(error);
    body = (
      <Panel flush>
        {!error ? (
          <Loading what="what holds the nodes" />
        ) : (
          <State
            kind={outdated ? 'outdated' : 'away'}
            title={outdated ? "This server can't check the nodes yet" : "What holds the nodes can't be loaded"}
            action={!isFinal(error) && <Button onClick={() => refetch()}>Try again</Button>}
          >
            {outdated ? 'It needs a newer version of Sartor. All other pages work without it.' : errorMessage(error)}
          </State>
        )}
      </Panel>
    );
  } else {
    body = (
      <>
        {!!error && (
          <Panel flush>
            <State kind="away" title="The latest report can't be loaded">
              {errorMessage(error)}
            </State>
          </Panel>
        )}
        <NodeTotals items={items} now={dataUpdatedAt} />
        <ClusterNodeNotes notes={clusterNotes(items, dataUpdatedAt)} showCluster={showClusters || items.length > 1} />
        {items.some((i) => i.report) ? children(items) : <NoBlockers clusters={items} />}
      </>
    );
  }
  return (
    <Page title={title} sentence={items ? sentenceOf(items) : PURPOSE} clusters="switch">
      {body}
    </Page>
  );
}

export function NoBlockers({ clusters }: { clusters: ClusterNodes[] }) {
  const { kind, title, text } = whyNoBlockers(clusters);
  return (
    <Panel flush>
      <State kind={kind} title={title}>
        {text}
      </State>
    </Panel>
  );
}

/** Amounts in different currencies aren't converted, so their order says nothing. */
export function CurrencyNote({ clusters }: { clusters: ClusterNodes[] }) {
  const totals = totalsByCurrency(clusters);
  if (totals.length < 2) return null;
  return <p className="text-13 text-muted-foreground">The clusters {totals.every((t) => t.currency) ? 'have' : 'may have'} different currencies, and the amounts are sorted as plain numbers. Pick a cluster to compare them.</p>;
}
