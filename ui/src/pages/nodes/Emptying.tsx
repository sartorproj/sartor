import { useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link } from 'react-router';
import { CodeBlock } from '@/components/CopyButton';
import { errorMessage } from '@/components/detail/usageQueries';
import { DrainHistory, DrainSearch } from '@/components/nodes/DrainLists';
import { CurrentDrain } from '@/components/nodes/DrainPlan';
import { DrainSettings } from '@/components/nodes/DrainSettings';
import { Pill } from '@/components/ops';
import { Page, Panel } from '@/components/Page';
import { SettingRow } from '@/components/SettingRow';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { mayReadNodes } from '@/lib/access';
import { drainingMissing, drainState, isOtherPlan, isStranded, modeOf, uncordonCommand, type Drain, type Draining } from '@/lib/draining';
import { formatCount } from '@/lib/format';
import { withClusters } from '@/lib/paths';
import { useSelectedClusters, useServer } from '@/lib/server';
import { isFinal, isMissing, isProblem, isUnavailable } from '@/lib/v2/client';
import { clustersQuery, drainingQuery } from '@/lib/v2/queries';
import { sentence } from '@/lib/words';

const TITLE = 'Emptying nodes';
const PURPOSE = 'Sartor moves the pods of a node that isn’t needed to others, and its autoscaler removes it. It is off until an admin turns it on for a cluster.';
const SHOWN = 20;

function sentenceOf({ settings, current, hold }: Draining): string {
  if (current && current.state !== 'planned') return `${current.node} is being emptied.`;
  if (hold) return `On, but no node is emptied at the moment. ${sentence(hold.message)}`;
  if (current) return current.dryRun ? `${current.node} could go. Nothing happens, because this is a dry run.` : `The plan for ${current.node} ${current.approval?.state === 'pending' ? 'waits for an approval' : 'is approved'}.`;
  return settings.mode === 'off' ? PURPOSE : 'No node can go at the moment. Sartor looks again and again.';
}

function Stranded({ node }: { node: string }) {
  return (
    <div role="alert" className="space-y-2 rounded-md border border-bad/30 bg-bad/10 p-3 text-13">
      <p>
        The agent doesn’t answer. While it runs, it stops by itself after 2 minutes without the server and uncordons the node, and after a restart it does the same. If it is gone for good, the node can stay cordoned. Then run this in the cluster:
      </p>
      <CodeBlock text={uncordonCommand(node)} what="the command that uncordons the node" />
    </div>
  );
}

function Cluster({ draining: d, now }: { draining: Draining; now: number }) {
  const [shown, setShown] = useState<Drain | undefined>(d.current);
  const outdated = isOtherPlan(shown, d.current);
  if (!outdated && shown !== d.current) setShown(d.current);
  const drain = outdated ? shown : d.current;
  return (
    <>
      {!d.canDrain && (
        <Panel flush>
          <State kind="off" title="The agent can’t empty nodes">
            It was installed without the right to do that. Turn on <code className="font-mono text-xs">agent.drainNodes</code> in the values of its chart. Until then nothing is planned here.
          </State>
        </Panel>
      )}
      {drain && (
        <CurrentDrain cluster={d.cluster} drain={drain} outdated={outdated} onNewest={() => setShown(d.current)}>
          {isStranded(d) && <Stranded node={d.current!.node} />}
        </CurrentDrain>
      )}
      <div className="grid grid-cols-1 items-start gap-4 xl:grid-cols-[minmax(0,1fr)_24rem]">
        <div className="grid grid-cols-[minmax(0,1fr)] gap-4">
          {d.settings.mode !== 'off' && d.canDrain && <DrainSearch draining={d} now={now} />}
          {d.settings.mode === 'off' && d.canDrain && (
            <Panel flush>
              <State kind="off" title="Sartor empties no nodes here">
                Begin with a dry run: it shows exactly what would happen, and changes nothing.
              </State>
            </Panel>
          )}
          <DrainHistory draining={d} />
        </div>
        <DrainSettings draining={d} />
      </div>
    </>
  );
}

function Failed({ error, retry }: { error: unknown; retry: () => unknown }) {
  const forbidden = isProblem(error, 'forbidden');
  const outdated = isUnavailable(error);
  return (
    <State
      kind={forbidden ? 'forbidden' : outdated ? 'outdated' : isMissing(error) ? 'empty' : 'away'}
      title={forbidden ? 'This needs access to the whole cluster' : outdated ? 'This server can’t empty nodes yet' : isMissing(error) ? 'There is no agent for this cluster' : 'This can’t be loaded'}
      action={!isFinal(error) && <Button onClick={() => retry()}>Try again</Button>}
    >
      {outdated ? 'It needs a newer version of Sartor.' : errorMessage(error)}
    </State>
  );
}

function Single({ cluster }: { cluster: string }) {
  const { data, error, refetch, dataUpdatedAt } = useQuery(drainingQuery(cluster));
  return (
    <Page title={TITLE} sentence={data ? sentenceOf(data) : PURPOSE} clusters="switch">
      {!!error && (
        <Panel flush>
          <Failed error={error} retry={refetch} />
        </Panel>
      )}
      {data ? (
        <Cluster draining={data} now={dataUpdatedAt} />
      ) : (
        !error && (
          <Panel flush>
            <Loading what="what is emptied" />
          </Panel>
        )
      )}
    </Page>
  );
}

function Row({ cluster }: { cluster: string }) {
  const { data: d, error } = useQuery(drainingQuery(cluster));
  const mode = d && modeOf(d.settings.mode);
  const state = d?.current && drainState(d.current);
  return (
    <SettingRow
      name={
        <Link to={withClusters('/node-blockers/emptying', [cluster])} className="text-primary hover:underline">
          {cluster}
        </Link>
      }
      value={mode && <Pill tone={mode.tone}>{mode.label}</Pill>}
    >
      {error ? (isMissing(error) ? 'It has no agent.' : errorMessage(error)) : !d ? 'Loading…' : !d.canDrain && d.settings.mode === 'off' ? 'The agent can’t empty nodes.' : d.current && state ? `${d.current.node}: ${state.label}` : d.hold ? sentence(d.hold.message) : d.settings.mode === 'off' ? 'Nothing is planned.' : 'No node can go at the moment.'}
    </SettingRow>
  );
}

function Several({ clusters }: { clusters: string[] }) {
  const [count, setCount] = useState(SHOWN);
  return (
    <Page title={TITLE} sentence={PURPOSE} clusters="switch">
      <Panel title="Clusters" note="Pick one to see its plan and settings" flush>
        <ul>
          {clusters.slice(0, count).map((name) => (
            <Row key={name} cluster={name} />
          ))}
        </ul>
        {clusters.length > count && (
          <div className="border-t border-border px-3 py-1.5">
            <Button variant="ghost" size="sm" onClick={() => setCount(count + SHOWN)}>
              Show more of {formatCount(clusters.length)} clusters
            </Button>
          </div>
        )}
      </Panel>
    </Page>
  );
}

export default function Emptying() {
  const { info } = useServer();
  const [selected] = useSelectedClusters();
  const clusters = useQuery(clustersQuery());
  const missing = drainingMissing(info);
  if (info && (!mayReadNodes(info) || missing !== undefined))
    return (
      <Page title={TITLE} sentence={PURPOSE} clusters="switch">
        <Panel flush>
          {mayReadNodes(info) ? (
            <State kind="off" title="This server can’t empty nodes">
              {missing}
            </State>
          ) : (
            <State kind="forbidden" title="Nodes need access to a whole cluster">
              Nodes are shared by all namespaces of a cluster. Your access rules are only for some namespaces.
            </State>
          )}
        </Panel>
      </Page>
    );
  const names = selected.length > 0 ? selected : clusters.data?.items.map((c) => c.name);
  if (names?.length === 1) return <Single key={names[0]} cluster={names[0]} />;
  if (names && names.length > 1) return <Several clusters={names} />;
  return (
    <Page title={TITLE} sentence={PURPOSE} clusters="switch">
      <Panel flush>{clusters.error ? <Failed error={clusters.error} retry={clusters.refetch} /> : names ? <State kind="empty" title="No clusters yet" /> : <Loading what="the clusters" />}</Panel>
    </Page>
  );
}
