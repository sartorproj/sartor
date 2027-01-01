import { describe, expect, test } from 'bun:test';
import type { ReactNode } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter, Route, Routes } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { normalizeExplanation, normalizeUsageSeries, type Tailoring } from '@/lib/api';
import {
  autoscalerContext,
  autoscalingFitModel,
  containerResources,
  otherChecks,
  recommendationGroups,
  summaryTiles,
  verdict,
  type ContainerResources,
} from '@/lib/tailoringDetail';
import FitProfileDetail from '@/pages/policies/FitProfileDetail';
import Workload from '@/pages/workloads/Workload';
import { ADVICE_ONLY, AutoscalingFitSection, NO_SUGGESTION_NOTE } from './AutoscalingFitSection';
import { CalculationCard } from './CalculationCard';
import { COLLAPSED_CONTAINERS, RecommendationCard } from './RecommendationCard';
import { SummaryCard } from './SummaryCard';
import { LEGACY_USAGE_NOTE, UsageSection } from './UsageSection';
import { ServerContext, serverState } from '@/lib/server';
import { ProblemError, type Schemas } from '@/lib/v2/client';
import { agent, autoscaling, cluster, scalingForecast, scalingTarget, serverInfo, setTailoring, WORKLOAD_ROUTE } from '@/lib/v2/testFixtures';
import { CompactSelect } from './primitives';
import { errorMessage, USAGE_WINDOWS, usageQueryOptions } from './usageQueries';
import { EMBEDDED_EXPLANATION, EXPLANATION_NOT_RECORDED_RESPONSE, USAGE_SERIES_RESPONSE } from '@/lib/serverContract.fixtures';

const html = (node: ReactNode) => renderToStaticMarkup(node);
/** Text without tags, so assertions do not depend on markup. */
const text = (node: ReactNode) => html(node).replace(/<[^>]+>/g, ' ').replace(/&#x27;|&#39;/g, "'").replace(/&amp;/g, '&').replace(/\s+/g, ' ');

const explanation = normalizeExplanation(EMBEDDED_EXPLANATION);

const tailoring = (status: Partial<Tailoring['status']> = {}, containers = 1): Tailoring =>
  ({
    metadata: { name: 'example-api', namespace: 'apps', creationTimestamp: '2026-01-01T00:00:00Z' },
    spec: {
      target: { kind: 'Deployment', name: 'example-api' },
      fitProfileRef: { name: 'balanced' },
      writeBack: { repository: 'example/apps', path: 'apps/example-api', type: 'github' },
      paused: false,
    },
    status: {
      lastAnalysis: {
        timestamp: '2026-01-01T00:00:00Z',
        containers: Array.from({ length: containers }, (_, i) => ({
          name: i === 0 ? 'app' : `sidecar-${i}`,
          current: { requests: { cpu: '1', memory: '4Gi' }, limits: { cpu: '2' } },
          recommended: { requests: { cpu: '100m', memory: '2Gi' }, limits: { cpu: '500m' } },
          p95CPU: '80m',
          p99CPU: '120m',
        })),
      },
      ...status,
    },
  }) as unknown as Tailoring;

const HPA_STATUS = {
  autoscalers: [{ kind: 'HorizontalPodAutoscaler', name: 'example-api', minReplicas: 20, maxReplicas: 40, utilizationTargets: [{ resource: 'cpu', averageUtilization: 60 }] }],
  scaling: { replicas: { min: 20, typical: 20, max: 24 }, containers: [{ name: 'app', cpu: { sizing: 'HPAUtilization', perPodUsage: '39m' } }] },
} as unknown as Partial<Tailoring['status']>;

describe('CalculationCard', () => {
  const props = { containers: ['app'], hideAveragePerPod: false };

  test('renders the request and the limit derivations separately', () => {
    const node = <CalculationCard {...props} explanation={explanation} />;
    const t = text(node);
    expect(t).toMatch(/CPU request 100m .*Median over the analysis window of the cpu usage summed over all pods.*780m ÷ 20 replicas = 39m.*39m ÷ 60% = 65m.*max\(65m, rail 100m\) = 100m/);
    expect(t).toMatch(/CPU limit 123m .*P99 CPU usage of the busiest pod.*95m \+ 30% = 123m/);
    expect(t).toContain('Sized so the 60% cpu Utilization target');
    for (const tag of ['Total', 'Average per pod', 'Busiest pod', 'Sartor rule']) expect(t).toContain(tag);
    expect(html(node).match(/<ol/g)).toHaveLength(2);
    expect(t.indexOf('CPU request')).toBeLessThan(t.indexOf('CPU limit'));
  });

  test('shows the warnings of the container for both resources, and names other containers that have some', () => {
    const t = text(<CalculationCard {...props} explanation={explanation} />);
    expect(t).toContain('If its cpu limit throttles it, the measured cpu usage is too low and so is the recommendation.');
    const [app] = explanation.containers;
    const two = { ...explanation, containers: [{ ...app, warnings: [] }, { ...app, name: 'proxy' }] };
    const other = text(<CalculationCard {...props} containers={['app', 'proxy']} explanation={two} />);
    expect(other).toMatch(/There are also warnings for container proxy\s*\./);
    expect(other).not.toContain('lack of signal');
  });

  test('an explanation without warnings or checks shows neither', () => {
    const older = normalizeExplanation({ containers: [{ name: 'app', cpu: { request: { value: '100m' } } }] });
    const t = text(<CalculationCard {...props} explanation={older} />);
    expect(t).not.toContain('Other checks');
    expect(html(<CalculationCard {...props} explanation={older} />)).not.toContain('aria-label="Warnings"');
  });

  test('the other checks leave out what the steps already say', () => {
    expect(otherChecks(explanation, 'app', 'cpu')).toEqual([expect.stringContaining('estimated cpu utilization is 39%')]);
    expect(otherChecks(explanation, 'app', 'memory')).toEqual([expect.stringContaining('leaves room for --max-old-space-size=384')]);
    expect(otherChecks({ ...explanation, policy: { source: 'Atelier+Tailoring', runtimeMemoryCap: 'unavailable' } }, 'app', 'memory').slice(1)).toEqual([
      expect.stringContaining('the server does not read the pod template'),
      'The recommendation policy is set in the Atelier and the Tailoring.',
    ]);
    expect(otherChecks(explanation, 'missing', 'cpu')).toEqual([]);
    expect(text(<CalculationCard {...props} explanation={explanation} />)).toContain('Other checks With the recommended cpu request 100m');
  });

  test('a value without steps shows the server reason', () => {
    const sparse = normalizeExplanation({ containers: [{ name: 'app', cpu: { request: {}, limit: { reason: 'No cpu usage was measured.' } } }] });
    const t = text(<CalculationCard {...props} explanation={sparse} />);
    expect(t).toMatch(/CPU limit not recommended No cpu usage was measured\./);
  });

  test('an analysis without a recorded explanation shows the server reason', () => {
    const t = text(<CalculationCard {...props} explanation={normalizeExplanation(EXPLANATION_NOT_RECORDED_RESPONSE)} />);
    expect(t).toContain('The last analysis did not record an explanation; it is recorded from the next analysis on.');
  });

  test('a container without steps says so', () => {
    const t = text(<CalculationCard {...props} containers={['other']} explanation={explanation} />);
    expect(t).toMatch(/The last analysis has no calculation for container other\s*\./);
  });
});

describe('AutoscalingFitSection', () => {
  const containers = containerResources(tailoring());

  test('form B: today, suggested, evidence, why and advice only', () => {
    const model = autoscalingFitModel(autoscalerContext(HPA_STATUS as Tailoring['status']), containers, explanation.autoscalingFit);
    const t = text(<AutoscalingFitSection model={model} conflicts={[]} />);
    expect(t).toContain('Today');
    expect(t).toContain('Suggested');
    expect(t).toContain('controlledResources: [memory]');
    expect(t).toContain('CPU spiky · peak 2.11× baseline');
    expect(t).toContain('Memory steady · peak 1.13× baseline');
    expect(t).toContain('Add a VPA for memory only, so the HPA keeps CPU');
    expect(t).toContain(ADVICE_ONLY);
    expect(t).not.toMatch(/\bApply\b/);
    expect(html(<AutoscalingFitSection model={model} conflicts={[]} />)).not.toContain('<button');
  });

  test('without suggestions it shows the note instead', () => {
    const model = autoscalingFitModel(autoscalerContext({} as Tailoring['status']), containers, undefined);
    const t = text(<AutoscalingFitSection model={model} conflicts={[]} />);
    expect(t).toContain(NO_SUGGESTION_NOTE);
    expect(t).toContain('Not reported');
    expect(t).not.toContain('Nobody');
  });

  test('lists conflicts', () => {
    const model = autoscalingFitModel(autoscalerContext(HPA_STATUS as Tailoring['status']), containers, undefined);
    expect(text(<AutoscalingFitSection model={model} conflicts={['HPA and VPA both act on cpu']} />)).toContain('HPA and VPA both act on cpu');
  });
});

describe('RecommendationCard', () => {
  const groups = (n: number) => recommendationGroups({ containers: containerResources(tailoring({}, n)), ctx: autoscalerContext({} as Tailoring['status']) });

  test('collapses many containers behind a show-all toggle', () => {
    const t = text(<RecommendationCard groups={groups(40)} limitWarnings={new Set()} vpa={[]} />);
    expect(t).toContain('sidecar-5');
    expect(t).not.toContain(`sidecar-${COLLAPSED_CONTAINERS}`);
    expect(t).toContain('Show all 40 containers');
  });

  test('a single container needs no toggle and shows units', () => {
    const t = text(<RecommendationCard groups={groups(1)} totals="CPU 20 cores → 2 cores" totalsAt="at 20 pods" limitWarnings={new Set(['app'])} vpa={[]} />);
    expect(t).not.toContain('Show all');
    expect(t).toContain('1000m');
    expect(t).toContain('−900m (−90%)');
    expect(t).toContain('CPU 20 cores → 2 cores');
  });

  test('an empty analysis says so', () => {
    expect(text(<RecommendationCard groups={[]} limitWarnings={new Set()} vpa={[]} />)).toContain('The last analysis has no containers.');
  });
});

describe('SummaryCard', () => {
  test('verdict, tiles and warnings', () => {
    const containers = containerResources(tailoring(HPA_STATUS));
    const ctx = autoscalerContext(HPA_STATUS as Tailoring['status']);
    const t = text(
      <SummaryCard
        verdict={verdict(containers, ctx)}
        tiles={summaryTiles(containers, ctx)}
        warnings={[{ key: 'limit', title: 'CPU limit 500m is below the observed max of 600m', detail: ', so the top bursts would be throttled.' }]}
      />,
    );
    expect(t).toContain('CPU request is 10× higher than the HPA needs');
    expect(t).toContain('CPU request · per pod');
    expect(t).toContain('Replicas (HPA 20–40)');
    expect(t).toContain('CPU limit 500m is below the observed max of 600m');
    expect(t).not.toMatch(/[$€£]/);
  });
});

const target = { cluster: 'example-east', namespace: 'apps', name: 'example-api', kind: 'Deployment' };
const points = [
  { timestamp: 1767225600, value: 0.4 },
  { timestamp: 1767225900, value: 0.5 },
];

function withClient(node: ReactNode, setup: (client: QueryClient) => void) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, retryOnMount: false } } });
  setup(client);
  return <QueryClientProvider client={client}>{node}</QueryClientProvider>;
}

describe('UsageSection', () => {
  const containers: ContainerResources[] = containerResources(tailoring());
  const ctx = autoscalerContext({} as Tailoring['status']);
  const key = (aggregation: 'max' | 'avg') => usageQueryOptions(target, 'app', 'cpu', aggregation).queryKey;

  test('the components of one target do not share a chart', () => {
    const of = (component: string) => usageQueryOptions({ ...target, component }, 'app', 'cpu', 'max').queryKey;
    expect(of('hot')).not.toEqual(of('hot-2'));
  });

  test('an older server: busiest pod only, no toggle, a short note', () => {
    const node = withClient(<UsageSection target={target} containers={containers} ctx={ctx} />, (c) => c.setQueryData(key('max'), normalizeUsageSeries(points)));
    expect(text(node)).toContain(LEGACY_USAGE_NOTE);
    expect(text(node)).toContain('Busiest pod');
    expect(html(node)).not.toContain('aria-label="Aggregation"');
  });

  test('a newer server offers the three views', () => {
    const t = text(
      withClient(<UsageSection target={target} containers={containers} ctx={ctx} />, (c) => {
        c.setQueryData(key('max'), normalizeUsageSeries({ ...USAGE_SERIES_RESPONSE, aggregation: 'max' }));
        c.setQueryData(key('avg'), normalizeUsageSeries(USAGE_SERIES_RESPONSE));
      }),
    );
    expect(t).not.toContain(LEGACY_USAGE_NOTE);
    expect(t).toContain('Busiest pod Average per pod Total');
    expect(t).toContain('5-minute rate');
  });

  test('gaps are explained only when the server marks them', () => {
    const between = (gap?: boolean, kind = 'Deployment') => {
      const series = normalizeUsageSeries({ aggregation: 'max', points: [points[0], { timestamp: 1767225700, value: null, gap }, points[1]] });
      const of = { ...target, kind };
      return text(withClient(<UsageSection target={of} containers={containers} ctx={ctx} />, (c) => c.setQueryData(usageQueryOptions(of, 'app', 'cpu', 'max').queryKey, series)));
    };
    expect(between(true)).toContain('no line where no pod had samples for a longer time');
    expect(between(true, 'CronJob')).toContain('no line where no run was going on');
    expect(between()).not.toContain('no line where');
  });

  test('no samples is explained, not drawn as zero', () => {
    const t = text(withClient(<UsageSection target={target} containers={containers} ctx={ctx} />, (c) => c.setQueryData(key('max'), normalizeUsageSeries({ aggregation: 'max', points: [], podCount: [] }))));
    expect(t).toContain('No CPU samples for container app');
    expect(t).not.toContain('0m');
  });
});

describe('Workload page', () => {
  function page(t: Tailoring, setup: (client: QueryClient) => void = () => {}, clusters?: Schemas['Cluster'][], tab = '') {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false, retryOnMount: false } } });
    const path = setTailoring(client, t);
    setup(client);
    return text(
      <QueryClientProvider client={client}>
        <ServerContext value={clusters ? serverState(serverInfo(), { items: clusters }) : { clusters: [], agentsUnavailable: false, showClusters: true }}>
          <MemoryRouter initialEntries={[path + tab]}>
            <Routes>
              <Route path={WORKLOAD_ROUTE} element={<Workload />} />
            </Routes>
          </MemoryRouter>
        </ServerContext>
      </QueryClientProvider>,
    );
  }

  const tab = (path: string, t: Tailoring, setup?: (client: QueryClient) => void) => page(t, setup, undefined, `/${path}`);

  test('the forecast is there without fixed targets, and before the first analysis', () => {
    const w = { cluster: 'example-east', namespace: 'apps', kind: 'Deployment', name: 'example-api', component: undefined };
    const withForecast = (client: QueryClient) =>
      client.setQueryData<Schemas['WorkloadDetail']>(['v2', 'workload', w], (d) => d && { ...d, autoscaling: autoscaling({ targets: [], forecast: scalingForecast() }) });
    const t = tab('scaling', tailoring(HPA_STATUS), withForecast);
    expect(t).toContain('Scaling forecast');
    expect(t).not.toContain('Scaling targets');
    expect(tab('scaling', tailoring({}), withForecast)).toContain('Scaling forecast');
    expect(tab('scaling', tailoring(HPA_STATUS))).not.toContain('Scaling forecast');
  });

  test('what is on which tab', () => {
    const withExplanation = tailoring(HPA_STATUS);
    Object.assign(withExplanation.status.lastAnalysis!, { explanation: EMBEDDED_EXPLANATION });
    const t = tab('sizing', withExplanation);
    const order = ['Over-provisioned', 'Recommendation', 'How it was calculated'].map((s) => t.indexOf(s));
    expect(order.every((i) => i >= 0)).toBe(true);
    expect([...order].sort((a, b) => a - b)).toEqual(order);
    const timeline = page(withExplanation);
    expect(timeline).toMatch(/Timeline Sizing Usage Scaling Settings/);
    expect(timeline).toMatch(/CPU request per pod .* recommended .*Autoscaler HPA/);
    expect(timeline).toContain('Newest first');
    expect(timeline).not.toContain('How it was calculated');
    expect(tab('usage', withExplanation)).toContain('Busiest pod');
    const scaling = tab('scaling', withExplanation);
    expect(scaling).toContain('Autoscaling fit');
    expect(t).toContain('780m ÷ 20 replicas = 39m');
    expect(scaling).toContain(ADVICE_ONLY);
  });

  describe('scaling targets', () => {
    const withTargets = (over: Partial<Schemas['Autoscaling']> = {}) =>
      tab('scaling', tailoring(HPA_STATUS), (client) => {
        client.setQueriesData<Schemas['WorkloadDetail']>({ queryKey: ['v2', 'workload'] }, (w) => w && { ...w, autoscaling: autoscaling(over) });
      });

    test('are left out when the server sends none', () => {
      expect(tab('scaling', tailoring(HPA_STATUS))).not.toContain('Scaling targets');
    });

    test('show the target before and after, the values and the possible saving', () => {
      const t = withTargets();
      expect(t).toMatch(/70% of 1000m → to 700m per pod Can be converted/);
      expect(t).toMatch(/CPU request 1000m 100m 250m/);
      expect(t).toMatch(/−1.5 cores instead of −1 core with the recommendation/);
      expect(t).toContain('This replaces the recommendation and isn’t added to it.');
      expect(t).toContain('Percentages stay as they are until a policy or an override turns converting on.');
    });

    test('do not call it a saving when the recommendation requests less', () => {
      const cost = { reclaimablePerHour: 0, increasePerHour: 0, netPerHour: 0, reclaimablePerMonth: 0, increasePerMonth: 0, netPerMonth: 1 };
      const t = withTargets({ savings: { replicas: 2, cpuCores: 0.6, cost } });
      expect(t).toContain('Converting requests more than the recommendation.');
      expect(t).toContain('−600m −1 core with the recommendation, so +400m');
    });

    test('say that the recommendation includes converted targets', () => {
      const t = withTargets({ utilizationTargets: 'convert', targets: [scalingTarget({ state: 'converted' })], containers: undefined, savings: undefined });
      expect(t).toContain('700m per pod');
      expect(t).toContain('The recommendation and its savings include the converted targets.');
      expect(t).not.toMatch(/Requests with the conversion|undefined/);
    });

    test('show why the server converts nothing', () => {
      const t = withTargets({ utilizationTargets: 'convert', message: 'Write-back to Git is off.' });
      expect(t).toContain('Write-back to Git is off.');
      expect(t).not.toContain('Percentages stay as they are');
    });

    test('say why a target stays', () => {
      const t = withTargets({ targets: [scalingTarget({ state: 'notConvertible', reason: 'NotLowered', after: undefined })], containers: undefined, savings: undefined });
      expect(t).toContain('Converting wouldn’t lower the request.');
      expect(t).not.toMatch(/Requests with the conversion|Percentages stay|undefined/);
    });
  });

  test('a Tailoring that was never analysed', () => {
    const t = page(tailoring({ lastAnalysis: undefined }));
    expect(t).toContain('Not analyzed yet');
    expect(t).not.toMatch(/\b0m\b|NaN|undefined/);
  });

  const condition = (type: string, status: string, reason: string, message: string) => ({ type, status, reason, message });
  const OK = [condition('TargetFound', 'True', 'TargetFound', 'Target workload found'), condition('Analyzed', 'True', 'AnalysisComplete', 'Resource analysis completed'), condition('Ready', 'True', 'Ready', 'Recommendations calculated')];

  test('shows no status warning when all conditions are fine, or on a server without them', () => {
    expect(page(tailoring({ conditions: OK }))).not.toMatch(/Analysis warning|Git write-back|Not ready|The last analysis failed/);
    expect(page(tailoring({ conditions: [condition('Ready', 'True', 'Paused', 'Tailoring is paused')] }))).not.toContain('Tailoring is paused');
  });

  test.each([
    ['Analyzed', 'True', 'InvalidAnalysisWindow', 'The last 7 days were analyzed instead.', 'Analysis warning (InvalidAnalysisWindow) : The last 7 days were analyzed instead.'],
    ['Analyzed', 'True', 'FitProfileFallback', 'FitProfile not found.', 'Analysis warning (FitProfileFallback) : FitProfile not found.'],
    ['Analyzed', 'False', 'MetricsQueryError', 'timeout', 'The last analysis failed (MetricsQueryError) : timeout'],
    ['TargetFound', 'False', 'TargetNotFound', 'Deployment not found', 'Target workload not found (TargetNotFound) : Deployment not found'],
    ['TargetFound', 'False', 'TargetHasNoPods', 'no Pending or Running pods', 'The workload has no pods (TargetHasNoPods) : no Pending or Running pods'],
    ['TargetFound', 'False', 'TargetNotReported', 'no series', "The metrics don't have the workload (TargetNotReported) : no series"],
    ['Ready', 'False', 'PodsDisagree', 'Pods report different requests', 'Not ready (PodsDisagree) : Pods report different requests'],
    ['Ready', 'True', 'Ignored', 'nothing written to Git', 'Git write-back (Ignored) : nothing written to Git'],
    ['Ready', 'True', 'Ready', 'Recommendations calculated. Check pull request #5 before merging it', 'Git write-back : Recommendations calculated. Check pull request #5 before merging it'],
  ])('shows %s=%s (%s) with the message of the server', (type, status, reason, message, shown) => {
    const conditions = [...OK.filter((c) => c.type !== type), condition(type, status, reason, message)];
    expect(page(tailoring({ conditions }))).toContain(shown);
    const never = page(tailoring({ lastAnalysis: undefined, conditions }));
    expect(never).toContain('Not analyzed yet');
    expect(never).toContain(shown);
  });

  test('an open pull request with values that may be too low', () => {
    const prWarning = "Check pull request #1 before merging it: it lowers the cpu request of container app from 200m to 120m. The reason: <b>$& isn't comparable</b>.";
    const ready = (rest = '') => ({ prNumber: 1, prState: 'open', prWarning, conditions: [OK[0], OK[1], condition('Ready', 'True', 'Ready', `Recommendations calculated${rest}. ${prWarning}`)] });
    for (const over of [ready(), { ...ready(), lastAnalysis: undefined }]) {
      const t = page(tailoring(over));
      expect(t).toMatch(/PR #1 open.*Needs attention Check the open pull request before you merge it : Check pull request #1 before merging it: it lowers the cpu request/);
      expect(t).toContain("&lt;b&gt;$& isn't comparable&lt;/b&gt;");
      expect(t.match(/before merging it/g)).toHaveLength(1);
      expect(t).not.toContain('Git write-back');
    }
    expect(page(tailoring(ready('. The cooldown is not over')))).toContain('Git write-back : Recommendations calculated. The cooldown is not over');
    expect(page(tailoring({ prNumber: 1, prState: 'open' }))).not.toContain('Check the open pull request');
  });

  test('only a raw error is shortened, not what Sartor says before a merge', () => {
    const end = 'The reason: the scaling target in Git is not the one in the cluster.';
    const prWarning = `Check pull request #1 before merging it: ${'it lowers the memory request of container app, and the query has no peak for it. '.repeat(4)}${end}`;
    const own = page(tailoring({ prNumber: 1, prState: 'open', prWarning, conditions: OK }));
    expect(own).toContain(end);
    expect(own).not.toContain('A query needs more memory');
    const failed = page(tailoring({ conditions: [OK[0], condition('Analyzed', 'False', 'MetricsQueryError', `client error: 422: query exceeded the memory limit ${'max by (container) '.repeat(20)}`)] }));
    expect(failed).toContain('A query needs more memory than the metrics backend allows. Details');
  });

  test('says when only the requests of a change are live', () => {
    const waiting = (status: string) => [...OK, condition('AutoscalerNotUpdated', status, 'RequestsOnly', 'The requests of !7 are live, but not the scaling target.')];
    expect(page(tailoring({ conditions: waiting('True') }))).toContain('Only the requests of the last change are live : The requests of !7 are live, but not the scaling target.');
    expect(page(tailoring({ conditions: waiting('False') }))).not.toContain('Only the requests of the last change');
  });

  test('a missing target is named once when Ready repeats it', () => {
    const missing = (type: string, message = 'Deployment not found') => condition(type, 'False', 'TargetNotFound', message);
    const same = page(tailoring({ conditions: [missing('Ready'), OK[1], missing('TargetFound')] }));
    expect(same).toContain('Target workload not found (TargetNotFound) : Deployment not found');
    expect(same).not.toContain('Not ready');
    const different = page(tailoring({ conditions: [missing('Ready', 'other message'), OK[1], missing('TargetFound')] }));
    expect(different).toContain('Not ready (TargetNotFound) : other message');
  });

  test('an unnamed container', () => {
    const t = tailoring();
    t.status.lastAnalysis!.containers![0].name = '';
    for (const path of ['', '/sizing', '/usage', '/scaling']) expect(page(t, undefined, undefined, path)).not.toMatch(/NaN|undefined/);
  });

  test('an analysis without a recorded explanation shows the server reason on both tabs', () => {
    const withExplanation = tailoring(HPA_STATUS);
    Object.assign(withExplanation.status.lastAnalysis!, { explanation: EXPLANATION_NOT_RECORDED_RESPONSE });
    for (const path of ['sizing', 'scaling']) expect(tab(path, withExplanation).match(/did not record an explanation/g)).toHaveLength(1);
  });

  test('an analysis that predates explanations says so on both tabs, without asking for a newer server', () => {
    for (const path of ['sizing', 'scaling']) {
      const t = tab(path, tailoring(HPA_STATUS));
      expect(t.match(/did not record an explanation/g)).toHaveLength(1);
      expect(t).not.toContain('newer Sartor server');
    }
  });

  test('a very long name still renders', () => {
    const long = tailoring();
    long.metadata.name = `example-api-${'x'.repeat(200)}`;
    for (const path of ['', '/sizing', '/usage', '/scaling', '/settings']) expect(() => page(long, undefined, undefined, path)).not.toThrow();
  });

  test('with several clusters the breadcrumb and the header name the cluster', () => {
    const t = page(tailoring(), () => {}, [cluster('example-east'), cluster('example-west')]);
    expect(t).toContain('Workloads / example-east example-api');
    expect(t).toContain('cluster example-east');
  });

  test('a cluster whose agent is away has a note with the age of the data', () => {
    const away = cluster('example-east', { agent: agent('unreachable', { lastSeenAt: '2026-01-01T00:00:00Z' }) });
    expect(page(tailoring(), (c) => c.setQueryData(['v2', 'clusters'], { items: [away] }, { updatedAt: Date.parse('2026-01-01T05:00:00Z') }), [away, cluster('example-west')])).toContain('example-east (unreachable, last contact 5 hours ago)');
  });

  test('the breadcrumb is Workloads / name, and the namespace is in the sentence', () => {
    const t = page(tailoring(), () => {}, [cluster('example-east')]);
    expect(t).toContain('Workloads example-api Deployment in namespace apps.');
    expect(t).not.toContain('example-east');
    expect(t).toContain('namespace apps');
  });
});

describe('FitProfileDetail page', () => {
  const fitProfile: Schemas['FitProfile'] = {
    cluster: 'example-east',
    namespace: 'sartor',
    name: 'conservative-percentile',
    strategy: 'percentile',
    displayName: 'Conservative Percentile',
    priority: 0,
    workloads: 0,
    validation: { strategyValid: true, parametersValid: true, checkedAt: '2026-01-05T00:00:00Z' },
  };

  test('the breadcrumb is Fit Profiles / name, and the namespace is shown on the page', () => {
    const t = text(
      withClient(
        <MemoryRouter initialEntries={['/clusters/example-east/namespaces/sartor/fit-profiles/conservative-percentile']}>
          <Routes>
            <Route path="/clusters/:cluster/namespaces/:namespace/fit-profiles/:name" element={<FitProfileDetail />} />
          </Routes>
        </MemoryRouter>,
        (c) =>
          c.setQueryData(['v2', 'fit-profile', { cluster: 'example-east', namespace: 'sartor', name: 'conservative-percentile' }], fitProfile),
      ),
    );
    expect(t).toContain('Fit Profiles Conservative Percentile');
    expect(t).not.toContain('Fit Profiles / sartor');
    expect(t).toContain('Namespace sartor');
  });
});

describe('CompactSelect', () => {
  test('is a styled combobox, not a visible native select, labelled by its label and showing the selected option', () => {
    const markup = html(<CompactSelect label="Window" value="168h" options={USAGE_WINDOWS} onChange={() => {}} />);
    expect(markup).not.toMatch(/<select(?![^>]*aria-hidden="true")/);
    expect(markup).toContain('role="combobox"');
    const labelId = markup.match(/<span id="([^"]+)"[^>]*>Window<\/span>/)?.[1];
    expect(labelId).toBeDefined();
    expect(markup).toContain(`aria-labelledby="${labelId}"`);
    expect(text(<CompactSelect label="Window" value="168h" options={USAGE_WINDOWS} onChange={() => {}} />)).toContain('7 days');
  });

  test('an unnamed option', () => {
    expect(text(<CompactSelect label="Container" value="" options={['', 'app']} onChange={() => {}} />)).toContain('(unnamed)');
  });
});

describe('errors of the server', () => {
  test('say when trying again can help', () => {
    expect(errorMessage(new ProblemError('The agent of north is not connected here', 503, 'agent_unavailable'))).toBe('The agent of north is not connected here. Try again if the server runs several replicas.');
    expect(errorMessage(new ProblemError('', 503, 'metrics_unavailable'))).toBe('The metrics backend could not be reached. Try again.');
  });
});
