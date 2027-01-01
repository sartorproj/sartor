import { formatDistance, formatDistanceStrict } from 'date-fns';
import { agentState, NEEDS_TOKEN } from './agent';
import type { ClusterView } from './clusters';
import { pluralCount } from './format';

export interface ClusterProblem {
  tone: 'bad' | 'warn';
  /** Short, for a row that already names the cluster. */
  short: string;
  /** With the name of the cluster. */
  title: string;
  text: string;
  /** The text is what a server answered, which can be long. */
  server?: boolean;
  /** What helps, for those who may. */
  help?: 'token' | 'failing' | 'gone' | 'log';
}

const TIMES: readonly string[] = ['unreachable', 'disconnected'];

/** What is wrong with a cluster, the most urgent first. An agent that was never there is not a problem yet. */
export function clusterProblems({ name, agent, lateSince, failing, gone: deleted }: ClusterView, now: number): ClusterProblem[] {
  const problems: ClusterProblem[] = [];
  if (agent) {
    const { label, hint, tone } = agentState(agent);
    const gone = agent.lastSeenAt && TIMES.includes(agent.state) ? formatDistanceStrict(new Date(agent.lastSeenAt), now) : undefined;
    if (agent.state === 'tooOld')
      problems.push({ tone: 'bad', short: label, title: `The agent of ${name} is too old`, text: `${agent.version ? `It runs ${agent.version}. ` : ''}${agent.minimumVersion ? `This server needs ${agent.minimumVersion} or newer. ` : ''}${hint}` });
    else if (NEEDS_TOKEN.includes(agent.state) && agent.state !== 'waiting')
      problems.push({ tone: 'bad', short: label, title: `The agent of ${name} needs a new token`, text: hint, help: 'token' });
    else if (agent.state !== 'connected' && agent.state !== 'waiting')
      problems.push({
        tone: tone === 'bad' ? 'bad' : 'warn',
        short: gone ? `No contact for ${gone}` : label,
        title: gone ? `No contact with ${name} for ${gone}` : `${name}: ${label}`,
        text: gone ? `${hint} Until then its numbers stay as they were.` : hint,
        help: 'log',
      });
  }
  if (lateSince) problems.push({ tone: 'bad', short: `Analysis overdue by ${formatDistanceStrict(lateSince, now)}`, title: `Nothing is analyzed in ${name}`, text: `The next analysis was due ${formatDistanceStrict(lateSince, now)} ago.` });
  if (agent?.metrics?.error) problems.push({ tone: 'warn', short: "Metrics can't be read", title: `The metrics of ${name} can't be read`, text: agent.metrics.error, server: true });
  if (agent && agent.state !== 'tooOld')
    for (const { message, lastAt, count } of agent.problems)
      problems.push({
        tone: 'warn',
        short: message,
        title: `The agent of ${name} reports a problem`,
        text: `${message} (${formatDistance(new Date(lastAt), now, { addSuffix: true })}${count > 1 ? `, ${count} times` : ''})`,
      });
  if (failing > 0) problems.push({ tone: 'warn', short: `${pluralCount(failing, 'workload')} not analyzed`, title: `${pluralCount(failing, 'workload')} of ${name} can't be analyzed`, text: 'The last analysis failed. The page of each workload says why.', help: 'failing' });
  if (deleted > 0) problems.push({ tone: 'warn', short: `${pluralCount(deleted, 'workload')} not in the cluster`, title: `${pluralCount(deleted, 'workload')} ${deleted === 1 ? 'is' : 'are'} no longer in ${name}`, text: 'Their old recommendations are not counted in the savings. Delete their Tailorings if they are not coming back.', help: 'gone' });
  return problems.sort((a, b) => Number(b.tone === 'bad') - Number(a.tone === 'bad'));
}
