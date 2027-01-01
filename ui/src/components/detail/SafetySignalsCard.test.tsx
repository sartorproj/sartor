import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { SafetySignalsCard } from './SafetySignalsCard';
import { SizingCell, UnderProvisionedCount } from '@/components/TailoringSizing';
import type { Tailoring, TailoringSummary } from '@/lib/api';
import { containerSignals, oomValue, safetyWarnings, sizingSummary, throttlingValue, withProvisioning, type SizingFields } from '@/lib/provisioning';
import { SAFETY_SIGNALS_STATUS } from '@/lib/serverContract.fixtures';
import type { Verdict } from '@/lib/tailoringDetail';

const summary = (overrides: Partial<TailoringSummary> = {}) => ({ name: 'example-api', namespace: 'apps', ...overrides }) as TailoringSummary;
const tailoring = (status: unknown) => ({ status }) as Pick<Tailoring, 'status'>;
const containers = (...names: string[]) => names.map((name) => ({ name }));
const text = (node: React.ReactNode) => renderToStaticMarkup(node).replace(/<[^>]+>/g, ' ').replace(/\s+/g, ' ').trim();

describe('sizingSummary', () => {
  test('an older server has no sizing', () => {
    expect(sizingSummary(summary())).toBeUndefined();
    expect(text(<SizingCell tailoring={summary()} />)).toBe('-');
  });

  test('names the problems', () => {
    const s = sizingSummary(summary({ provisioning: 'underProvisioned', oomKills: 1, maxCpuThrottledPercent: 41 }))!;
    expect(s.badge).toEqual({ label: 'Under-provisioned', tone: 'warn' });
    expect(s.problems).toEqual([{ text: '1 OOM kill', tone: 'bad' }, { text: '41% throttled', tone: 'bad' }]);
    expect(s.unknown).toBeUndefined();
  });

  test('tells no throttling from no CPU limit', () => {
    const cell = (overrides: Partial<TailoringSummary>) => text(<SizingCell tailoring={summary({ provisioning: 'overProvisioned', oomKills: 0, maxCpuThrottledPercent: 0, ...overrides })} />);
    expect(cell({})).toBe('Over-provisioned 0% throttled');
    expect(cell({ noCPULimit: true })).toBe('Over-provisioned no CPU limit');
    expect(cell({ noCPULimit: true, maxCpuThrottledPercent: undefined })).toBe('Over-provisioned no CPU limit');
    expect(cell({ maxCpuThrottledPercent: 41 })).toBe('Over-provisioned 41% throttled');
  });

  test('a value that can be too low is not shown as fine', () => {
    const s = (overrides: Partial<SizingFields>) => sizingSummary({ provisioning: 'ok', oomKills: 0, maxCpuThrottledPercent: 0, signalsUnknown: true, ...overrides })!;
    expect(s({})).toMatchObject({ throttling: undefined, unknown: 'OOM kills or throttling partly unknown' });
    expect(s({ noCPULimit: true })).toMatchObject({ throttling: 'no CPU limit', unknown: 'OOM kills partly unknown' });
    expect(s({ oomKills: undefined, maxCpuThrottledPercent: undefined })).toMatchObject({ throttling: undefined, unknown: 'OOM kills and throttling unknown' });
    expect(s({ oomKills: 2 }).problems).toEqual([{ text: '2 OOM kills', tone: 'bad' }]);
    expect(s({ oomKills: 2, oomKillsAtLeast: true }).problems).toEqual([{ text: 'At least 2 OOM kills', tone: 'bad' }]);
  });

  test('missing signals are called unknown', () => {
    expect(sizingSummary(summary({ provisioning: 'overProvisioned' }))?.unknown).toBe('OOM kills and throttling unknown');
    expect(sizingSummary(summary({ provisioning: 'ok', oomKills: 0 }))?.unknown).toBe('Throttling unknown');
    expect(sizingSummary(summary({ provisioning: 'unknown' }))?.badge).toEqual({ label: 'Unknown', tone: 'neutral' });
  });

  test('a value of a newer server is shown as sent, without a color', () => {
    expect(sizingSummary(summary({ provisioning: 'idle' }))?.badge).toEqual({ label: 'idle', tone: 'neutral' });
  });

  test('counts the under-provisioned Tailorings', () => {
    expect(text(<UnderProvisionedCount tailorings={[summary({ provisioning: 'underProvisioned' }), summary({ provisioning: 'ok' }), summary()]} />)).toBe('1 under-provisioned');
    expect(text(<UnderProvisionedCount tailorings={[summary()]} />)).toBe('');
  });
});

describe('containerSignals', () => {
  test('an older server has no signals', () => {
    expect(containerSignals(tailoring({ lastAnalysis: { containers: containers('app') } }))).toBeUndefined();
    expect(safetyWarnings(undefined)).toEqual([]);
  });

  test('reads the documented response', () => {
    const [app, sidecar] = containerSignals(tailoring(SAFETY_SIGNALS_STATUS))!;
    expect(oomValue(app).text).toBe('2');
    expect(throttlingValue(app)).toMatchObject({ text: '41%', tone: 'bad' });
    expect(app.lastOOMKill?.toISOString()).toBe('2026-12-01T21:04:05.000Z');
    expect(throttlingValue(sidecar)).toMatchObject({ text: 'No CPU limit', tone: 'neutral' });
  });

  test('containers without signals are unknown, also when the server sends none at all', () => {
    const some = containerSignals(tailoring({ lastAnalysis: { containers: containers('app', 'proxy'), signals: [{ name: 'app', oomKills: 0, cpuThrottledPercent: 0 }] } }))!;
    expect(some.map((s) => throttlingValue(s).text)).toEqual(['0%', 'Unknown']);
    const none = containerSignals(tailoring({ provisioning: 'unknown', lastAnalysis: { containers: containers('app') } }))!;
    expect(oomValue(none[0])).toMatchObject({ text: 'Unknown', tone: 'warn' });
  });

  test('a count that is only a minimum is read as one', () => {
    const [s] = containerSignals(tailoring({ lastAnalysis: { signals: [{ name: 'app', oomKills: 3, oomKillsAtLeast: true }] } }))!;
    expect(s.oomKillsAtLeast).toBe(true);
    expect(oomValue(s).text).toBe('At least 3');
  });

  test('malformed numbers are unknown', () => {
    const [s] = containerSignals(tailoring({ lastAnalysis: { signals: [{ name: 'app', oomKills: -1, cpuThrottledPercent: 'x', lastOOMKill: 'x' }] } }))!;
    expect(s).toMatchObject({ oomKills: undefined, throttledPercent: undefined, lastOOMKill: undefined });
  });
});

describe('safetyWarnings', () => {
  const warnings = (...signals: unknown[]) => safetyWarnings(containerSignals(tailoring({ lastAnalysis: { signals } })));

  test('orders OOM kills, throttling and unknown signals', () => {
    const w = warnings({ name: 'app', oomKills: 2, cpuThrottledPercent: 41 }, { name: 'proxy', oomKills: 1, cpuThrottledPercent: 9 }, { name: 'agent' });
    expect(w.map((x) => [x.key, x.severe ?? false])).toEqual([['oom', true], ['throttled', true], ['unknown', false]]);
    expect(w[0].title).toBe('3 OOM kills (app and proxy)');
    expect(warnings({ name: 'app', oomKills: 2, oomKillsAtLeast: true, cpuThrottledPercent: 41 })[0].title).toBe('At least 2 OOM kills (app)');
    expect(w[1].title).toBe('CPU throttled in 41% of periods (app +1)');
    expect(w[2].title).toBe('OOM kills and throttling unknown (agent)');
    expect(w[2].detail).toContain('If a CPU limit throttles the container, the recommended CPU is too low.');
    expect(warnings({ name: 'app', noCPULimit: true })[0].detail).not.toContain('too low');
  });

  test('light throttling is a warning, none is silent', () => {
    expect(warnings({ name: 'app', oomKills: 0, cpuThrottledPercent: 9 })[0]).toMatchObject({ key: 'throttled', severe: false });
    expect(warnings({ name: 'app', oomKills: 0, cpuThrottledPercent: 4 })).toEqual([]);
    expect(warnings({ name: 'app', oomKills: 0, cpuThrottledPercent: 0, noCPULimit: true })).toEqual([]);
  });
});

describe('withProvisioning', () => {
  const verdict: Verdict = { badge: { label: 'Right-sized', tone: 'good' }, headline: 'Requests already match observed use', why: 'why', scope: 'container app' };
  const under = (reason: string) => withProvisioning(verdict, tailoring({ provisioning: 'underProvisioned', conditions: [{ type: 'UnderProvisioned', status: 'True', reason }] }));

  test('an older server keeps the verdict', () => {
    expect(withProvisioning(verdict, tailoring({}))).toEqual(verdict);
  });

  test('a workload that runs short is never called right-sized', () => {
    for (const [reason, headline] of [['OOMKilled', 'The workload runs out of memory'], ['CPUThrottled', 'The CPU limit holds the workload back'], ['RequestsTooLow', 'A request or memory limit is too low']]) {
      expect(under(reason)).toMatchObject({ badge: { label: 'Under-provisioned', tone: 'warn' }, headline });
    }
  });

  test('missing signals are not called right-sized either', () => {
    expect(withProvisioning(verdict, tailoring({ provisioning: 'unknown' })).badge).toEqual({ label: 'Unknown', tone: 'neutral' });
  });

  test('a change too small to write is right-sized', () => {
    const small: Verdict = { ...verdict, badge: { label: 'Under-provisioned', tone: 'warn' }, headline: 'Memory request is below what the pods use' };
    expect(withProvisioning(small, tailoring({ provisioning: 'ok' }))).toMatchObject({ badge: { label: 'Right-sized' }, headline: 'Requests are close to what the pods use' });
  });
});

describe('SafetySignalsCard', () => {
  test('lists the containers with problems first and shows the evidence', () => {
    const signals = containerSignals(tailoring({ lastAnalysis: { signals: [...SAFETY_SIGNALS_STATUS.lastAnalysis.signals].reverse() } }))!;
    const t = text(<SafetySignalsCard signals={signals} evidence="Container app was OOM-killed 2 times." />);
    expect(t).toContain('Container app was OOM-killed 2 times.');
    expect(t.indexOf('41%')).toBeLessThan(t.indexOf('No CPU limit'));
  });
});
