import type { StepState } from '@/components/Steps';
import { acceptsAgents, keepsPolicies, mayAddClusters, mayWritePolicies } from '@/lib/access';
import { gitConnection, metricsConnection } from '@/lib/connections';
import { formatCount, pluralCount } from '@/lib/format';
import type { Schemas } from '@/lib/v2/client';
import type { Settings } from '@/lib/v2/settings';
import { missingAtStart } from './firstStart';

export interface StartStep {
  id: 'metrics' | 'workloads' | 'git' | 'clusters';
  title: string;
  state: StepState;
  text: string;
  link?: { to: string; label: string };
  /** What somebody with access to the cluster runs. */
  run?: { label: string; commands: string[]; note?: string };
}

export interface StartFacts {
  info: Schemas['ServerInfo'];
  clusters: Schemas['Cluster'][];
  scans?: Schemas['ClusterDiscovery'][];
  /** `null` when there is no Atelier. */
  settings: Settings | null;
  counts?: Schemas['SavingsCounts'];
}

/** Keeps the values of the release, and takes the defaults of the chart for the others. */
const upgrade = (...values: string[]) =>
  ['helm upgrade sartor oci://ghcr.io/sartorproj/charts/sartor -n sartor-system --reset-then-reuse-values', ...values.map((v) => `  --set ${v}`)].join(' \\\n');

const sum = (scans: Schemas['ClusterDiscovery'][], key: 'workloads' | 'analyzed') => scans.reduce((n, s) => n + (s.totals?.[key] ?? 0), 0);

function metricsStep({ settings, clusters, scans }: StartFacts): Omit<StartStep, 'id' | 'title'> {
  if (!settings)
    return {
      state: 'next',
      text: 'Sartor needs the address of Prometheus, VictoriaMetrics or ClickHouse. There is no Atelier yet, which holds it.',
      run: { label: 'Set the address with Helm', commands: [upgrade('metrics.url=http://prometheus.monitoring.svc:9090')], note: 'Use the address of your metrics.' },
    };
  const { label, state, text, warning } = metricsConnection(settings, { clusters, scans });
  if (state === 'works') return { state: 'done', text: warning ? `${text} It doesn't work for every cluster yet.` : text, link: warning ? { to: '/clusters', label: 'Look at the clusters' } : undefined };
  if (state === 'failed') return { state: 'problem', text: `Sartor can't read from ${label}: ${text}`, link: { to: '/settings', label: 'Look at the settings' } };
  return { state: 'running', text: `Sartor has the address of ${label} and checks it in the first minutes.` };
}

function workloadsStep({ info, clusters, scans, counts }: StartFacts, metrics: StepState): Omit<StartStep, 'id' | 'title'> {
  const followed = clusters.reduce((n, c) => n + c.workloads, 0);
  if (followed > 0 && missingAtStart(counts) && metrics !== 'next' && metrics !== 'problem')
    return { state: 'running', text: `Sartor follows ${pluralCount(followed, 'workload')}. The first recommendations are here as soon as there is usage to analyze.`, link: { to: '/workloads', label: 'See the workloads' } };
  if (followed > 0) return { state: 'done', text: `Sartor follows ${pluralCount(followed, 'workload')}.`, link: { to: '/workloads', label: 'See the workloads' } };
  if (metrics === 'next' || metrics === 'problem') return { state: 'waiting', text: 'Sartor finds them once it can read the metrics.' };

  const ready = (scans ?? []).filter((s) => s.state === 'ready');
  const found = sum(ready, 'workloads');
  const analyzed = sum(ready, 'analyzed');
  if (found > 0) {
    const enough =
      analyzed === 0
        ? 'None has enough usage yet to say what it needs. That comes with the next scans.'
        : analyzed < found
          ? `For ${formatCount(analyzed)} there is enough usage to say what ${analyzed === 1 ? 'it needs' : 'they need'}. The others follow with the next scans.`
          : 'For all of them there is enough usage to say what they need.';
    const choose = !keepsPolicies(info) ? ' Give those to follow a Tailoring.' : mayWritePolicies(info) ? ' Now choose which to follow, with a policy.' : ' An admin chooses which to follow, with a policy.';
    return {
      state: 'next',
      text: `Sartor found ${formatCount(found)}. ${enough}${choose}`,
      link: !keepsPolicies(info) ? { to: '/generator?kind=tailoring', label: 'Write a Tailoring' } : mayWritePolicies(info) ? { to: '/new-policy', label: 'Choose workloads' } : { to: '/discovery', label: 'See what they need' },
    };
  }
  const failed = scans?.find((s) => s.state === 'failed');
  if (failed) return { state: 'problem', text: `The scan failed: ${failed.message || 'the server gives no reason'}`, link: { to: '/discovery', label: 'Look at the scan' } };
  if (scans?.some((s) => s.state === 'pending')) return { state: 'running', text: 'Sartor looks for workloads and reads their usage. This page shows them by itself.' };
  if (ready.length > 0) return { state: 'next', text: 'The scan found no workloads in the namespaces that Sartor may look at.', link: { to: '/discovery', label: 'Look at the scan' } };
  if (!scans && !info.missing.some((m) => m.feature === 'discovery')) return { state: 'running', text: 'Sartor looks for workloads.' };
  return {
    state: 'next',
    text: 'Sartor only sees workloads that have a Tailoring or a policy. It can also look for all of them, which changes nothing in the cluster.',
    run: { label: 'Let Sartor look for workloads', commands: [upgrade('server.autoDiscover.enabled=true')] },
    link: { to: '/generator?kind=tailoring', label: 'Write a Tailoring' },
  };
}

function gitStep({ info, settings }: StartFacts): Omit<StartStep, 'id' | 'title'> {
  if (!settings) return { state: 'waiting', text: 'Until then Sartor only recommends.' };
  const { label, state, text, warning } = gitConnection(settings, info);
  if (state === 'works') return { state: 'done', text: warning ?? text };
  if (state === 'failed') return { state: 'problem', text, link: { to: '/settings', label: 'Look at the settings' } };
  if (state === 'unchecked') return { state: 'later', text };
  return {
    state: 'later',
    text: `Sartor only recommends now, which needs no access to Git. To also open pull requests, it needs a token of ${label}.`,
    run: {
      label: 'Turn on pull requests',
      commands: ["kubectl create secret generic sartor-git -n sartor-system --from-literal=token='YOUR_TOKEN'", upgrade('server.gitWriteback.enabled=true')],
      note: 'Type the token in your own terminal, never here. It then counts for all clusters.',
    },
  };
}

/** What a new installation has so far, from what the server says. Every step can be looked at again later. */
export function startSteps(facts: StartFacts): StartStep[] {
  const { info, clusters } = facts;
  const metrics = metricsStep(facts);
  const steps: StartStep[] = [
    { id: 'metrics', title: 'Metrics', ...metrics },
    { id: 'workloads', title: 'Workloads', ...workloadsStep(facts, metrics.state) },
    { id: 'git', title: 'Pull requests', ...gitStep(facts) },
  ];
  if (acceptsAgents(info) && !info.caller.clusters)
    steps.push(
      clusters.length > 1
        ? { id: 'clusters', title: 'More clusters', state: 'done', text: `${pluralCount(clusters.length, 'cluster')} are connected or waiting.`, link: { to: '/clusters', label: 'See the clusters' } }
        : {
            id: 'clusters',
            title: 'More clusters',
            state: 'later',
            text: 'An agent in each cluster sends its workloads here.',
            link: mayAddClusters(info) ? { to: '/new-cluster', label: 'Add a cluster' } : { to: '/clusters', label: 'How to add one' },
          },
    );
  return steps;
}

/** The one step to do now: the first that needs somebody. */
export const nextStep = (steps: StartStep[]): StartStep | undefined => steps.find((s) => s.state === 'problem') ?? steps.find((s) => s.state === 'next');

export function startSentence(steps: StartStep[]): string {
  const next = nextStep(steps);
  if (next?.state === 'problem') return `${next.title}: something is wrong. The rest can wait.`;
  if (steps.some((s) => s.state === 'running')) return 'Sartor is starting. This takes a few minutes.';
  if (next) return next.id === 'workloads' && steps[0].state === 'done' ? 'Sartor works. Choose what it follows.' : 'One thing is missing before Sartor can start.';
  return 'Sartor works. The rest is optional.';
}
