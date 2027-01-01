import { describe, expect, test } from 'bun:test';
import { normalizeExplanation, type Tailoring } from './api';
import { EMBEDDED_EXPLANATION, EXPLANATION_SPARSE_RESPONSE } from './serverContract.fixtures';
import {
  analysisLine,
  autoscalerChips,
  autoscalerContext,
  autoscalingFitModel,
  basedOn,
  containerResources,
  countedPods,
  derivationText,
  formatExplanationValue,
  normalizeController,
  recommendationGroups,
  savingEstimate,
  stepViews,
  summaryTiles,
  summaryWarnings,
  verdict,
  windowText,
  workloadTotals,
  type ObservedUsage,
} from './tailoringDetail';

type Status = Tailoring['status'];
type Container = NonNullable<NonNullable<Status['lastAnalysis']>['containers']>[number];

const container = (name: string, overrides: Partial<Container> = {}): Container => ({
  name,
  current: { requests: { cpu: '1', memory: '4Gi' }, limits: { cpu: '2' } },
  recommended: { requests: { cpu: '100m', memory: '2Gi' }, limits: { cpu: '500m' } },
  p95CPU: '80m',
  p99CPU: '120m',
  p95Memory: '1500Mi',
  ...overrides,
});

const resources = (...containers: Container[]) => containerResources({ status: { lastAnalysis: { containers } } as Status });

const HPA = {
  kind: 'HorizontalPodAutoscaler',
  name: 'example-api',
  minReplicas: 20,
  maxReplicas: 40,
  utilizationTargets: [{ resource: 'cpu', averageUtilization: 60 }],
};
const SCALING = { replicas: { min: 20, typical: 20, max: 24 }, alignedResources: ['cpu'], containers: [{ name: 'app', cpu: { sizing: 'HPAUtilization', perPodUsage: '39m' } }] };

const hpaCtx = () => autoscalerContext({ autoscalers: [HPA], scaling: SCALING } as unknown as Status);
const noHpaCtx = () => autoscalerContext({ autoscalers: [], scaling: { replicas: { typical: 3 } } } as unknown as Status);
const oldServerCtx = () => autoscalerContext({} as Status);

describe('autoscalerContext', () => {
  test('reads an HPA with its target and range', () => {
    const ctx = hpaCtx();
    expect(ctx.reported).toBe(true);
    expect(ctx.horizontal).toEqual([{ kind: 'HPA', name: 'example-api', min: 20, max: 40, targets: [{ resource: 'cpu', percent: 60 }], other: [] }]);
    expect(autoscalerChips(ctx)).toEqual([{ kind: 'HPA', text: 'HPA · cpu 60% · 20–40' }]);
  });

  test('a ScaledObject and the HPA it owns are one KEDA scaler on memory', () => {
    const ctx = autoscalerContext({
      autoscalers: [
        { kind: 'ScaledObject', name: 'example-queue' },
        { kind: 'HorizontalPodAutoscaler', name: 'keda-hpa-example-queue', managedBy: 'example-queue', minReplicas: 1, maxReplicas: 10, utilizationTargets: [{ resource: 'memory', averageUtilization: 75 }], otherMetrics: ['prometheus'] },
        { kind: 'VerticalPodAutoscaler', name: 'example-queue', updateMode: 'Auto' },
      ],
    } as unknown as Status);
    expect(ctx.horizontal).toHaveLength(1);
    expect(autoscalerChips(ctx).map((c) => c.text)).toEqual(['KEDA · memory 75%, prometheus · 1–10', 'VPA · Auto']);
  });

  test('an older server reports no autoscalers at all', () => {
    expect(oldServerCtx().reported).toBe(false);
    expect(noHpaCtx().reported).toBe(true);
  });
});

describe('replica count without an autoscaler', () => {
  test('comes from the analysis', () => {
    const ctx = autoscalerContext({ autoscalers: [], scaling: { reason: 'No autoscaler' }, lastAnalysis: { replicas: 2 } } as unknown as Status);
    expect(ctx.replicas).toEqual({ typical: 2, source: 'Current' });
    expect(summaryTiles([], ctx).at(-1)).toMatchObject({ current: '2', detail: 'typical, from current replica count · Sartor does not change replicas' });
  });

  test('a replica range of the scaling summary comes first', () => {
    const ctx = autoscalerContext({ scaling: SCALING, lastAnalysis: { replicas: 2 } } as unknown as Status);
    expect(ctx.replicas?.typical).toBe(20);
  });
});

describe('summary tiles', () => {
  test('per-pod requests with workload totals at the typical replicas', () => {
    const [cpu, memory, limit, replicas] = summaryTiles(resources(container('app')), hpaCtx());
    expect(cpu).toMatchObject({ current: '1000m', recommended: '100m', tone: 'good' });
    expect(cpu.detail).toBe('−90% · 20 cores → 2 cores at 20 pods');
    expect(memory).toMatchObject({ current: '4Gi', recommended: '2Gi' });
    expect(limit).toMatchObject({ current: '2000m', recommended: '500m' });
    expect(replicas.label).toBe('Replicas (HPA 20–40)');
    expect(replicas.current).toBe('20');
  });

  test('sums containers per pod and says when only some have a value', () => {
    const [cpu] = summaryTiles(resources(container('app'), container('sidecar', { current: {}, recommended: { requests: { cpu: '20m' } } })), noHpaCtx());
    expect(cpu.current).toBe('1000m');
    expect(cpu.recommended).toBe('120m');
    expect(cpu.detail).toContain('today set on 1 of 2 containers');
  });

  test('never shows an unexplained dash or 0m', () => {
    const tiles = summaryTiles(resources(container('app', { current: {}, recommended: {} })), oldServerCtx());
    for (const t of tiles) {
      expect(t.current).not.toMatch(/^(—|-|0m)$/);
      expect(t.detail.length).toBeGreaterThan(0);
    }
    expect(tiles[3]).toMatchObject({ current: 'not reported', detail: 'replica counts need a newer Sartor server' });
  });

  test('shows the projected replicas for a CPU HPA', () => {
    const replicas = summaryTiles(resources(container('app')), hpaCtx(), { lo: 24, hi: 40 })[3];
    expect(replicas.recommended).toBe('24–40');
  });
});

describe('jobs', () => {
  const day = 86400;
  const jobCtx = (lastAnalysis: object) => autoscalerContext({ autoscalers: [], lastAnalysis: { timestamp: '2026-01-08T00:00:00Z', analysisWindow: '168h0m0s', ...lastAnalysis } } as unknown as Status);
  const tiles = (lastAnalysis: object) => summaryTiles(resources(container('app')), jobCtx(lastAnalysis));
  const all = { considered: 10, complete: 10, from: '2026-01-07T00:00:00Z' };

  test('have a running time instead of replicas, and totals for it', () => {
    const [cpu, memory, , time] = tiles({ podSecondsPerDay: day / 2, runs: all });
    expect(cpu.detail).toBe('−90% · 500m → 50m on average');
    expect(memory.detail).toBe('−50% · 2 GiB → 1 GiB on average');
    expect(time).toEqual({ key: 'runningTime', label: 'Running time · per day', current: '12h', detail: '0.50 pods on average over the last 7 days · savings count only this time', tone: 'info' });
    expect(workloadTotals(resources(container('app')), countedPods(jobCtx({ podSecondsPerDay: day / 2 }))?.pods)).toBe('CPU 500m → 50m · Memory 2 GiB → 1 GiB');
  });

  test('can run several pods at once', () => {
    const ctx = jobCtx({ podSecondsPerDay: 3 * day, runs: all });
    expect(summaryTiles([], ctx).at(-1)).toMatchObject({ current: '72h', detail: expect.stringContaining('3.0 pods on average') });
    expect(savingEstimate(resources(container('app')), ctx)).toEqual({
      lines: [
        { resource: 'cpu', text: '−2.7 cores', tone: 'good' },
        { resource: 'memory', text: '−6 GiB memory', tone: 'good' },
      ],
      basis: 'requested on average, as the pods run 72h a day',
    });
  });

  test('that run for seconds still show what little they save', () => {
    const estimate = savingEstimate(resources(container('app')), jobCtx({ podSecondsPerDay: 3, runs: all }))!;
    expect(estimate.lines.map((l) => l.text)).toEqual(['<0.1m CPU', '−0.07Mi memory']);
    expect(estimate.basis).toContain('3s a day');
  });

  test('that will not run again have nothing to save', () => {
    const ctx = jobCtx({ podSecondsPerDay: 0, runs: { considered: 1 } });
    expect(summaryTiles([], ctx).at(-1)).toMatchObject({ current: '0s', detail: 'suspended, or no other run is expected, so there is nothing to save' });
    expect(savingEstimate(resources(container('app')), ctx)).toBeUndefined();
    expect(countedPods(ctx)).toBeUndefined();
  });

  test('with an unknown running time have per-pod values', () => {
    for (const podSecondsPerDay of [undefined, -1, 'x']) {
      const ctx = jobCtx({ podSecondsPerDay, runs: all });
      expect(summaryTiles([], ctx).at(-1)).toMatchObject({ current: 'unknown' });
      expect(savingEstimate(resources(container('app')), ctx)?.basis).toBe('requested per pod; the running time is not known');
    }
  });

  test('that may be newer than the window have a warning', () => {
    const time = (runs: object) => tiles({ podSecondsPerDay: day, runs })[3];
    const recent = { considered: 2, from: '2026-01-06T00:00:00Z' };
    expect(time(recent)).toMatchObject({ tone: 'warn', detail: expect.stringContaining('too low if the job is newer than that: the first known run was 2 days ago') });
    // Runs that go back far enough, more of them than the server looks at, or no start at all.
    for (const runs of [{ ...recent, from: '2026-01-02T00:00:00Z' }, all, { considered: 2 }, { ...recent, from: 'x' }]) expect(time(runs)).toMatchObject({ tone: 'info', detail: expect.not.stringContaining('newer') });
  });

  test('are not mistaken for a workload with a fixed replica count', () => {
    expect(autoscalingFitModel(jobCtx({ podSecondsPerDay: day }), [], undefined).replicas).toBe('Replicas: none, the pods run to completion');
  });

  test('other kinds and older servers have none of this', () => {
    for (const ctx of [hpaCtx(), noHpaCtx(), oldServerCtx(), autoscalerContext({ lastAnalysis: { replicas: 2 } } as unknown as Status)]) {
      expect(ctx.job).toBeUndefined();
      expect(summaryTiles([], ctx).at(-1)?.key).toBe('replicas');
    }
  });
});

describe('verdict', () => {
  test('names the biggest gap against what the HPA needs', () => {
    const v = verdict(resources(container('app')), hpaCtx());
    expect(v.badge.label).toBe('Over-provisioned');
    expect(v.headline).toBe('CPU request is 10× higher than the HPA needs');
    expect(v.why).toContain('Each pod uses about 39m of CPU on average.');
    expect(v.why).toContain('well under the 60% target');
  });

  test('under-provisioned and mixed', () => {
    const up = container('app', { recommended: { requests: { cpu: '2', memory: '8Gi' } } });
    expect(verdict(resources(up), noHpaCtx()).badge.label).toBe('Under-provisioned');
    const mixed = container('app', { recommended: { requests: { cpu: '100m', memory: '8Gi' } } });
    expect(verdict(resources(mixed), noHpaCtx()).headline).toBe('CPU request can come down, memory request should go up');
  });

  test('without a recommendation', () => {
    const v = verdict(resources(container('app', { recommended: {} })), noHpaCtx());
    expect(v.badge.label).toBe('No recommendation yet');
  });

  test('scope names one container or counts several', () => {
    expect(verdict(resources(container('app')), noHpaCtx()).scope).toBe('container app');
    expect(verdict(resources(container('a'), container('b')), noHpaCtx()).scope).toBe('2 containers, summed per pod');
  });
});

describe('savingEstimate', () => {
  test('is the request change over the workload, without prices', () => {
    const s = savingEstimate(resources(container('app')), hpaCtx())!;
    expect(s.lines.map((l) => l.text)).toEqual(['−18 cores', '−40 GiB memory']);
    expect(s.basis).toBe('requested, at the typical 20 pods');
    expect(JSON.stringify(s)).not.toMatch(/[$€£]/);
  });

  test('per pod when the replica count is unknown', () => {
    const s = savingEstimate(resources(container('app')), oldServerCtx())!;
    expect(s.lines[0].text).toBe('−900m CPU');
    expect(s.basis).toContain('not reported');
  });

  test('is undefined when nothing changes', () => {
    const same = container('app', { recommended: { requests: { cpu: '1', memory: '4Gi' } } });
    expect(savingEstimate(resources(same), noHpaCtx())).toBeUndefined();
  });
});

describe('summaryWarnings', () => {
  const observed = (o: ObservedUsage) => new Map([['app', o]]);

  test('a recommended CPU limit below the observed max', () => {
    const [w] = summaryWarnings(resources(container('app')), observed({ maxCpu: 0.6 }));
    expect(w.title).toBe('CPU limit 500m is below the observed max of 600m');
  });

  test('a busiest pod more than three times the average', () => {
    const [w] = summaryWarnings(resources(container('app')), observed({ busiestMedianCpu: 0.4, averageMedianCpu: 0.1 }));
    expect(w.title).toBe('Busiest pod runs ~4× the average');
    expect(summaryWarnings(resources(container('app')), observed({ busiestMedianCpu: 0.3, averageMedianCpu: 0.1 }))).toEqual([]);
  });

  test('at most two, and none without usage data', () => {
    const many = summaryWarnings(resources(container('app')), observed({ maxCpu: 1, busiestMedianCpu: 0.5, averageMedianCpu: 0.1 }));
    expect(many.map((w) => w.key)).toEqual(['limit', 'busiest']);
    expect(summaryWarnings(resources(container('app')), new Map())).toEqual([]);
    expect(summaryWarnings(resources(container('app')), observed({ busiestMedianCpu: 0.5, averageMedianCpu: 0 }))).toEqual([]);
  });

  test('names the container when there are several', () => {
    const [w] = summaryWarnings(resources(container('app'), container('sidecar')), new Map([['sidecar', { maxCpu: 1 }]]));
    expect(w.title).toContain('(container sidecar)');
  });
});

const explanation = normalizeExplanation(EMBEDDED_EXPLANATION);
const sparse = normalizeExplanation(EXPLANATION_SPARSE_RESPONSE.data);

describe('recommendation table', () => {
  test('rows carry units, change and a short basis from the server steps', () => {
    const [group] = recommendationGroups({ containers: resources(container('app')), explanation, ctx: hpaCtx() });
    const row = (field: string) => group.rows.find((r) => r.field === field)!;
    expect(row('cpuRequest')).toMatchObject({ currentText: '1000m', recommendedText: '100m', changeText: '−900m (−90%)', changeTone: 'good' });
    expect(row('cpuRequest').basedOn).toEqual({ basis: 'averagePerPod', text: 'total median ÷ 20 replicas ÷ 60% target, then a Sartor rule' });
    expect(row('cpuLimit').basedOn).toEqual({ basis: 'busiestPod', text: 'busiest pod P99 + 30%' });
    expect(row('memoryRequest').basedOn).toEqual({ basis: 'busiestPod', text: 'busiest pod P95 + 20%' });
  });

  test('without an HPA the average-per-pod tag is dropped', () => {
    const [group] = recommendationGroups({ containers: resources(container('app')), explanation, ctx: noHpaCtx() });
    expect(group.rows[0].basedOn.basis).toBeUndefined();
  });

  test('missing values read as words', () => {
    const [group] = recommendationGroups({ containers: resources(container('app', { current: { requests: { cpu: '1' } }, recommended: {} })), ctx: noHpaCtx() });
    const cpu = group.rows.find((r) => r.field === 'cpuRequest')!;
    expect(cpu).toMatchObject({ recommendedText: 'not recommended', changeText: 'n/a' });
    const limit = group.rows.find((r) => r.field === 'cpuLimit')!;
    expect(limit).toMatchObject({ currentText: 'none set', recommendedText: 'none set', changeText: 'no limit either way' });
  });

  test('falls back to the sizing mode, then the fit profile', () => {
    expect(basedOn({ container: 'app', field: 'cpuRequest', sizing: { sizing: 'PerPod', spiky: false }, hideAveragePerPod: true })).toEqual({ basis: 'busiestPod', text: 'busiest pod usage' });
    expect(basedOn({ container: 'app', field: 'memoryRequest', fitProfileName: 'balanced', hideAveragePerPod: true })).toEqual({ text: 'fit profile balanced' });
    expect(basedOn({ container: 'app', field: 'cpuLimit', explanation: sparse, fitProfileName: 'balanced', hideAveragePerPod: true })).toEqual({ text: 'fit profile balanced' });
  });

  test('workload totals need a replica count', () => {
    expect(workloadTotals(resources(container('app')), 20)).toBe('CPU 20 cores → 2 cores · Memory 80 GiB → 40 GiB');
    expect(workloadTotals(resources(container('app')), 0)).toBeUndefined();
    expect(workloadTotals(resources(container('app')), undefined)).toBeUndefined();
  });
});

describe('calculation steps', () => {
  test.each([
    [{ value: 780, unit: 'millicores' }, '780m'],
    [{ value: 4.5, unit: 'millicores' }, '4.5m'],
    [{ value: 419430400, unit: 'bytes' }, '400Mi'],
    [{ value: 2147483648, unit: 'bytes' }, '2Gi'],
    [{ value: 60, unit: 'percent' }, '60%'],
    [{ value: 33.333, unit: 'percent' }, '33.3%'],
    [{ value: 20, unit: 'replicas' }, '20 replicas'],
    [{ value: 1, unit: 'replicas' }, '1 replica'],
    [{ unit: 'millicores' }, 'not set'],
    [undefined, ''],
  ])('formats %p as %p', (value, text) => {
    expect(formatExplanationValue(value)).toBe(text);
  });

  test('the documented CPU request: numbered, tagged, with formulas and results', () => {
    const views = stepViews(explanation.containers[0].cpu.request.steps);
    expect(views.map((v) => [v.n, v.basis, v.formula, v.result])).toEqual([
      [1, 'total', '', '780m'],
      [2, 'averagePerPod', '780m ÷ 20 replicas', '39m'],
      [3, 'averagePerPod', '39m ÷ 60%', '65m'],
      [4, 'rule', 'max(65m, rail 100m)', '100m'],
    ]);
    expect(stepViews(explanation.containers[0].cpu.request.steps, { hideAveragePerPod: true })[1].basis).toBeUndefined();
  });

  test('the documented memory request and limit, in Mi', () => {
    const { request, limit } = explanation.containers[0].memory;
    expect(stepViews(request.steps).map((v) => [v.formula, v.result])).toEqual([
      ['', '400Mi'],
      ['400Mi + 20%', '480Mi'],
    ]);
    expect(stepViews(limit.steps).map((v) => v.result)).toEqual(['430Mi', '559Mi']);
  });

  test('unknown steps list their inputs by name', () => {
    const [view] = stepViews([
      {
        key: 'maxChange',
        label: 'Limited to a 50% change from the current CPU request',
        basis: 'rule',
        inputs: [
          { name: 'value', value: 100, unit: 'millicores' },
          { name: 'current', value: 1000, unit: 'millicores' },
          { name: 'maxChange', value: 50, unit: 'percent' },
        ],
        output: { value: 500, unit: 'millicores' },
      },
    ]);
    expect(view.formula).toBe('value 100m · current 1000m · max change 50%');
  });

  test('derivationText', () => {
    expect(derivationText(explanation.containers[0].cpu.request.steps)).toBe('total median ÷ 20 replicas ÷ 60% target, then a Sartor rule');
    expect(derivationText([])).toBe('');
  });
});

describe('autoscaling fit (form B)', () => {
  test('the documented fit: keep the HPA on CPU, add a VPA for memory', () => {
    const model = autoscalingFitModel(hpaCtx(), resources(container('app')), explanation.autoscalingFit);
    expect(model.available).toBe(true);
    expect(model.headline).toBe('Add a VPA for memory only, so the HPA keeps CPU');
    const [cpu, memory] = model.rows;
    expect(cpu.today).toMatchObject({ controller: 'HPA', detail: 'adds pods at 60% avg' });
    expect(cpu.suggested).toMatchObject({ controller: 'HPA', unchanged: true });
    expect(memory.today).toMatchObject({ controller: 'Nobody', detail: 'fixed 4Gi request, set by hand' });
    expect(memory.suggested).toMatchObject({ controller: 'VPA', extra: 'controlledResources: [memory]', unchanged: false });
    expect(model.evidence).toEqual([
      { resource: 'cpu', text: 'CPU spiky · peak 2.11× baseline' },
      { resource: 'memory', text: 'Memory steady · peak 1.13× baseline' },
    ]);
    expect(model.why).toContain('Keep HPA example-api scaling on cpu Utilization');
    expect(model.why).toContain('a VPA with controlledResources [memory]');
    expect(model.replicas).toBe('Replicas: HPA 20–40, scaling on cpu 60%');
  });

  test('Go zero values: no kind means nobody, and nothing changes', () => {
    const model = autoscalingFitModel(noHpaCtx(), resources(container('app')), sparse.autoscalingFit);
    expect(model.rows.map((r) => [r.today.controller, r.suggested?.unchanged])).toEqual([
      ['Nobody', true],
      ['Nobody', true],
    ]);
    expect(model.headline).toBe('Keep the current setup: CPU set by hand, memory set by hand');
    expect(model.evidence).toEqual([]);
    expect(model.why).toBeUndefined();
  });

  test('"same" keeps the current controller', () => {
    const fit = normalizeExplanation({
      containers: [],
      autoscalingFit: { cpu: { currentController: { kind: 'keda', name: 'example-queue', metric: 'External queue_depth' }, suggestedController: 'same', change: false, reason: 'Keep KEDA.' } },
    }).autoscalingFit;
    const [cpu] = autoscalingFitModel(hpaCtx(), resources(container('app')), fit).rows;
    expect(cpu.today).toMatchObject({ controller: 'KEDA', detail: 'scales on External queue_depth' });
    expect(cpu.suggested).toMatchObject({ controller: 'KEDA', unchanged: true });
  });

  test('without a suggestion it still shows who controls what today', () => {
    const model = autoscalingFitModel(hpaCtx(), resources(container('app')), undefined);
    expect(model.available).toBe(false);
    expect(model.rows.map((r) => r.today.controller)).toEqual(['HPA', 'Nobody']);
    expect(model.rows.every((r) => r.suggested === undefined)).toBe(true);
  });

  test('an older server does not claim nobody controls the workload', () => {
    const model = autoscalingFitModel(oldServerCtx(), resources(container('app')), undefined);
    expect(model.reported).toBe(false);
    expect(model.rows.map((r) => [r.today.controller, r.today.tone])).toEqual([
      ['Not reported', 'unknown'],
      ['Not reported', 'unknown'],
    ]);
    expect(model.replicas).toBe('Replicas: not reported by this server');
  });

  test('HPA and VPA on the same resource is flagged', () => {
    const ctx = autoscalerContext({ autoscalers: [HPA, { kind: 'VerticalPodAutoscaler', updateMode: 'Auto' }] } as unknown as Status);
    const cpu = autoscalingFitModel(ctx, resources(container('app')), undefined).rows[0].today;
    expect(cpu).toMatchObject({ controller: 'HPA + VPA', tone: 'warn' });
  });

  test.each([
    ['hpa', 'HPA'],
    ['keda', 'KEDA'],
    ['vpa', 'VPA'],
    ['none', 'None'],
    ['HorizontalPodAutoscaler', 'HPA'],
    ['', 'None'],
    [undefined, 'None'],
  ])('normalizeController(%p) is %p', (raw, controller) => {
    expect(normalizeController(raw)).toBe(controller);
  });
});

describe('analysis line', () => {
  const now = Date.parse('2026-01-01T12:00:00Z');

  test('age and window', () => {
    expect(analysisLine('2026-01-01T11:56:00Z', '168h', now)).toBe('analyzed 4 min ago · last 7 days');
    expect(analysisLine(undefined, undefined, now)).toBeUndefined();
    expect(analysisLine('not a date', '24h', now)).toBe('last 24 hours');
  });

  test('window text', () => {
    expect(windowText('1h')).toBe('last 1 hour');
    expect(windowText('7d')).toBe('last 7 days');
    expect(windowText('P7D')).toBe('window P7D');
    expect(windowText('168h0m0s')).toBe('last 7 days');
    expect(windowText('1h30m0s')).toBe('last 90 min');
    expect(windowText('30m0s')).toBe('last 30 min');
    expect(windowText('0s')).toBe('window 0s');
  });
});

test('without a Tailoring the recommendation is based on the strategy of the policies', () => {
  expect(basedOn({ container: 'app', field: 'cpuRequest', strategy: 'percentile', hideAveragePerPod: false }).text).toBe('percentile strategy');
});
