import { describe, expect, test } from 'bun:test';
import {
  embeddedExplanation,
  normalizeDiscoveryReport,
  normalizeExplanation,
  normalizeFleet,
  normalizeAmounts,
  normalizePricing,
  normalizeUsageSeries,
  tailoringAnalysisState,
  normalizeTailoring,
} from './api';
import {
  DISCOVERY_REPORT_RESPONSE,
  EMBEDDED_EXPLANATION,
  EXPLANATION_NOT_ANALYZED_RESPONSE,
  EXPLANATION_NOT_RECORDED_RESPONSE,
  EXPLANATION_RESPONSE,
  EXPLANATION_SPARSE_RESPONSE,
  FLEET_RESPONSE,
  FLEET_UNSUPPORTED_RESPONSE,
  USAGE_SERIES_MEMORY_RESPONSE,
  USAGE_SERIES_NO_SAMPLES_RESPONSE,
  USAGE_SERIES_RESPONSE,
} from './serverContract.fixtures';

// The responses below are the server's own (serverContract.fixtures.ts), so these prove the parsers against it.
describe('server contract: usage time series', () => {
  test('the documented aggregated response, with a null step', () => {
    expect(normalizeUsageSeries(USAGE_SERIES_RESPONSE.data)).toEqual({
      aggregation: 'avg',
      points: [{ timestamp: 1767606624, value: 0.039 }],
      podCount: [
        { timestamp: 1767606624, value: 20 },
        { timestamp: 1767609648, value: 0 },
      ],
      unit: 'cores',
      rateWindow: '5m0s',
      stepSeconds: 3024,
    });
  });

  test('memory without pod counts', () => {
    const series = normalizeUsageSeries(USAGE_SERIES_MEMORY_RESPONSE.data);
    expect(series).toMatchObject({ aggregation: 'max', unit: 'MiB', podCount: [], points: [{ timestamp: 1767606624, value: 412.5 }] });
    expect(series.rateWindow).toBeUndefined();
  });

  test('no samples keeps the reason', () => {
    const series = normalizeUsageSeries(USAGE_SERIES_NO_SAMPLES_RESPONSE.data);
    expect(series.points).toEqual([]);
    expect(series.reason).toContain('No cpu samples');
  });
});

describe('normalizeUsageSeries', () => {
  test('drops malformed, null and negative points and keeps the last duplicate', () => {
    expect(
      normalizeUsageSeries([
        { timestamp: 3, value: 1 },
        { timestamp: 1, value: -1 },
        { timestamp: 'x', value: 1 },
        { timestamp: 2, value: null },
        { timestamp: 3, value: 5 },
        null,
      ]).points,
    ).toEqual([{ timestamp: 3, value: 5 }]);
  });

  test('gaps are the points without a value between two runs', () => {
    const points = [
      { timestamp: 1, value: 1 },
      { timestamp: 2, value: null, gap: true },
      { timestamp: 3, value: null },
      { timestamp: 4, value: 2, gap: true },
      { timestamp: null, value: null, gap: true },
    ];
    expect(normalizeUsageSeries({ aggregation: 'max', points })).toMatchObject({ points: [{ timestamp: 1 }, { timestamp: 4 }], gaps: [2] });
    const older = points.map(({ timestamp, value }) => ({ timestamp, value }));
    expect(normalizeUsageSeries({ aggregation: 'max', points: older })).not.toHaveProperty('gaps');
  });

  test('an unknown aggregation is treated as absent', () => {
    expect(normalizeUsageSeries({ aggregation: 'p95', points: [] }).aggregation).toBeUndefined();
  });

  test.each([[undefined], [null], ['text'], [42], [{}]])('survives %p', (raw) => {
    expect(normalizeUsageSeries(raw)).toEqual({ points: [], podCount: [] });
  });
});

describe('server contract: explanation', () => {
  test('the documented example: request and limit derivations per resource', () => {
    const result = normalizeExplanation(EXPLANATION_RESPONSE.data);
    expect(result.strategy).toBe('percentile');
    const [app] = result.containers;
    expect(app.name).toBe('app');
    expect(app.cpu.request.value).toBe('100m');
    expect(app.cpu.request.steps.map((s) => [s.key, s.basis])).toEqual([
      ['totalMedian', 'total'],
      ['divideByReplicas', 'averagePerPod'],
      ['divideByTargetUtilization', 'averagePerPod'],
      ['minCPU', 'rule'],
    ]);
    expect(app.cpu.request.steps[1]).toEqual({
      key: 'divideByReplicas',
      label: 'Divided by 20 typical replicas (the median replica count over the analysis window, within the bounds of HorizontalPodAutoscaler example-api)',
      basis: 'averagePerPod',
      inputs: [
        { name: 'total', value: 780, unit: 'millicores' },
        { name: 'typicalReplicas', value: 20, unit: 'replicas' },
      ],
      output: { value: 39, unit: 'millicores' },
    });
    expect(app.cpu.limit.value).toBe('123m');
    expect(app.cpu.limit.steps.map((s) => s.key)).toEqual(['p99', 'limitsBuffer']);
    expect(app.cpu.reason).toContain('60% cpu Utilization target');
    expect(app.memory.request.steps[1].output).toEqual({ value: 503316480, unit: 'bytes' });
    expect(app.memory.limit.value).toBe('559Mi');
  });

  test('warnings, guards and the policy of the recommendation', () => {
    const { containers, policy } = normalizeExplanation(EXPLANATION_RESPONSE.data);
    expect(containers[0].warnings).toEqual([expect.stringContaining('CPU throttling was not detected due to lack of signal')]);
    expect(containers[0].guards.map((g) => [g.guard, g.resource, g.clamped])).toEqual([
      ['Autoscaler', 'cpu', false],
      ['PeakPodMemory', 'memory', false],
      ['ObservedPeak', 'memory', true],
      ['RuntimeMemoryCap', 'memory', false],
    ]);
    expect(policy).toEqual({ source: 'default', runtimeMemoryCap: 'enabled' });
  });

  test('an older server sends no warnings, guards or policy, and malformed ones are dropped', () => {
    const older = normalizeExplanation({ containers: [{ name: 'app' }] });
    expect(older.containers[0]).toMatchObject({ warnings: [], guards: [] });
    expect(older.policy).toBeUndefined();
    const odd = normalizeExplanation({ containers: [{ name: 'app', warnings: ['', 3, null], guards: ['x', { guard: 'LimitRange' }] }], policy: 'none' });
    expect(odd.containers[0]).toMatchObject({ warnings: [], guards: [] });
  });

  test('the documented autoscaling fit', () => {
    const { autoscalingFit } = normalizeExplanation(EXPLANATION_RESPONSE.data);
    expect(autoscalingFit?.rule).toBe('hpaCPUWithSteadyMemory');
    expect(autoscalingFit?.cpu).toMatchObject({
      currentController: { kind: 'hpa', name: 'example-api', metric: 'cpu Utilization', targetUtilization: 60, controlledResources: [] },
      change: false,
      evidence: { peakToBaseline: 2.11, container: 'app', spikeThreshold: 2, steady: false },
    });
    expect(autoscalingFit?.memory).toMatchObject({
      currentController: { kind: 'none' },
      suggestedController: { kind: 'vpa', controlledResources: ['memory'] },
      change: true,
      evidence: { peakToBaseline: 1.13, steady: true },
    });
  });

  test('status.lastAnalysis.explanation of the Tailoring is the same shape', () => {
    const embedded = embeddedExplanation({ status: { lastAnalysis: { explanation: EMBEDDED_EXPLANATION } } });
    expect(embedded).toEqual(normalizeExplanation(EXPLANATION_RESPONSE.data));
    expect(embedded?.containers[0].cpu.request.steps).toHaveLength(4);
  });

  test.each([
    ['not analysed', EXPLANATION_NOT_ANALYZED_RESPONSE, 'not been analyzed'],
    ['analysed before the explanation was recorded', EXPLANATION_NOT_RECORDED_RESPONSE, 'did not record an explanation'],
  ])('%s: no containers and a reason', (_, response, reason) => {
    const result = normalizeExplanation(response.data);
    expect(result.containers).toEqual([]);
    expect(result.reason).toContain(reason);
    expect(result.autoscalingFit).toBeUndefined();
  });

  test('Go zero values: a limit with only a reason and controllers without a kind', () => {
    const result = normalizeExplanation(EXPLANATION_SPARSE_RESPONSE.data);
    const [app] = result.containers;
    expect(app.cpu.limit).toEqual({ steps: [], reason: 'No cpu usage was measured.' });
    expect(app.memory.request).toEqual({ steps: [] });
    expect(result.autoscalingFit).toMatchObject({ rule: 'noChange', cpu: { currentController: { kind: 'none' }, change: false } });
    expect(result.autoscalingFit?.cpu?.reason).toBeUndefined();
  });

});

describe('normalizeExplanation', () => {
  test('"same" as the suggested controller is the current one, unchanged', () => {
    const fit = normalizeExplanation({
      containers: [],
      autoscalingFit: { rule: 'noChange', cpu: { currentController: { kind: 'HPA', name: 'example-api' }, suggestedController: 'same', change: true, evidence: {} } },
    }).autoscalingFit?.cpu;
    expect(fit?.suggestedController).toEqual(fit!.currentController);
    expect(fit?.currentController.kind).toBe('hpa');
    expect(fit?.change).toBe(false);
  });

  test('without a change flag, change is derived from the controllers', () => {
    const fit = normalizeExplanation({
      containers: [],
      autoscalingFit: { memory: { currentController: { kind: 'none' }, suggestedController: { kind: 'vpa' } } },
    }).autoscalingFit?.memory;
    expect(fit?.change).toBe(true);
  });

  test('an empty step value is kept as not set, an unknown basis as undefined', () => {
    const [step] = normalizeExplanation({
      containers: [{ name: 'app', cpu: { request: { steps: [{ key: 'p95', basis: 'p95', output: { value: '', unit: 'millicores' } }] } } }],
    }).containers[0].cpu.request.steps;
    expect(step).toEqual({ key: 'p95', label: 'p95', inputs: [], output: { unit: 'millicores' } });
  });

  test.each([[undefined], [null], [[]], ['text'], [{ containers: 'nope', autoscalingFit: [] }]])('survives %p', (raw) => {
    expect(normalizeExplanation(raw)).toEqual({ containers: [] });
  });

  test('embeddedExplanation reads only status.lastAnalysis.explanation', () => {
    expect(embeddedExplanation({ status: { lastAnalysis: { explanation: { containers: [{ name: 'a' }] } } } })?.containers[0].name).toBe('a');
    expect(embeddedExplanation({ status: { lastAnalysis: {} } })).toBeUndefined();
    expect(embeddedExplanation({ status: { explanation: { containers: [] } } })).toBeUndefined();
    expect(embeddedExplanation({ status: { lastAnalysis: { explanation: 'text' } } })).toBeUndefined();
  });
});

describe('normalizeAmounts', () => {
  test('coerces malformed numbers and keeps negatives', () => {
    expect(normalizeAmounts({ cpu: { reclaimableCores: '0.5', increaseCores: 'x', netCores: -0.25 }, memory: { netGiB: Infinity } })).toEqual({
      cpu: { reclaimableCores: 0.5, increaseCores: 0, netCores: -0.25 },
      memory: { reclaimableGiB: 0, increaseGiB: 0, netGiB: 0 },
    });
  });

  test('keeps requested totals and net percentages, negative ones included', () => {
    const amounts = normalizeAmounts({
      cpu: { reclaimableCores: 12.5, increaseCores: 1.25, netCores: 11.25, totalRequestedCores: 90, netPercent: 12.5 },
      memory: { reclaimableGiB: 0, increaseGiB: 3, netGiB: -3, totalRequestedGiB: 0, netPercent: null },
    });
    expect(amounts.cpu).toEqual({ reclaimableCores: 12.5, increaseCores: 1.25, netCores: 11.25, totalRequestedCores: 90, netPercent: 12.5 });
    expect(amounts.memory).toEqual({ reclaimableGiB: 0, increaseGiB: 3, netGiB: -3, totalRequestedGiB: 0 });
  });

  test.each([
    ['garbage', { totalRequestedCores: 'lots', netPercent: { value: 3 } }],
    ['infinite', { totalRequestedCores: Infinity, netPercent: -Infinity }],
    ['a negative total', { totalRequestedCores: -4 }],
  ])('leaves requested totals and percentages unset when %s', (_, cpu) => {
    const amounts = normalizeAmounts({ cpu });
    expect(amounts.cpu.totalRequestedCores).toBeUndefined();
    expect(amounts.cpu.netPercent).toBeUndefined();
  });
});

test('normalizePricing leaves out what has no value', () => {
  const pricing = { cpuPricePerCoreHour: 0.03, source: 'opencost', asOf: '2026-12-28', note: 'memory has no price' };
  expect(normalizePricing({ ...pricing, memPricePerGiBHour: null, currency: '' })).toEqual(pricing);
});

describe('normalizeTailoring', () => {
  test('passes the status through', () => {
    const scaling = { autoscalers: ['HorizontalPodAutoscaler/example-app'], reason: 'r' };
    const t = normalizeTailoring({
      metadata: { name: 'example-app', namespace: 'example-namespace' },
      spec: { target: { kind: 'Deployment', name: 'example-app' }, fitProfileRef: { name: 'balanced' } },
      status: { scaling, autoscalers: [{ kind: 'HorizontalPodAutoscaler', name: 'example-app', minReplicas: 2 }] },
    });
    expect(t.status.scaling).toEqual(scaling as never);
    expect(t.status.autoscalers?.[0].minReplicas).toBe(2);
    expect(t.spec.target).toEqual({ kind: 'Deployment', name: 'example-app', namespace: undefined, cluster: undefined } as never);
  });

  test('gives a malformed Tailoring the structure the detail page reads', () => {
    const t = normalizeTailoring({
      metadata: { name: ['x'] },
      spec: { target: 'nope', fitProfileRef: null },
      status: {
        conditions: 'x',
        prState: { open: true },
        prNumber: 'NaN',
        lastAnalysis: { containers: [null, 'x', { name: 'app', current: { requests: { cpu: 0.5, memory: { a: 1 } } }, recommended: 'x', p95CPU: [] }] },
      },
    });
    expect(t.metadata.name).toBe('');
    expect(t.spec.target.kind).toBe('');
    expect(t.spec.fitProfileRef.name).toBe('');
    expect(t.status.conditions).toEqual([]);
    expect(t.status.prState).toBeUndefined();
    expect(t.status.prNumber).toBeUndefined();
    expect(t.status.lastAnalysis?.containers).toHaveLength(1);
    const c = t.status.lastAnalysis!.containers![0];
    expect(c.current?.requests).toEqual({ cpu: '0.5', memory: undefined });
    expect(c.recommended).toEqual({ requests: undefined, limits: undefined });
    expect(c.p95CPU).toBeUndefined();
  });

  test('drops a lastAnalysis that is not an object and fills in a missing status', () => {
    expect(normalizeTailoring({ metadata: {}, spec: {}, status: { lastAnalysis: 'yesterday' } }).status.lastAnalysis).toBeUndefined();
    expect(normalizeTailoring({ metadata: {} }).status.conditions).toEqual([]);
  });
});

describe('tailoringAnalysisState', () => {
  const summary = {
    name: 'example-app',
    namespace: 'example-namespace',
    targetKind: 'Deployment',
    targetName: 'example-app',
    paused: false,
    targetFound: false,
    vpaDetected: false,
    containerCount: 0,
    readyCondition: 'False',
  };

  test('reads the Analyzed condition fields', () => {
    expect(
      tailoringAnalysisState({
        ...summary,
        analyzedCondition: 'False',
        analyzedReason: 'TargetNotFound',
        analyzedMessage: 'Deployment example-namespace/example-app not found',
        nextAnalysisTime: '2026-01-01T00:05:00Z',
        consecutiveFailures: 3,
      }),
    ).toEqual({
      status: 'False',
      reason: 'TargetNotFound',
      message: 'Deployment example-namespace/example-app not found',
      nextAnalysisTime: new Date('2026-01-01T00:05:00Z'),
      consecutiveFailures: 3,
    });
  });

  test('handles a summary from an older server', () => {
    expect(tailoringAnalysisState(summary)).toEqual({
      status: undefined,
      reason: undefined,
      message: undefined,
      nextAnalysisTime: undefined,
      consecutiveFailures: 0,
    });
  });

  test('ignores unparseable times, bogus counts and blank strings', () => {
    const state = tailoringAnalysisState({ ...summary, analyzedCondition: ' ', nextAnalysisTime: 'soon', consecutiveFailures: -2, analyzedReason: '  ' });
    expect(state.status).toBeUndefined();
    expect(state.nextAnalysisTime).toBeUndefined();
    expect(state.consecutiveFailures).toBe(0);
    expect(state.reason).toBeUndefined();
  });
});

describe('normalizeFleet', () => {
  test('keeps the documented response, with null for steps without data', () => {
    const report = normalizeFleet(FLEET_RESPONSE.data);
    expect(report).toEqual({
      scope: 'managed',
      workloads: 142,
      excluded: { notAnalyzed: 2, invalidTarget: 0, targetNotFound: 0 },
      stepSeconds: 3600,
      supported: true,
      partial: false,
      dataFrom: Date.parse('2026-12-21T14:00:00Z') / 1000,
      timestamps: FLEET_RESPONSE.data.timestamps,
      cpu: FLEET_RESPONSE.data.cpu,
      memory: FLEET_RESPONSE.data.memory,
      recommendedFrom: Date.parse('2026-12-22T00:00:00Z') / 1000,
      eventsFrom: Date.parse('2026-12-20T09:12:00Z') / 1000,
      events: [
        {
          time: Date.parse('2026-12-28T12:40:00Z') / 1000,
          provider: 'github',
          number: 12,
          url: 'https://github.com/example/apps/pull/12',
          cluster: '',
          namespace: 'apps',
          tailoring: 'example-api',
          cpuCores: -22.25,
          memoryGiB: -82,
        },
      ],
      savings: FLEET_RESPONSE.data.savings,
      errors: FLEET_RESPONSE.data.errors,
    });
  });

  test('an unsupported metrics source has no series', () => {
    const report = normalizeFleet(FLEET_UNSUPPORTED_RESPONSE.data);
    expect(report).toMatchObject({ supported: false, timestamps: [], errors: [] });
    expect(report.cpu).toBeUndefined();
  });

  test('short, malformed and negative values become null', () => {
    const report = normalizeFleet({ supported: true, timestamps: [1, 2, 3], step: 'x', cpu: { requested: [1, 'x'], usage: 'no', limits: [-1, 2, null] } });
    expect(report.cpu).toEqual({ requested: [1, null, null], usage: [null, null, null], limits: [null, 2, null] });
    expect(report.memory).toBeUndefined();
  });

  test('what is not recorded stays absent, and unusable events are dropped', () => {
    const base = { supported: true, timestamps: [1, 2], cpu: { requested: [1, 1] } };
    const older = normalizeFleet(base);
    expect(older.events).toBeUndefined();
    expect(older.savings).toBeUndefined();
    expect(older.cpu?.recommended).toBeUndefined();
    const { events, savings } = normalizeFleet({
      ...base,
      events: [
        { time: '2026-12-28T12:00:00Z', type: 'merged', number: 2, url: 'javascript:alert(1)', namespace: 'apps', tailoring: 'b', verification: 'Verified' },
        { time: '2026-12-27T12:00:00Z', type: 'merged', namespace: 'apps', tailoring: 'a', cpuCores: null },
        { time: 'yesterday', type: 'merged' },
        { time: '2026-12-27T12:00:00Z', type: 'closed' },
      ],
      savings: { cpuCores: [null, -3] },
    });
    expect(events?.map((e) => e.tailoring)).toEqual(['a', 'b']);
    expect(events?.[0]).not.toHaveProperty('cpuCores');
    expect(events?.[1]).not.toHaveProperty('url');
    expect(events?.[1].verification).toBe('Verified');
    expect(savings).toEqual({ cpuCores: [null, -3], memoryGiB: [null, null], basis: 'merged' });
  });

});

describe('normalizeDiscoveryReport', () => {
  test('keeps what the server says', () => {
    const { totals, pricing, skipped, workloads } = DISCOVERY_REPORT_RESPONSE.data;
    const report = normalizeDiscoveryReport(DISCOVERY_REPORT_RESPONSE.data);
    expect(report).toMatchObject({ schemaVersion: 1, window: '168h', comparisonWindow: '720h', partial: false, warnings: [], totals, pricing, skipped });
    expect(report.workloads.map((w) => [w.name, w.provisioning, w.protected, w.cpuCores])).toEqual(workloads.map((w) => [w.name, w.provisioning, w.protected, w.cpuCores]));
  });

  test('a malformed answer becomes an empty report', () => {
    for (const raw of [undefined, null, 'x', { totals: 1, workloads: {}, skipped: 'x', warnings: [1, '', null] }]) {
      expect(normalizeDiscoveryReport(raw)).toMatchObject({ partial: false, warnings: [], workloads: [], skipped: [], totals: { workloads: 0, cost: undefined, lowConfidence: { workloads: 0 } } });
    }
  });

  test('a workload without a sizing state is unknown', () => {
    expect(normalizeDiscoveryReport({ workloads: [{ name: 'x' }, null] }).workloads.map((w) => w.provisioning)).toEqual(['unknown', 'unknown']);
  });
});
