import { describe, expect, test } from 'bun:test';
import { comingWorkloads } from './coming';
import { isComing } from './effective';
import { agent, cluster, effectiveSettings, policy } from './v2/testFixtures';

const NOW = Date.parse('2026-03-01T12:00:00Z');
const at = '2026-03-01T11:58:00Z';
const problem = (code: string) => ({ code, message: '', count: 1, firstAt: at, lastAt: at });

describe('workloads that are still added', () => {
  const clusters = [cluster('example-east', { lastAnalysis: at }), cluster('example-west', { agent: agent('disconnected') })];

  test('at least those of the largest policy that is on', () => {
    const policies = [policy('all', { matching: 1500 }), policy('some', { matching: 900 }), policy('off', { matching: 9000, enabled: false }), policy('unknown')];
    expect(comingWorkloads(policies, clusters, 400, NOW)).toBe(1100);
    expect(comingWorkloads(policies, clusters, 1600, NOW)).toBe(0);
    expect(comingWorkloads([], clusters, 0, NOW)).toBe(0);
  });

  test('none when they may never come', () => {
    const policies = [policy('all', { matching: 10 })];
    for (const code of ['controllerRunning', 'controllerUnknown'])
      expect(comingWorkloads(policies, [...clusters, cluster('old', { agent: agent('connected', { problems: [problem(code)] }) })], 0, NOW)).toBe(0);
    expect(comingWorkloads(policies, [cluster('example-east', { lastAnalysis: '2026-03-01T09:00:00Z' })], 0, NOW)).toBe(0);
    expect(comingWorkloads(policies, [cluster('example-east')], 0, NOW)).toBe(0);
  });

  test('one workload that a policy selects', () => {
    const policies = [{ name: 'all', priority: 1, enabled: true }] as never;
    const blocked = (code: string) => ({ enabled: false, applyWith: 'pullRequest' as const, blockedBy: [{ code, message: '' }] });
    expect(isComing(effectiveSettings({ policies, writes: blocked('noFile') }))).toBe(true);
    expect(isComing(effectiveSettings({ policies, writes: blocked('controllerRunning') }))).toBe(false);
    expect(isComing(effectiveSettings({ writes: blocked('noTailoring') }))).toBe(false);
    expect(isComing(effectiveSettings({ policies, tailoring: { namespace: 'a', name: 'b' } as never }))).toBe(false);
  });
});
