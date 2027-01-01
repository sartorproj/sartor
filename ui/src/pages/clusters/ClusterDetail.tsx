import type { ReactNode } from 'react';
import { formatDistance } from 'date-fns';
import { Link, useParams } from 'react-router';
import { ErrorNote } from '@/components/AnalyticsNotes';
import { ClusterProblemAction } from '@/components/ClusterProblemAction';
import { CodeBlock } from '@/components/CopyButton';
import { CoverageNote } from '@/components/CoverageNote';
import { NetSavings } from '@/components/NetSavings';
import { NodesCell } from '@/components/nodes/NodesCell';
import { Facts, Page, Panel, type Fact } from '@/components/Page';
import { ProblemText } from '@/components/ProblemText';
import { ServerMessage } from '@/components/ServerMessage';
import { Pill } from '@/components/ops';
import { SettingRow } from '@/components/SettingRow';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { Urgent } from '@/components/Urgent';
import { mayRenewTokens } from '@/lib/access';
import { agentState, collectorNotes, isAway, NEEDS_TOKEN, shellWord, tokenNote, type Agent } from '@/lib/agent';
import { resizeText } from '@/lib/applying';
import { clusterProblems } from '@/lib/clusterProblems';
import type { ClusterView } from '@/lib/clusters';
import type { ClusterNodes } from '@/lib/consolidation';
import { formatCount, pluralCount } from '@/lib/format';
import { clusterPath, withClusters } from '@/lib/paths';
import { useServer } from '@/lib/server';
import { useClusterViews } from './useClusterViews';

const LOG = 'kubectl logs -A -l app.kubernetes.io/name=sartor-agent --tail=20';

const full = (time: string) => new Date(time).toLocaleString();

/** What helps when the agent isn't there: a token, or its log. */
function AgentHelp({ cluster, agent, now }: { cluster: string; agent: Agent; now: number }) {
  const { info } = useServer();
  if (agent.state === 'connected' || agent.state === 'tooOld') return null;
  const token = tokenNote(agent, now);
  const renew = NEEDS_TOKEN.includes(agent.state) && mayRenewTokens(info, cluster);
  return (
    <Panel title="What helps">
      <div className="grid gap-3">
        {token && <p className="text-muted-foreground">{token.replace(/[.:] For .*:$|:$/, '.')}</p>}
        {token &&
          (renew ? (
            <Button asChild variant="outline" className="w-fit">
              <Link to={`${clusterPath(cluster)}/bootstrap-token`}>Get a new token</Link>
            </Button>
          ) : (
            <>
              <p className="text-muted-foreground">An admin creates another one where the server runs:</p>
              <CodeBlock text={`server clusters token ${shellWord(cluster)}`} what="the command for a new token" />
            </>
          ))}
        <p className="text-muted-foreground">The log of the agent says why it can&apos;t connect. Run this in {cluster}:</p>
        <CodeBlock text={LOG} what="the command for the log of the agent" />
      </div>
    </Panel>
  );
}

function agentFacts(agent: Agent, now: number): Fact[] {
  const resize = resizeText(agent);
  const facts: Array<Fact | false | undefined> = [
    !!agent.version && { label: 'Version', value: agent.version, note: agent.updateAvailable ? 'update available' : undefined },
    !!agent.kubernetesVersion && { label: 'Kubernetes', value: agent.kubernetesVersion },
    resize && { label: 'Change running pods', ...resize },
    !!agent.lastSeenAt && { label: 'Last contact', value: <span title={full(agent.lastSeenAt)}>{agent.state === 'connected' ? 'Now' : formatDistance(new Date(agent.lastSeenAt), now, { addSuffix: true })}</span> },
    !!agent.connectedAt && agent.state === 'connected' && { label: 'Connected since', value: full(agent.connectedAt) },
    !!agent.transport && { label: 'Connection', value: agent.transport === 'grpc' ? 'gRPC' : agent.transport === 'websocket' ? 'WebSocket' : agent.transport },
    !!agent.certificateExpiresAt && { label: 'Certificate until', value: full(agent.certificateExpiresAt), note: Date.parse(agent.certificateExpiresAt) > now ? 'renews itself' : undefined },
    { label: 'Objects sent', value: formatCount(agent.objects) },
  ];
  return facts.filter((f): f is Fact => !!f);
}

function Metrics({ agent, now }: { agent: Agent; now: number }) {
  const m = agent.metrics;
  if (!m) return null;
  return (
    <Panel title="Usage metrics" flush>
      <ul>
        <SettingRow name="Come from" value={m.source === 'agent' ? 'Its own metrics, read by the agent' : 'The central metrics'} />
        {m.source === 'central' && <SettingRow name="Called there" value={<span className="font-mono text-13">{m.label}</span>} />}
        <SettingRow
          name="Last check"
          value={m.error ? <Pill tone="warn">Failed</Pill> : m.checkedAt ? <span title={full(m.checkedAt)}>{formatDistance(new Date(m.checkedAt), now, { addSuffix: true })}</span> : 'Not checked yet'}
        >
          {m.error && <ServerMessage text={m.error} />}
        </SettingRow>
      </ul>
    </Panel>
  );
}

function Workloads({ cluster: c, currency }: { cluster: ClusterView; currency?: string }) {
  const link = (to: string, label: ReactNode) => (
    <Link to={withClusters(to, [c.name])} className="text-primary hover:underline">
      {label}
    </Link>
  );
  if (c.workloads === 0)
    return (
      <Panel title="Workloads" flush>
        <State kind="empty" title="Sartor follows no workload here" action={<Button asChild variant="outline"><Link to={withClusters('/discovery', [c.name])}>See what was found</Link></Button>}>
          {c.agent?.state === 'waiting' ? 'They show up after the agent has connected.' : 'A policy or a Tailoring says which ones it follows.'}
        </State>
      </Panel>
    );
  const cores = c.totals?.cpu.netCores;
  return (
    <Panel title="Workloads" flush>
      <ul>
        <SettingRow name="Followed" value={link('/workloads', pluralCount(c.workloads, 'workload'))} />
        {c.failing > 0 && <SettingRow name="Not analyzed" value={link('/workloads?state=failing', <Pill tone="warn">{pluralCount(c.failing, 'workload')}</Pill>)} />}
        {c.gone > 0 && <SettingRow name="Not in the cluster" value={link('/workloads?state=gone', <Pill tone="warn">{pluralCount(c.gone, 'workload')}</Pill>)} />}
        {cores !== undefined && (
          <SettingRow name="Can save" value={link('/savings', <NetSavings totals={c.totals} currency={currency} />)} />
        )}
        <SettingRow name="Open pull requests" value={link('/changes', formatCount(c.openPRs))} />
        <SettingRow name="Last analysis" value={c.lastAnalysis ? c.lastAnalysis.toLocaleString() : 'Never'} />
      </ul>
    </Panel>
  );
}

function Nodes({ cluster, nodes, now }: { cluster: string; nodes?: ClusterNodes; now: number }) {
  if (!nodes?.report) return null;
  return (
    <Panel title="Nodes" flush>
      <ul>
        <SettingRow name="Node blockers" value={<NodesCell cluster={cluster} nodes={nodes} now={now} />} />
      </ul>
    </Panel>
  );
}

function sentenceOf({ own, agent, lastAnalysis, silent }: ClusterView, problems: number) {
  if (problems > 0) return problems === 1 ? 'One thing needs attention.' : `${formatCount(problems)} things need attention.`;
  if (agent?.state === 'waiting') return own ? 'The agent connects by itself within about three minutes after the installation.' : 'Sartor waits for its agent. This page notices when it connects.';
  if (agent) return agent.metrics?.checkedAt ? 'The agent is connected and everything works.' : 'The agent is connected. Its usage metrics are checked with the first analysis.';
  if (silent === 'never') return 'It has no agent and has never reported.';
  if (silent) return 'It has no agent and has not reported for more than a week.';
  return lastAnalysis ? 'Sartor analyzes it without an agent.' : 'Nothing was analyzed yet.';
}

export default function ClusterDetail() {
  const { cluster: name = '' } = useParams();
  const { agentsUnavailable } = useServer();
  const { clusters, savings, scan, nodes, now, views } = useClusterViews();
  const crumbs = [{ label: 'Clusters', to: '/clusters' }];
  const c = views?.find((v) => v.name === name);

  if (!c)
    return (
      <Page title={name} crumbs={crumbs}>
        {views ? (
          <State kind={agentsUnavailable ? 'away' : 'empty'} title={agentsUnavailable ? `${name} can't be shown now` : `There is no cluster ${name}`} action={<Button asChild variant="outline"><Link to="/clusters">See all clusters</Link></Button>}>
            {agentsUnavailable ? "The server can't use its database." : "It was removed, or you may not see it."}
          </State>
        ) : clusters.error ? (
          <ErrorNote error={clusters.error} onRetry={clusters.refetch} what="the cluster" />
        ) : (
          <Loading what="the cluster" />
        )}
      </Page>
    );

  const problems = clusterProblems(c, now);
  const [first, ...more] = problems;
  const { agent } = c;
  const notes = agent ? collectorNotes(agent) : [];
  const state = agent && agentState(agent);
  return (
    <Page
      title={c.name}
      crumbs={crumbs}
      sentence={sentenceOf(c, problems.length)}
      actions={
        c.workloads > 0 && (
          <Button asChild variant="outline">
            <Link to={withClusters('/', [c.name])}>Show only this cluster</Link>
          </Button>
        )
      }
    >
      {first && (
        <Urgent tone={first.tone} title={first.title} action={<ClusterProblemAction cluster={c.name} problem={first} here primary />}>
          <ProblemText problem={first} />
        </Urgent>
      )}
      {more.length > 0 && (
        <Panel title="Also" flush>
          <ul>
            {more.map((p, i) => (
              <SettingRow key={i} name={p.title} value={<ClusterProblemAction cluster={c.name} problem={p} here />}>
                <ProblemText problem={p} />
              </SettingRow>
            ))}
          </ul>
        </Panel>
      )}
      {agent && <AgentHelp cluster={c.name} agent={agent} now={now} />}
      <div className="grid grid-cols-1 items-start gap-4 lg:grid-cols-2">
        <Workloads cluster={c} currency={(savings.data?.pricing ?? scan.data?.pricing)?.currency} />
        {agent && agent.state !== 'waiting' && (
          <Panel title="Agent" note={state && <Pill tone={state.tone}>{state.label}</Pill>} flush>
            <Facts layout="rows" facts={agentFacts(agent, now)} />
          </Panel>
        )}
        {agent && agent.state !== 'waiting' && <Metrics agent={agent} now={now} />}
        <Nodes cluster={c.name} nodes={nodes.get(c.name)} now={now} />
        {notes.length > 0 && (
          <Panel title="Not included" flush>
            <State kind="partial" title="The agent can't read everything">
              <ul className="list-disc pl-4">
                {notes.map((note) => (
                  <li key={note}>{note}</li>
                ))}
              </ul>
            </State>
          </Panel>
        )}
      </div>
      <CoverageNote coverage={savings.data?.coverage} />
      {isAway(agent) && <p className="text-13 text-muted-foreground">Sartor keeps the last state of the cluster and goes on when the agent is back.</p>}
    </Page>
  );
}
