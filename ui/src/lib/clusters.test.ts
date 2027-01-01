import { describe, expect, test } from 'bun:test';
import { agentState, collectorNotes, isAway, shellWord, tokenNote, type Agent } from './agent';
import { clusterViews } from './clusters';
import { kindSelector, selectedClusters, tailoringPath, withClusters, workloadPath } from './paths';
import { inClusters, serverState } from './server';
import type { Schemas } from './v2/client';
import { agent, cluster, scanOf, serverInfo, workload } from './v2/testFixtures';

const NOW = Date.parse('2026-01-05T12:00:00Z');
const views = (clusters: Parameters<typeof clusterViews>[0], items: Parameters<typeof scanOf>[0] = []) => clusterViews(clusters, scanOf(items), NOW);

describe('agents', () => {
  test('only agents that are gone make data old', () => {
    const away = (['tooOld', 'unreachable', 'disconnected', 'certificateRevoked', 'certificateExpired', 'waiting', 'connected'] as const).map((s) => isAway(agent(s)));
    expect(away).toEqual([true, true, true, true, true, false, false]);
    expect(isAway(undefined)).toBe(false);
  });

  test('a state of a newer server is shown as sent', () => {
    expect(agentState(agent('paused' as Agent['state']))).toMatchObject({ label: 'paused', tone: 'neutral' });
  });

  test('a token is only mentioned when the agent needs one', () => {
    expect(tokenNote(agent('waiting'), NOW)).toContain('needs a bootstrap token');
    expect(tokenNote(agent('waiting', { tokenExpiresAt: '2026-01-05T12:30:00Z' }), NOW)).toContain('expires in 30 minutes');
    expect(tokenNote(agent('certificateRevoked', { tokenExpiresAt: '2026-01-03T12:00:00Z' }), NOW)).toContain('expired 2 days ago');
    expect(tokenNote(agent('certificateExpired'), NOW)).toContain('needs a bootstrap token');
    for (const state of ['connected', 'disconnected', 'unreachable', 'tooOld'] as const) {
      expect(tokenNote(agent(state, { tokenExpiresAt: '2026-01-05T12:30:00Z' }), NOW)).toBeUndefined();
    }
  });

  test('what an agent cannot read', () => {
    const missingCollectors = [
      { group: 'keda.sh', kind: 'ScaledObject', state: 'forbidden', message: 'denied' },
      { kind: 'Pod', state: 'partial', omitted: 1200 },
      { kind: 'Node', state: 'failed', omitted: 1 },
      { kind: 'Job', state: 'new' },
    ];
    expect(collectorNotes(agent('connected', { missingCollectors }))).toEqual(['ScaledObject.keda.sh: no permission (denied)', 'Pod: 1,200 objects too large', 'Node: reading failed, 1 too large', 'Job: new']);
  });

  test('names are safe to paste into a shell', () => {
    expect(['eu-1', 'a b', "it's", '$(x)', '--help', ''].map(shellWord)).toEqual(['eu-1', "'a b'", `'it'\\''s'`, "'$(x)'", "'--help'", "''"]);
  });
});

describe('clusterViews', () => {
  test('problems come first, then those that wait, then by name', () => {
    const list = [
      cluster('b-fine', { agent: agent('connected') }),
      cluster('a-fine', { agent: agent('connected') }),
      cluster('waiting', { agent: agent('waiting') }),
      cluster('gone', { agent: agent('disconnected') }),
      cluster('revoked', { agent: agent('certificateRevoked') }),
      cluster('no-agent'),
    ];
    expect(views(list).map((c) => c.name)).toEqual(['revoked', 'gone', 'waiting', 'no-agent', 'a-fine', 'b-fine']);
    expect(views(list).filter((c) => c.problem).map((c) => c.name)).toEqual(['revoked', 'gone']);
  });

  test('counts only the workloads of the cluster', () => {
    const [east, west] = views(
      [cluster('example-east', { openPullRequests: 1 }), cluster('example-west')],
      [workload(), workload({ name: 'b' }), workload({ cluster: 'example-west', analyzed: { status: 'False', reason: 'NoData' } }), workload({ cluster: 'example-west', name: 'c', targetFound: false, savings: { included: false, excludedReason: 'targetNotFound' } })],
    ).sort((a, b) => a.name.localeCompare(b.name));
    expect(east).toMatchObject({ openPRs: 1, failing: 0, gone: 0, problem: false });
    expect(east.totals?.cpu.netCores).toBe(2);
    expect(west).toMatchObject({ openPRs: 0, failing: 1, gone: 1, problem: true });
    expect(west.totals?.cpu.netCores).toBe(1);
  });

  test('takes the savings of the server, and knows none for a cluster it leaves out', () => {
    const amounts = { cpu: { reclaimableCores: 9, increaseCores: 0, netCores: 9 }, memory: { reclaimableGiB: 0, increaseGiB: 0, netGiB: 0 } };
    const savings = { totals: amounts, byCluster: [{ cluster: 'example-east', ...amounts }], byNamespace: [], tailorings: [] } as unknown as Schemas['Savings'];
    const [east, west] = clusterViews([cluster('example-east'), cluster('example-west')], scanOf([workload(), workload({ cluster: 'example-west' })]), NOW, savings).sort((a, b) => a.name.localeCompare(b.name));
    expect([east.totals?.cpu.netCores, west.totals]).toEqual([9, undefined]);
  });

  test('a cluster is silent when nothing ever came from it, or nothing for more than a week', () => {
    const silent = (over: Parameters<typeof cluster>[1], ...items: ReturnType<typeof workload>[]) => views([cluster('north', over)], items.map((w) => ({ ...w, cluster: 'north' })))[0].silent;
    expect(silent({})).toBe('never');
    expect(clusterViews([cluster('north')], scanOf([]), NOW, undefined, true)[0].silent).toBeUndefined();
    expect(silent({ lastAnalysis: '2025-12-20T12:00:00Z' })).toBe('stopped');
    expect(silent({ lastAnalysis: '2025-12-29T12:00:00Z' })).toBeUndefined();
    // It comes back, or an analysis is planned although the last one is old.
    expect(silent({ lastAnalysis: '2026-01-05T11:00:00Z' })).toBeUndefined();
    expect(silent({ lastAnalysis: '2025-12-20T12:00:00Z' }, workload({ nextAnalysis: '2026-01-06T12:00:00Z' }))).toBeUndefined();
    // An agent says itself how it is, a paused workload isn't analyzed on purpose, and the own cluster has the server.
    expect(silent({ agent: agent('connected') })).toBeUndefined();
    expect(silent({ lastAnalysis: '2025-12-20T12:00:00Z' }, workload({ paused: true }))).toBeUndefined();
    expect(silent({ own: true })).toBeUndefined();
  });

  test('flags a metrics error on an agent as a problem', () => {
    const [c] = views([cluster('north', { agent: agent('connected', { metrics: { source: 'agent', configured: 'auto', label: 'north', error: 'timeout' } }) })]);
    expect(c.problem).toBe(true);
  });

  test('is overdue only when every planned analysis is, by more than an hour', () => {
    const at = (nextAnalysis: string, paused = false) => workload({ name: nextAnalysis, nextAnalysis, paused });
    const late = (...items: ReturnType<typeof workload>[]) => views([cluster('example-east')], items)[0].lateSince?.toISOString();
    expect(late(at('2026-01-05T09:00:00Z'), at('2026-01-05T10:00:00Z'))).toBe('2026-01-05T10:00:00.000Z');
    expect(late(at('2026-01-05T09:00:00Z'), at('2026-01-05T11:30:00Z'))).toBeUndefined();
    expect(late(at('2026-01-05T09:00:00Z', true))).toBeUndefined();
    expect(late(workload())).toBeUndefined();
  });

  test('without the workloads the savings are unknown, not zero', () => {
    expect(clusterViews([cluster('example-east')], undefined, NOW)[0].totals).toBeUndefined();
    expect(clusterViews([], undefined, NOW)).toEqual([]);
  });
});

describe('the server state', () => {
  test('clusters are named from two on', () => {
    expect(serverState(serverInfo()).showClusters).toBe(false);
    expect(serverState(serverInfo(), { items: [cluster('a')] }).showClusters).toBe(false);
    expect(serverState(serverInfo(), { items: [cluster('a'), cluster('b')] }).showClusters).toBe(true);
  });

  test('missing agents are only claimed when the server says so', () => {
    expect(serverState(serverInfo(), { items: [], agentsUnavailable: true }).agentsUnavailable).toBe(true);
    expect(serverState(serverInfo(), { items: [] }).agentsUnavailable).toBe(false);
  });
});

describe('addresses', () => {
  const ref = { cluster: 'eu/1', namespace: 'apps', kind: 'Deployment', group: 'apps', name: 'a b' };

  test('of workloads and Tailorings', () => {
    expect(workloadPath(ref)).toBe('/clusters/eu%2F1/namespaces/apps/workloads/Deployment/a%20b');
    expect(workloadPath({ ...ref, component: 'x&y' })).toEndWith('?component=x%26y');
    expect(kindSelector({ kind: 'Cluster', group: 'postgresql.cnpg.io' })).toBe('Cluster.postgresql.cnpg.io');
    expect(tailoringPath('apps', 'a')).toBe('/tailorings/apps/a');
    expect(tailoringPath('apps', 'a', 'eu/1')).toBe('/clusters/eu%2F1/tailorings/apps/a');
  });

  test('keep the picked clusters', () => {
    expect(selectedClusters(new URLSearchParams('cluster=a&cluster=b,a,&cluster= '))).toEqual(['a', 'b']);
    expect(withClusters('/x?component=c&cluster=old', ['a b'])).toBe('/x?component=c&cluster=a+b');
    expect(withClusters('/x', [])).toBe('/x');
    expect([inClusters([], 'a'), inClusters(['a'], 'a'), inClusters(['b'], 'a')]).toEqual([true, true, false]);
  });
});
