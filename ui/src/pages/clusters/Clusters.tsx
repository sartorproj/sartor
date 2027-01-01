import { Link, useNavigate } from 'react-router';
import { formatDistance } from 'date-fns';
import { Plus } from 'lucide-react';
import { ErrorNote } from '@/components/AnalyticsNotes';
import { AddCluster } from '@/components/AddCluster';
import { ClusterProblemAction } from '@/components/ClusterProblemAction';
import { CoverageNote } from '@/components/CoverageNote';
import { DataTable, type TableColumn } from '@/components/DataTable';
import { NetSavings } from '@/components/NetSavings';
import { NodesCell } from '@/components/nodes/NodesCell';
import { Page } from '@/components/Page';
import { ProblemText } from '@/components/ProblemText';
import { Pill } from '@/components/ops';
import { PricingNote } from '@/components/PricingNote';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { Urgent } from '@/components/Urgent';
import { acceptsAgents, mayAddClusters } from '@/lib/access';
import { agentState } from '@/lib/agent';
import { clusterProblems, type ClusterProblem } from '@/lib/clusterProblems';
import type { ClusterView } from '@/lib/clusters';
import type { ClusterNodes } from '@/lib/consolidation';
import { formatCount, pluralCount } from '@/lib/format';
import { clusterPath } from '@/lib/paths';
import { useServer } from '@/lib/server';
import { cn } from '@/lib/utils';
import { useClusterViews } from './useClusterViews';

/** What the table sorts by. */
interface ClusterRow extends ClusterView {
  order: number;
  problems: ClusterProblem[];
  saving?: number;
  seenAt?: number;
  nodes?: ClusterNodes;
  blockedNodes?: number;
}

const SILENT = { never: 'Never reported', stopped: 'Stopped reporting' };

const ago = (time: number, now: number) => formatDistance(time, now, { addSuffix: true });

function Status({ cluster: { agent, lastAnalysis, problems, silent } }: { cluster: ClusterRow }) {
  const state = agent && agentState(agent);
  const [first, ...more] = problems;
  return (
    <div className="flex min-w-0 flex-col items-start gap-1">
      {state ? <Pill tone={state.tone}>{state.label}</Pill> : first ? <Pill tone={first.tone}>Needs a look</Pill> : silent ? <Pill>{SILENT[silent]}</Pill> : lastAnalysis ? <Pill tone="good">Analyzed</Pill> : <Pill>Not analyzed yet</Pill>}
      {first && first.short !== state?.label && (
        <span className={cn('line-clamp-2 max-w-72 text-13 [overflow-wrap:anywhere]', first.tone === 'bad' ? 'text-bad' : 'text-warn')} title={first.short}>
          {first.short}
        </span>
      )}
      {more.length > 0 && <span className="text-13 text-muted-foreground">and {pluralCount(more.length, 'more problem')}</span>}
    </div>
  );
}

function version({ agent, own }: ClusterRow) {
  const parts = [own && 'Sartor runs here', agent?.version && `Agent ${agent.version}`, agent?.updateAvailable && agent.state !== 'tooOld' && 'update available'];
  return parts.filter(Boolean).join(', ');
}

export default function Clusters() {
  const navigate = useNavigate();
  const { info, agentsUnavailable } = useServer();
  const canGrow = acceptsAgents(info) && !agentsUnavailable;
  const mayAdd = canGrow && mayAddClusters(info);
  const { clusters, savings, scan, nodes, now, views } = useClusterViews();
  const pricing = savings.data?.pricing ?? scan.data?.pricing;
  const rows = (views ?? []).map(
    (c, order): ClusterRow => ({
      ...c,
      order,
      problems: clusterProblems(c, now),
      saving: c.totals?.cost?.netPerMonth ?? c.totals?.cpu.netCores,
      seenAt: c.agent?.lastSeenAt ? Date.parse(c.agent.lastSeenAt) : c.lastAnalysis?.getTime(),
      nodes: nodes.get(c.name),
      blockedNodes: nodes.get(c.name)?.report?.totals.blocked,
    }),
  );
  const troubled = rows.filter((c) => c.problems.length > 0);
  // A server that refuses an agent goes on doing so until somebody acts.
  const worst = troubled.find((c) => c.problems[0].tone === 'bad' && c.problems[0].help !== 'log') ?? troubled[0];
  const silent = (kind: ClusterView['silent']) => rows.filter((c) => c.problems.length === 0 && c.silent === kind);
  const [never, stopped] = [silent('never'), silent('stopped')];
  const waiting = rows.filter((c) => c.agent?.state === 'waiting');
  const working = rows.filter((c) => c.problems.length === 0 && !c.silent && c.agent?.state !== 'waiting').length;
  const right = 'text-right [&>div]:justify-end';

  const columns: TableColumn<ClusterRow>[] = [
    {
      key: 'name',
      label: 'Cluster',
      sortable: true,
      render: (c) => (
        <div className="min-w-0 max-w-40 sm:max-w-64">
          <Link to={clusterPath(c.name)} onClick={(e) => e.stopPropagation()} className="block truncate font-medium text-foreground hover:underline" title={c.name}>
            {c.name}
          </Link>
          {version(c) && <div className="text-xs text-muted-foreground">{version(c)}</div>}
        </div>
      ),
    },
    { key: 'order', label: 'Status', sortable: true, render: (c) => <Status cluster={c} /> },
    { key: 'workloads', label: 'Workloads', sortable: true, className: `${right} max-sm:hidden`, render: (c) => <span className="font-mono tabular-nums">{formatCount(c.workloads)}</span> },
    { key: 'saving', label: 'Can save', sortable: true, className: `${right} max-md:hidden`, render: (c) => <NetSavings totals={c.totals} currency={pricing?.currency} /> },
    ...(rows.some((c) => c.nodes?.report)
      ? [{ key: 'blockedNodes', label: 'Node blockers', sortable: true, className: `${right} max-lg:hidden`, render: (c: ClusterRow) => <NodesCell cluster={c.name} nodes={c.nodes} now={now} /> }]
      : []),
    {
      key: 'seenAt',
      label: rows.some((c) => c.agent) ? 'Last contact' : 'Last analysis',
      sortable: true,
      className: 'max-sm:hidden',
      render: (c) => (
        <span className="whitespace-nowrap text-muted-foreground" title={c.seenAt === undefined ? undefined : new Date(c.seenAt).toLocaleString()}>
          {c.agent?.state === 'connected' ? 'Now' : c.seenAt === undefined ? 'Never' : ago(c.seenAt, now)}
        </span>
      ),
    },
  ];

  const sentence = !views
    ? undefined
    : rows.length === 0
      ? 'No clusters yet.'
      : [
          troubled.length > 0
            ? `${formatCount(troubled.length)} of ${pluralCount(rows.length, 'cluster')} ${troubled.length === 1 ? 'needs' : 'need'} attention.`
            : working === rows.length
              ? rows.length === 1
                ? 'The cluster works.'
                : `All ${pluralCount(rows.length, 'cluster')} work.`
              : working > 0 && `${formatCount(working)} of ${pluralCount(rows.length, 'cluster')} ${working === 1 ? 'works' : 'work'}.`,
          never.length > 0 && `${never.length === 1 ? never[0].name : formatCount(never.length)} ${never.length === 1 ? 'has' : 'have'} never reported.`,
          stopped.length > 0 && `${stopped.length === 1 ? stopped[0].name : formatCount(stopped.length)} ${stopped.length === 1 ? 'has' : 'have'} not reported for more than a week.`,
          waiting.length > 0 && `Sartor waits for the agent of ${waiting.length === 1 ? waiting[0].name : pluralCount(waiting.length, 'cluster')}.`,
        ]
          .filter(Boolean)
          .join(' ');

  return (
    <Page
      title="Clusters"
      sentence={sentence}
      actions={
        mayAdd && (
          <Button asChild variant={worst ? 'outline' : 'default'}>
            <Link to="/new-cluster">
              <Plus /> Add a cluster
            </Link>
          </Button>
        )
      }
    >
      {!views ? (
        clusters.error ? (
          <ErrorNote error={clusters.error} onRetry={clusters.refetch} what="the clusters" />
        ) : (
          <Loading what="the clusters" />
        )
      ) : rows.length === 0 ? (
        <State kind="empty" title="No clusters yet" action={<Button asChild variant="outline"><Link to="/">See what is set up</Link></Button>}>
          A cluster shows up here once its agent is connected, or one of its workloads has a Tailoring or a policy.
        </State>
      ) : (
        <>
          {worst && (
            <Urgent tone={worst.problems[0].tone} title={worst.problems[0].title} action={<ClusterProblemAction cluster={worst.name} problem={worst.problems[0]} primary />}>
              <ProblemText problem={worst.problems[0]} />
            </Urgent>
          )}
          {!scan.data && scan.error && <ErrorNote error={scan.error} onRetry={scan.refetch} what="the workloads" />}
          <DataTable data={rows} columns={columns} searchable={rows.length > 5} searchPlaceholder="Search clusters..." defaultSort={{ key: 'order', direction: 'asc' }} onRowClick={(c) => navigate(clusterPath(c.name))} />
          {scan.data?.truncated && !savings.data && (
            <p className="text-13 text-muted-foreground">
              Savings only cover the first {formatCount(scan.data.items.length)} of {formatCount(scan.data.total)} workloads.
            </p>
          )}
          {canGrow && !mayAdd && <AddCluster />}
          <CoverageNote coverage={savings.data?.coverage} />
          <PricingNote pricing={pricing} />
        </>
      )}
    </Page>
  );
}
