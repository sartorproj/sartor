import { ACTOR, identity, randomNumbers, REPOSITORY, resources } from '../fleet.ts';
import { problem, type MockContext, type MockRoute, type Schemas } from '../types.ts';
import { picked } from './fleet.ts';

type Alert = Schemas['Alert'];
type Workload = Schemas['Workload'];
type Fix = Schemas['AlertFix'];

const HOUR = 3_600_000;

/** What the texts of other services can contain. Nothing of it may become part of the page. */
const HOSTILE = '<img src=x onerror="document.title=1"> [click](javascript:alert(1)) https://example.com/' + 'a'.repeat(120);

interface Spec {
  title: string;
  severity: Schemas['AlertSeverity'];
  workload?: string;
  cluster?: string;
  unmatched?: string;
  /** Hours ago. */
  opened: number;
  /** Hours that it lasted, for those that are over. */
  lasted?: number;
  lost?: boolean;
  generation?: number;
  signals?: number;
  receiver?: string;
  fix?: 'ready' | 'pending' | 'blocked' | 'alreadyOpen' | 'approval' | 'ended' | 'helped' | 'notRecorded';
  evidence?: 'pending' | 'partial' | 'unavailable';
}

const SPECS: Spec[] = [
  { title: 'Container is out of memory', severity: 'critical', workload: 'checkout-api', cluster: 'prod-east', opened: 0.3, signals: 3, fix: 'ready' },
  { title: 'Pods restart again and again', severity: 'critical', workload: 'fraud-scoring', cluster: 'prod-west', opened: 1.4, generation: 3, signals: 2, fix: 'blocked', evidence: 'partial' },
  { title: 'CPU is throttled', severity: 'warning', workload: 'query-api', cluster: 'staging', opened: 5.2, fix: 'alreadyOpen' },
  { title: 'Slow answers', severity: 'warning', workload: 'cart', cluster: 'prod-east', opened: 0.02, receiver: 'grafana', fix: 'pending', evidence: 'pending' },
  { title: 'Certificate ends in 6 days', severity: 'warning', cluster: 'prod-east', unmatched: 'The labels have no namespace', opened: 26 },
  { title: `A probe failed ${HOSTILE}`, severity: 'unknown', unmatched: 'Sartor has no cluster "legacy"', opened: 50, signals: 140, receiver: 'grafana' },
  { title: 'Disk is 81% full', severity: 'info', workload: 'ledger', cluster: 'prod-east', opened: 75, fix: 'notRecorded', evidence: 'unavailable' },
  { title: 'Container is out of memory', severity: 'critical', workload: 'checkout-api', cluster: 'prod-east', opened: 30, lasted: 0.7, signals: 2, fix: 'helped' },
  { title: 'Queue is not worked off', severity: 'warning', workload: 'payout-runner', cluster: 'prod-west', opened: 52, lasted: 3, fix: 'ended' },
  { title: 'Slow answers', severity: 'warning', workload: 'suggest', cluster: 'prod-east', opened: 90, lasted: 26, lost: true, fix: 'approval' },
];

const TITLES = ['Container is out of memory', 'CPU is throttled', 'Pods restart again and again', 'Slow answers', 'Too many errors', 'Fewer replicas than wanted'];
const SEVERITIES: Schemas['AlertSeverity'][] = ['critical', 'warning', 'warning', 'info', 'unknown'];

/** Of each alert: what it was made from, and its workload. */
interface Made {
  alert: Alert;
  spec: Spec;
  workload?: Workload;
}

function makeAlerts({ scenario, fleet, ago }: MockContext): Made[] {
  if (scenario.empty) return [];
  const limited = !!scenario.caller.clusters;
  const random = randomNumbers(23);
  const more = Array.from({ length: scenario.moreAlerts ?? 0 }, (_, i): Spec => {
    const w = fleet.workloads[Math.floor(random() * fleet.workloads.length)];
    const opened = 6 + i * 0.7;
    return { title: TITLES[i % TITLES.length], severity: SEVERITIES[i % SEVERITIES.length], workload: w.name, cluster: w.cluster, opened, ...(i % 40 !== 0 && { lasted: 0.2 + random() * 5 }) };
  });
  return [...SPECS, ...more].flatMap((spec, i): Made[] => {
    const { cluster } = spec;
    if (cluster ? !scenario.clusters.includes(cluster) : limited) return [];
    const workload = fleet.workloads.find((w) => w.name === spec.workload && w.cluster === cluster);
    if (scenario.namespaces && !workload) return [];
    const ended = spec.lasted === undefined ? undefined : ago(spec.opened - spec.lasted);
    const receiver = spec.receiver ?? 'alertmanager';
    return [
      {
        spec,
        workload,
        alert: {
          id: `alr_${i}`,
          receiver,
          state: !ended ? 'firing' : spec.lost ? 'lost' : 'resolved',
          severity: spec.severity,
          title: spec.title,
          cluster,
          workload: workload && identity(workload),
          unmatched: spec.unmatched,
          generation: spec.generation ?? 1,
          openedAt: ago(spec.opened),
          endedAt: ended,
          lastSeenAt: ended ?? ago(0.01),
          signalCount: spec.signals ?? 1,
          sourceURL: `https://${receiver}.example.com/alerts/${i}`,
        },
      },
    ];
  });
}

/** One page of a list. The token is where the next one starts. */
function pageOf<T>({ query }: MockContext, items: T[]) {
  const size = Number(query.get('pageSize') ?? 50);
  const start = Number(query.get('pageToken') ?? 0);
  return { items: items.slice(start, start + size), ...(start + size < items.length && { nextPageToken: String(start + size) }) };
}

const oneOf = (values: string[], value: string) => values.length === 0 || values.includes(value);

function isAbout({ query }: MockContext, w: { namespace: string; kind: string; name: string } | undefined): boolean {
  const [namespaces, kinds, name] = [query.getAll('namespace'), query.getAll('kind'), query.get('name')];
  if (namespaces.length === 0 && kinds.length === 0 && !name) return true;
  return !!w && oneOf(namespaces, w.namespace) && oneOf(kinds, w.kind) && (!name || name === w.name);
}

/** Whether something that lasted overlaps with the time that was asked for. */
function inTime({ query }: MockContext, from: string, to = '9999'): boolean {
  const [since, before] = [query.get('since'), query.get('before')];
  return (!since || to >= since) && (!before || from < before);
}

function alertList(context: MockContext): Schemas['AlertList'] {
  const { query } = context;
  const inCluster = picked(context);
  const items = makeAlerts(context)
    .map(({ alert }) => alert)
    .filter((a) => (a.cluster ? inCluster(a.cluster) : query.getAll('cluster').length === 0))
    .filter((a) => oneOf(query.getAll('state'), a.state) && oneOf(query.getAll('severity'), a.severity) && isAbout(context, a.workload) && inTime(context, a.openedAt, a.endedAt))
    .sort((a, b) => (a.openedAt < b.openedAt ? 1 : -1));
  return { total: items.length, ...pageOf(context, items) };
}

const sizeOf = (w: Workload) => ({ cores: w.savings.cpu?.currentPerPodCores ?? 1, gib: w.savings.memory?.currentPerPodGiB ?? 1 });

function fixOf({ spec, workload }: Made, { fleet, ago }: MockContext): Fix {
  if (!workload) return { state: 'notPossible', reason: 'NoWorkload', message: "The alert isn't about a known workload" };
  if (!spec.fix) return { state: 'notPossible', reason: 'NoResourceProblem', message: 'Neither memory nor CPU was short when it began.' };
  if (spec.fix === 'pending') return { state: 'pending' };
  const { cluster, namespace, kind, name } = identity(workload);
  const recommendation = `/api/v2/clusters/${cluster}/namespaces/${namespace}/workloads/${kind}/${name}/recommendation`;
  if (spec.fix === 'notRecorded') return { state: 'notPossible', reason: 'ChangesNotRecorded', message: "Sartor can't tell whether something else was changed shortly before, because the agent of the cluster doesn't record changes of ConfigMaps. To turn that on, start the agent with --record-config as well.", recommendation, computedAt: ago(0.1) };
  const { cores, gib } = sizeOf(workload);
  const memory = spec.fix !== 'alreadyOpen';
  const before: Schemas['NamedResources'][] = [{ name: 'app', requests: resources(cores, gib * 0.75), limits: resources(cores * 2, gib) }];
  const after: Schemas['NamedResources'][] = [{ name: 'app', requests: memory ? resources(cores, gib) : resources(cores * 1.5, gib * 0.75), limits: memory ? resources(cores * 2, gib * 1.5) : resources(cores * 3, gib) }];
  const common = { before, after, costPerMonth: { difference: 12.4, currency: 'USD' }, target: { repository: REPOSITORY, branch: 'main', path: `apps/${workload.name}/values.yaml` }, computedAt: ago(0.1) };
  if (spec.fix === 'blocked') return { ...common, state: 'blocked', reason: 'PolicyForbids', message: 'The policy production-guardrails allows no memory limit above the present one.' };
  if (spec.fix === 'alreadyOpen') return { ...common, state: 'alreadyOpen', reason: 'CPUThrottled', change: fleet.changes[0]?.id };
  if (spec.fix === 'helped') return { ...common, state: 'notPossible', reason: 'FixMerged', outcome: 'helped', message: "The fix is live, and the containers don't run short any more", change: fleet.changes[0]?.id, recommendation };
  if (spec.fix === 'approval') return { ...common, state: 'alreadyOpen', version: 'v1', reason: 'WaitingForApproval', message: 'The fix waits until somebody approves it, because a policy requires that', change: fleet.changes[0]?.id };
  const message = `The container app reached its memory limit of ${Math.round(gib * 1024)}Mi three times.`;
  return { ...common, state: 'ready', version: 'v1', reason: 'OOMKilled', message: spec.fix === 'ended' ? `An earlier request for a fix ended: The policies of the workload changed. ${message}` : message };
}

function alertDetail(made: Made, context: MockContext): Schemas['AlertDetail'] {
  const { alert, spec } = made;
  const { ago } = context;
  const count = Math.min(alert.signalCount, 100);
  const pods: Record<string, string> = alert.workload ? { namespace: alert.workload.namespace, pod: `${alert.workload.name}-7c9f8d6b5-x2x4z` } : { job: 'probe' };
  return {
    ...alert,
    description: alert.workload ? 'The kernel stopped a container because it needed more memory than its limit.' : undefined,
    signals: Array.from({ length: count }, (_, i) => ({
      fingerprint: `${alert.id}-${i}`,
      state: i === 2 ? 'resolved' : alert.state,
      severity: alert.severity,
      title: count > 1 ? `${spec.title.slice(0, 80)} (${i + 1})` : spec.title,
      description: i === 0 && spec.title.includes(HOSTILE) ? HOSTILE : 'Memory of the container is at its limit.',
      labels: { alertname: 'ContainerOutOfMemory', ...(alert.cluster && { cluster: alert.cluster }), ...pods, severity: alert.severity },
      sourceURL: i === 1 ? 'javascript:alert(1)' : 'https://prometheus.example.com/graph?g0.expr=up',
      startsAt: startOf(made, ago),
      ...((alert.endedAt || i === 2) && { endsAt: alert.endedAt ?? ago(0.1) }),
      lastSeenAt: alert.lastSeenAt,
      seenCount: 4,
    })),
    messages:
      alert.severity === 'critical'
        ? [
            { integration: 'incidentio-alerts', state: 'sent', at: alert.openedAt },
            { integration: 'slack', destination: 'C0EXAMPLE1', state: 'sent', at: alert.openedAt },
            { integration: 'teams', state: 'failed', at: ago(spec.opened / 2), ...(context.scenario.caller.role === 'admin' && { error: 'The webhook answered with status 404' }) },
          ]
        : [],
    proposedFix: fixOf(made, context),
  };
}

const hoursAfter = (time: string, hours: number) => new Date(Date.parse(time) + hours * HOUR).toISOString();

const change = (cluster: string, id: string, at: string, more: Omit<Schemas['ClusterChange'], 'id' | 'cluster' | 'at' | 'count'> & { count?: number }): Schemas['ClusterChange'] => ({ id: `cc_${id}`, cluster, at, count: 1, ...more });

/** Changes of a workload around a time, the newest first. */
function changesNear(w: Schemas['WorkloadIdentity'], time: string, id: string): Schemas['ClusterChange'][] {
  const { cluster, namespace, kind, name } = w;
  const object = { group: w.group, kind, namespace, name };
  const container = 'spec.template.spec.containers[name=app]';
  return [
    change(cluster, `${id}-1`, hoursAfter(time, -0.05), { type: 'kubernetesEvent', object: { kind: 'Pod', namespace, name: `${name}-7c9f8d6b5-x2x4z` }, workload: w, reason: 'BackOff', message: 'Back-off restarting failed container app', count: 6 }),
    change(cluster, `${id}-2`, hoursAfter(time, -0.19), {
      type: 'rollout',
      object,
      workload: w,
      revision: '42',
      manager: 'argocd-controller',
      fields: [
        { path: `${container}.image`, before: `registry.example.com/${name}:2.14.3`, after: `registry.example.com/${name}:2.15.0` },
        { path: `${container}.env[name=CACHE_SIZE].value`, withheld: true },
      ],
    }),
    change(cluster, `${id}-3`, hoursAfter(time, -0.8), { type: 'config', object: { kind: 'ConfigMap', namespace, name: `${name}-settings` }, workload: w, manager: 'argocd-controller', fields: [{ path: 'data.workers', before: '8', after: '32' }] }),
    change(cluster, `${id}-4`, hoursAfter(time, -1.6), { type: 'node', object: { kind: 'Node', name: 'node-3' }, reason: 'NodeNotReady', message: 'The node did not answer for 40 seconds' }),
  ];
}

function usageOf(openedAt: string, now: number, gib: number): Schemas['EvidenceUsage'][] {
  const random = randomNumbers(5);
  const start = Date.parse(openedAt);
  const points = Array.from({ length: 61 }, (_, i) => (i - 30) * 2).filter((minute) => start + minute * 60_000 <= now);
  const at = (minute: number) => new Date(start + minute * 60_000).toISOString();
  // From the new version on the memory grows until the container is stopped, again and again.
  const share = (minute: number) => (minute < -11 ? 0.55 : 0.55 + 0.45 * (((minute + 11) % 12) / 11));
  return [
    {
      container: 'app',
      memory: points.map((minute) => ({ at: at(minute), ...(minute !== -40 && { value: +(gib * Math.min(1, share(minute) + random() * 0.03)).toFixed(3) }) })),
      cpu: points.map((minute) => ({ at: at(minute), value: +(0.4 + random() * 0.2).toFixed(3) })),
      restarts: [{ at: at(-60) }, { at: at(points[points.length - 1]), value: 3 }],
    },
  ];
}

function promotionOf(id: string, cluster: string, w: Schemas['WorkloadIdentity'], at: string, phase = 'Succeeded'): Schemas['Promotion'] {
  return {
    id: `prm_${id}`,
    cluster,
    project: w.name,
    stage: 'production',
    name: `production.${id}`,
    phase,
    ...(phase === 'Failed' && { message: 'The pull request was closed' }),
    freight: { name: 'f3a9c1d27be4', alias: 'brisk-otter', images: (cluster === 'prod-east' ? [''] : ['', '-worker', '-migrations']).map((part) => ({ repository: `registry.example.com/${w.name}${part}`, tag: '2.15.0' })) },
    createdAt: at,
    startedAt: at,
    finishedAt: hoursAfter(at, 0.02),
    workloads: [w],
  };
}

/** `openedAt` stays when an alert fires again. */
const startOf = ({ alert, spec }: Pick<Made, 'alert' | 'spec'>, ago: MockContext['ago']) => (alert.generation > 1 ? ago(spec.opened / 2) : alert.openedAt);

function evidence({ alert, spec, workload }: Made, { fleet, ago }: MockContext): Schemas['AlertEvidence'] {
  const { generation } = alert;
  const openedAt = startOf({ alert, spec }, ago);
  const startsAt = openedAt;
  const w = alert.workload;
  if (!w || !workload) {
    const none = { status: 'noWorkload' as const };
    return { generation, startsAt, complete: true, cause: { confidence: 'unknown', summary: "The alert isn't about a workload that Sartor knows, so it didn't look for a cause", reasons: [], missing: [] }, changes: { ...none, items: [] }, usage: { ...none, containers: [] }, sizing: { ...none, containers: [] }, sartorChanges: { ...none, items: [] }, promotions: { ...none, items: [] }, logs: none };
  }
  if (spec.evidence === 'pending') {
    const none = { status: 'pending' as const };
    return { generation, startsAt, complete: false, cause: { confidence: 'unknown', summary: 'Sartor is still looking for a cause', reasons: [], missing: ['Changes in the cluster: not read yet', 'Usage and restarts: not read yet'] }, changes: { ...none, items: [] }, usage: { ...none, containers: [] }, sizing: { ...none, containers: [] }, sartorChanges: { status: 'ready', items: [] }, promotions: { status: 'off', items: [] }, logs: none };
  }
  const { cores, gib } = sizeOf(workload);
  const collectedAt = ago(0.1);
  const sizing: Schemas['SizingEvidence'] = { status: 'ready', collectedAt, containers: [{ container: 'app', current: { requests: resources(cores, gib * 0.75), limits: resources(cores * 2, gib) }, recommended: { requests: resources(cores, gib), limits: resources(cores * 2, gib * 1.5) }, signals: { name: 'app', oomKills: 3, restarts: 3 } }] };
  const mine = fleet.changes.filter((c) => c.workload.cluster === w.cluster && c.workload.name === w.name && c.rolledOutAt && c.rolledOutAt < openedAt).slice(0, 5);
  const sartorChanges: Schemas['SartorChangeEvidence'] = { status: 'ready', collectedAt, items: mine };
  if (spec.evidence === 'unavailable') {
    const none = { status: 'unavailable' as const, message: 'Prometheus did not answer' };
    return { generation, startsAt, complete: true, cause: { confidence: 'unknown', summary: 'Sartor found nothing that explains it', reasons: [], missing: ['Changes in the cluster: The agent has version 0.4.0, and recording needs 0.5.0', 'Usage and restarts: Prometheus did not answer'] }, changes: { status: 'agentTooOld', message: 'The agent has version 0.4.0, and recording needs 0.5.0', items: [] }, usage: { ...none, containers: [] }, sizing, sartorChanges, promotions: { status: 'off', items: [] }, logs: { status: 'gone', message: 'The pod was deleted' } };
  }
  const changes = changesNear(w, openedAt, alert.id);
  const partial = spec.evidence === 'partial';
  return {
    generation,
    startsAt,
    complete: true,
    cause: partial
      ? { confidence: 'possible', kind: 'settings', change: changes[2].id, summary: `ConfigMap ${w.name}-settings was changed (data.workers) 48 minutes before the alert`, reasons: ['Nothing else shows that the alert comes from it'], missing: ['Changes in the cluster: The agent was away for a part of the 2 hours', 'Usage and restarts: Prometheus answered with status 403'] }
      : { confidence: 'likely', kind: 'rollout', change: changes[1].id, summary: `Deployment ${w.name} was rolled out (image of app registry.example.com/${w.name}:2.14.3 → registry.example.com/${w.name}:2.15.0) 11 minutes before the alert`, reasons: ['Containers fail again and again, first seen 3 minutes before the alert: Back-off restarting failed container app', 'Containers were restarted at least 3 times around the alert'], missing: [] },
    changes: partial
      ? { status: 'partial', message: 'The agent was away for a part of the 2 hours', collectedAt, items: changes.slice(2), gaps: [{ cluster: w.cluster, from: hoursAfter(openedAt, -0.6), reason: 'agentAway' }, { cluster: w.cluster, from: hoursAfter(openedAt, -2), to: hoursAfter(openedAt, -1.5), reason: 'forbidden', types: ['node'] }] }
      : { status: 'ready', collectedAt, items: changes },
    usage: partial ? { status: 'notAllowed', message: 'Prometheus answered with status 403', containers: [] } : { status: 'ready', collectedAt, containers: usageOf(openedAt, fleet.now, gib) },
    sizing,
    sartorChanges,
    promotions: w.cluster === 'prod-east' ? { status: 'ready', collectedAt, items: [promotionOf(alert.id, w.cluster, w, hoursAfter(openedAt, -0.25))] } : { status: 'off', items: [] },
    logs: partial ? { status: 'notRecorded', message: 'The agent was not running' } : { status: 'ready', collectedAt, lines: 42, expiresAt: hoursAfter(openedAt, 168) },
  };
}

function logs({ alert, spec }: Made, { scenario, ago }: MockContext): object {
  if (scenario.caller.role === 'viewer') return problem(403, 'forbidden', 'Reading logs needs another role than viewer');
  if (spec.evidence || !alert.workload) return { status: spec.evidence === 'pending' ? 'pending' : alert.workload ? 'notRecorded' : 'noWorkload', items: [] } satisfies Schemas['AlertLogs'];
  const line = (i: number, text: string) => ({ time: hoursAfter(alert.openedAt, (i - 42) / 1800), text });
  const pod = `${alert.workload.name}-7c9f8d6b5-x2x4z`;
  return {
    status: 'ready',
    items: [
      {
        pod,
        container: 'app',
        previous: true,
        source: 'agent',
        lines: [
          ...Array.from({ length: 36 }, (_, i) => line(i, `level=info msg="order stored" order=${4000 + i} took=${12 + (i % 7)}ms`)),
          line(36, 'level=warn msg="cache is larger than expected" size=1.9GiB'),
          line(37, 'level=info msg="login" password=[removed]'),
          line(38, HOSTILE),
          line(39, 'level=error msg="could not allocate 64MiB"'),
        ],
        truncated: true,
        redacted: 1,
        readAt: ago(0.2),
        expiresAt: ago(-160),
      },
      { pod, container: 'app', previous: false, source: 'agent', lines: [line(43, 'level=info msg="started" version=2.15.0')], truncated: false, redacted: 0, readAt: ago(0.2), expiresAt: ago(-160) },
      { pod, container: 'proxy', previous: false, source: 'agent', lines: [], truncated: false, redacted: 0, readAt: ago(0.2), expiresAt: ago(-160) },
    ],
  } satisfies Schemas['AlertLogs'];
}

function proposeFix(made: Made, context: MockContext): object {
  const { scenario, body, fleet, ago } = context;
  if (scenario.caller.role === 'viewer') return problem(403, 'forbidden', 'This needs the role operator');
  const fix = fixOf(made, context);
  if (fix.state !== 'ready') return problem(409, 'fix_not_possible', 'There is no fix to send');
  if ((body as { version?: string } | undefined)?.version !== fix.version) return problem(409, 'fix_changed', 'The fix is another one by now');
  const [example] = fleet.changes;
  return Response.json({ ...example, workload: identity(made.workload!), phase: 'opened', createdAt: ago(0) } satisfies Schemas['Change'], { status: 202 });
}

function incidents(context: MockContext): Schemas['IncidentList'] {
  const { scenario, query, ago } = context;
  const make = (i: number, receiver: string, title: string, severity: Schemas['AlertSeverity'], state: Schemas['IncidentState'], began: number, ended?: number): Schemas['Incident'] => {
    const restricted = state === 'unknown';
    return { id: `inc_${i}`, receiver, externalId: restricted ? undefined : `INC-${120 - i}`, state, severity, title, restricted, sourceURL: `https://${receiver}.example.com/incidents/${i}`, startedAt: ago(began), ...(ended !== undefined && { endedAt: ago(ended) }), lastSeenAt: ago(ended ?? 0.5) };
  };
  const all = scenario.empty || scenario.caller.clusters
    ? []
    : [
        { ...make(1, 'incident-io', 'Payments fail for some customers', 'critical', 'firing', 0.4), alertId: 'alr_0' },
        make(2, 'pagerduty', 'Search is slow', 'warning', 'firing', 3),
        make(3, 'incident-io', 'Private incident', 'unknown', 'unknown', 20),
        make(4, 'pagerduty', `Checkout was down ${HOSTILE}`, 'critical', 'resolved', 30, 28.5),
        make(5, 'incident-io', 'Late payouts', 'warning', 'resolved', 200, 190),
      ];
  const items = all.filter((i) => oneOf(query.getAll('state'), i.state) && inTime(context, i.startedAt, i.endedAt));
  return { total: items.length, ...pageOf(context, items) };
}

function routes({ scenario, ago }: MockContext): Schemas['AlertRoute'][] {
  if (scenario.empty) return [];
  const common = { enabled: true, continue: false, revision: 2, createdAt: ago(600), updatedAt: ago(40), createdBy: ACTOR, updatedBy: ACTOR };
  return [
    { ...common, name: 'payments-on-call', description: 'The people who are on call for payments', position: 10, match: { namespaces: ['payments'], severities: ['critical'] }, destinations: [{ integration: 'slack', channel: 'C0EXAMPLE1' }, { integration: 'teams' }], fallback: { integration: 'slack' }, continue: true },
    { ...common, name: 'staging-is-quiet', position: 20, match: { clusters: ['staging'] }, destinations: [] },
    { ...common, name: 'load-test', position: 25, enabled: false, match: { labels: { team: 'performance' } }, destinations: [{ integration: 'slack', channel: 'C0EXAMPLE2' }] },
    { ...common, name: 'everything-urgent', position: 30, match: { severities: ['critical', 'warning'] }, destinations: [{ integration: 'slack' }] },
  ];
}

/** Of a route that the caller may use. */
const ofRoute = (answer: (route: Schemas['AlertRoute'], context: MockContext) => object) => (context: MockContext) => {
  const route = routes(context).find((r) => r.name === context.params.route);
  return route ? answer(route, context) : problem(404, 'not_found', 'There is no such route');
};

const forAll = (answer: (context: MockContext) => object) => (context: MockContext) => (context.scenario.caller.clusters ? problem(403, 'forbidden', 'This is only for keys for all clusters') : answer(context));
const forAdmins = (answer: (context: MockContext) => object) => forAll((context) => (context.scenario.caller.role === 'admin' ? answer(context) : problem(403, 'forbidden', 'This needs the role admin')));

function saveRoute(context: MockContext): object {
  const { params, body, ago } = context;
  const old = routes(context).find((r) => r.name === params.route);
  const input = body as Schemas['AlertRouteInput'];
  return { ...input, enabled: input.enabled ?? true, continue: input.continue ?? false, match: input.match ?? {}, name: params.route, revision: (old?.revision ?? 0) + 1, createdAt: old?.createdAt ?? ago(0), updatedAt: ago(0), createdBy: old?.createdBy ?? ACTOR, updatedBy: ACTOR } satisfies Schemas['AlertRoute'];
}

const message = (route: Schemas['AlertRoute'], { integration, channel }: Schemas['MessageDestination'], i: number, { ago }: MockContext): Schemas['Message'] => ({
  id: `msg_${route.name}_${i}`,
  integration,
  destination: channel,
  title: `Test of the route ${route.name}`,
  state: integration === 'teams' ? 'failed' : 'sent',
  attempts: 1,
  createdAt: ago(0),
  finishedAt: ago(0),
  ...(integration === 'teams' && { error: 'The webhook answered with status 404' }),
});

const waiting = ({ id, integration, destination, title, createdAt }: Schemas['Message']): Schemas['Message'] => ({ id, integration, destination, title, createdAt, state: 'pending', attempts: 0 });

const CHANGES_EVERY = 31;

/** What the agents recorded in 30 days. Of prod-west there is nothing since its agent is away. */
function clusterChanges(context: MockContext): Schemas['ClusterChangeList'] {
  const { fleet, query, ago, scenario } = context;
  const inCluster = picked(context);
  const types = query.getAll('type');
  const mine = fleet.workloads.filter((w) => inCluster(w.cluster) && isAbout(context, w));
  const items = mine
    .flatMap((w, i) => [0.3, 6.5 + (i % 5), 24 + CHANGES_EVERY * 2, 24 + CHANGES_EVERY * 9].flatMap((hours) => changesNear(identity(w), ago(hours), `${w.cluster}-${w.name}-${hours}`)))
    .filter((c) => (c.cluster !== 'prod-west' || c.at < ago(5)) && oneOf(types, c.type) && inTime(context, c.at, c.at))
    .sort((a, b) => (a.at < b.at ? 1 : -1));
  const gaps = scenario.clusters.filter(inCluster).flatMap((cluster): Schemas['RecorderGap'][] => [
    ...(cluster === 'prod-west' ? [{ cluster, from: ago(5), reason: 'agentAway' }] : []),
    ...(cluster === 'prod-east' ? [{ cluster, from: ago(15), to: ago(12), reason: 'bufferFull', ...(!scenario.namespaces && { dropped: 180 }) }, { cluster, from: ago(100), to: ago(90), reason: 'forbidden', types: ['node' as const] }] : []),
    ...(cluster === 'staging' ? [{ cluster, to: ago(80), reason: 'agentTooOld' }] : []),
  ]);
  return { ...pageOf(context, items), gaps: gaps.filter((g) => (!g.types || g.types.some((t) => oneOf(types, t))) && inTime(context, g.from ?? '0', g.to)) };
}

const hasKargo = ({ cluster, kind }: Schemas['Workload']) => ['prod-east', 'example-cluster-1'].includes(cluster) && kind === 'Deployment';

function promotions(context: MockContext): Schemas['PromotionList'] {
  const { fleet, ago } = context;
  const inCluster = picked(context);
  const items = fleet.workloads
    .filter((w) => hasKargo(w) && inCluster(w.cluster) && isAbout(context, w))
    .flatMap((w) => [promotionOf(`${w.name}-2`, w.cluster, identity(w), ago(0.55)), promotionOf(`${w.name}-1`, w.cluster, identity(w), ago(70), 'Failed')])
    .filter((p) => inTime(context, p.createdAt, p.createdAt))
    .sort((a, b) => (a.createdAt < b.createdAt ? 1 : -1));
  return pageOf(context, items);
}

function promotionStages(context: MockContext): Schemas['PromotionStageList'] {
  const { fleet, ago } = context;
  const inCluster = picked(context);
  const items = fleet.workloads
    .filter((w) => hasKargo(w) && inCluster(w.cluster) && isAbout(context, w))
    .map((w): Schemas['PromotionStage'] => {
      const last = promotionOf(`${w.name}-2`, w.cluster, identity(w), ago(0.55));
      return { cluster: w.cluster, project: w.name, name: 'production', health: 'Healthy', freight: last.freight, lastPromotion: last, writesTo: [{ repository: REPOSITORY, branch: 'main', path: `apps/${w.name}/values.yaml` }], workloads: [identity(w)] };
    });
  return pageOf(context, items);
}

/** Everything here is kept in the database, and the release before has none of it. */
const kept = (route: MockRoute): MockRoute => ({
  ...route,
  answer: (context) => {
    if (context.scenario.previous) return new Response('404 page not found', { status: 404, headers: { 'content-type': 'text/plain' } });
    return context.scenario.database === 'none' ? problem(501, 'database_required', 'This needs a server with a database') : route.answer(context);
  },
});

const ofAlert = (answer: (made: Made, context: MockContext) => object) => (context: MockContext) => {
  const made = makeAlerts(context).find(({ alert }) => alert.id === context.params.alert);
  return made ? answer(made, context) : problem(404, 'not_found', 'There is no such alert');
};

export const alertsRoutes: MockRoute[] = [
  { path: '/alerts', answer: alertList },
  { path: '/alerts/:alert', answer: ofAlert(alertDetail) },
  { path: '/alerts/:alert/evidence', answer: ofAlert(evidence) },
  { path: '/alerts/:alert/logs', answer: ofAlert(logs) },
  { method: 'POST', path: '/alerts/:alert/fix', answer: ofAlert(proposeFix) },
  { path: '/incidents', answer: incidents },
  { path: '/alert-routes', answer: forAll((context) => ({ items: routes(context) }) satisfies Schemas['AlertRouteList']) },
  { path: '/alert-routes/:route', answer: forAll(ofRoute((route) => route)) },
  { method: 'PUT', path: '/alert-routes/:route', answer: forAdmins(saveRoute) },
  { method: 'DELETE', path: '/alert-routes/:route', answer: forAdmins(ofRoute(() => new Response(null, { status: 204 }))) },
  { method: 'POST', path: '/alert-routes/:route/test', answer: forAdmins(ofRoute((route, context) => ({ items: route.destinations.map((d, i) => waiting(message(route, d, i, context))) }))) },
  { path: '/messages', answer: forAdmins((context) => ({ items: routes(context).flatMap((route) => route.destinations.map((d, i) => message(route, d, i, context))) }) satisfies Schemas['MessageList']) },
  { path: '/cluster-changes', answer: clusterChanges },
  { path: '/promotions', answer: promotions },
  { path: '/promotion-stages', answer: promotionStages },
].map(kept);
