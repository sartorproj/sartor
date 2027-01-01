import { describe, expect, test } from 'bun:test';
import { nextStep, startSentence, startSteps, type StartFacts } from './startSteps';
import type { Schemas } from '@/lib/v2/client';
import { agent, cluster, serverInfo } from '@/lib/v2/testFixtures';

const RECOMMENDS = [{ feature: 'gitWriteback', reason: 'off' }];
const ADMIN = { role: 'admin', authenticated: true };
const local = (over: Partial<Schemas['Cluster']> = {}) => cluster('local', { own: true, workloads: 0, agent: agent('connected', { metrics: { source: 'central', configured: 'auto', label: 'local' } }), ...over });
const totals = (workloads: number, analyzed: number) => ({ workloads, analyzed }) as Schemas['ClusterDiscovery']['totals'];
const ready = (workloads: number, analyzed: number, over: Partial<Schemas['ClusterDiscovery']> = {}): Schemas['ClusterDiscovery'] => ({ cluster: 'local', state: 'ready', totals: totals(workloads, analyzed), ...over });
const settings = (over: Partial<Schemas['Settings']> = {}): Schemas['Settings'] => ({
  name: 'default',
  metricsSource: { type: 'prometheus', url: 'http://prometheus:9090', connected: false },
  gitProvider: { type: 'github', connected: false },
  argoCD: { enabled: false },
  flux: { enabled: false },
  openCost: { enabled: false },
  ...over,
});

const start = (over: Partial<StartFacts> = {}) => {
  const steps = startSteps({ info: serverInfo({ missing: RECOMMENDS }), clusters: [local()], scans: [ready(15, 1)], settings: settings(), ...over });
  return { steps, next: nextStep(steps), states: Object.fromEntries(steps.map((s) => [s.id, s.state])), sentence: startSentence(steps) };
};

describe('the first start', () => {
  test('as Helm installs it: a scan proves the metrics, though the settings only say that they are not connected', () => {
    const { states, next, sentence } = start();
    expect(states).toEqual({ metrics: 'done', workloads: 'next', git: 'later', clusters: 'later' });
    expect(next?.text).toContain('Sartor found 15. For 1 there is enough usage to say what it needs.');
    expect(next?.link?.to).toBe('/discovery');
    expect(sentence).toBe('Sartor works. Choose what it follows.');
  });

  test('an admin chooses the workloads', () => {
    const { next, steps } = start({ info: serverInfo({ missing: RECOMMENDS, caller: ADMIN }) });
    expect(next?.link?.to).toBe('/new-policy');
    expect(steps.at(-1)?.link?.to).toBe('/new-cluster');
  });

  test('right after the installation nothing is wrong and nothing has to be done', () => {
    for (const scans of [undefined, [{ cluster: 'local', state: 'pending' } as Schemas['ClusterDiscovery']]]) {
      const { states, next, sentence } = start({ scans });
      expect([states.metrics, states.workloads, next]).toEqual(['running', 'running', undefined]);
      expect(sentence).toContain('is starting');
    }
  });

  test('without an Atelier the address of the metrics comes first', () => {
    const { states, next } = start({ settings: null, scans: [] });
    expect(states).toMatchObject({ metrics: 'next', workloads: 'waiting', git: 'waiting' });
    expect(next?.run?.commands[0]).toContain('--set metrics.url=');
  });

  test('metrics that fail are a problem, whoever says so', () => {
    const message = 'no such host';
    const said = start({ settings: settings({ metricsSource: { type: 'prometheus', url: 'x', connected: false, message } }) });
    const seen = start({ clusters: [local({ agent: agent('connected', { metrics: { source: 'central', configured: 'auto', label: 'local', error: message } }) })] });
    const scanned = start({ scans: [{ cluster: 'local', state: 'failed', failedAt: '2026-12-31T15:22:24Z', message: `metrics source of the Atelier: ${message}` }] });
    const before = start({ scans: [ready(14, 13, { failedAt: '2026-12-31T15:22:24Z', message: `metrics source of the Atelier: ${message}` })] });
    for (const { next, states } of [said, seen, scanned, before]) {
      expect(next).toMatchObject({ id: 'metrics', state: 'problem' });
      expect(next?.text).toContain(message);
      expect(states.workloads).toBe('waiting');
    }
  });

  test('one cluster that the metrics know nothing about does not stop the others', () => {
    const south = cluster('south', { workloads: 0, agent: agent('connected', { metrics: { source: 'central', configured: 'auto', label: 'south', error: 'no such cluster' } }) });
    const { states, steps, next } = start({ clusters: [south, local()], scans: [ready(14, 13), { cluster: 'south', state: 'failed', message: 'no such cluster' }] });
    expect(states).toMatchObject({ metrics: 'done', workloads: 'next' });
    expect(steps[0]).toMatchObject({ text: "Sartor reads the usage from Prometheus. It doesn't work for every cluster yet.", link: { to: '/clusters' } });
    expect(next?.text).toContain('Sartor found 14');
  });

  test('a scan of a cluster with its own metrics says nothing about those of the Atelier', () => {
    const own = local({ agent: agent('connected', { metrics: { source: 'agent', configured: 'auto', label: 'local' } }) });
    expect(start({ clusters: [own] }).states.metrics).toBe('running');
  });

  test('a scan that failed, and one that found nothing', () => {
    expect(start({ settings: settings({ metricsSource: { type: 'prometheus', url: 'x', connected: true } }), scans: [{ cluster: 'local', state: 'failed', message: 'timeout' } as Schemas['ClusterDiscovery']] }).next?.text).toContain('timeout');
    expect(start({ scans: [ready(0, 0)] }).next?.text).toContain('found no workloads');
  });

  test('without the search and without a database there are other ways', () => {
    const off = start({ info: serverInfo({ missing: [{ feature: 'discovery', reason: 'off' }] }), scans: undefined, settings: settings({ metricsSource: { type: 'prometheus', url: 'x', connected: true } }) });
    expect(off.next?.run?.commands[0]).toContain('server.autoDiscover.enabled=true');
    const none = start({ info: serverInfo({ database: 'none', missing: [{ feature: 'agents', reason: 'x' }] }) });
    expect(none.next?.link?.to).toContain('/generator');
    expect(none.states.clusters).toBeUndefined();
  });

  test('pull requests never ask for the token here', () => {
    const git = start().steps.find((s) => s.id === 'git');
    expect(git?.run?.commands).toHaveLength(2);
    expect(git?.run?.commands[0]).toContain('sartor-git');
    expect(git?.run?.note).toContain('never here');
    expect(start({ info: serverInfo(), settings: settings({ gitProvider: { type: 'gitlab', connected: false, reason: 'ConnectionFailed' } }) }).states.git).toBe('problem');
    expect(start({ info: serverInfo(), settings: settings({ gitProvider: { type: 'gitlab', connected: true } }) }).states.git).toBe('done');
  });
});
