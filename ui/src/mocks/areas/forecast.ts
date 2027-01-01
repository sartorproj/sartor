import { randomNumbers } from '../fleet.ts';
import type { MockContext, Schemas } from '../types.ts';

const STEP = 5 / 60;
const CPU_PER_POD = 0.7;
const MIN = 2;
const MAX = 12;

const LIMITS: Schemas['ForecastLimits'] = { maxErrorPercent: 20, maxExtraPodHoursPercent: 15 };

/** The workload that KEDA scales on CPU, and whose load repeats every day. */
export function autoscalingOf(w: Schemas['Workload'], { ago }: MockContext): Schemas['Autoscaling'] | undefined {
  if (w.name !== 'catalog') return undefined;
  return {
    utilizationTargets: 'keep',
    cpuRequestFloor: 'scalingPoint',
    targets: [],
    forecast: {
      mode: 'write',
      state: 'ready',
      reasons: [],
      method: 'sameTime',
      errorPercent: 11.8,
      limits: LIMITS,
      lead: { minutes: 6, source: 'measured', pods: 41, waitedForNode: 3 },
      replay: { from: ago(178), to: ago(10), badMinutesBefore: 212, badMinutesAfter: 31, podHoursBefore: 1200, podHoursAfter: 1304, extraPodHoursPercent: 8.7, extraCost: { perMonth: 38, currency: 'USD' } },
      pods: 7,
      checkedAt: ago(10),
      forecastAt: ago(0.5),
      trigger: {
        state: 'read',
        url: 'http://sartor-agent-forecast.sartor-system.svc:8089/v1/shop/catalog',
        lastReadAt: ago(0.05),
        answer: { pods: 7, reason: 'Forecast', validUntil: ago(-23.5) },
        fallback: false,
        fallbackSupported: true,
      },
    },
  };
}

export function forecastSeries(w: Schemas['Workload'], { ago, fleet }: MockContext): Schemas['ScalingForecastSeries'] {
  if (w.name !== 'catalog') return { measured: [], forecast: [], checks: [] };
  const random = randomNumbers(23);
  /** Quiet at night, with the most to do in the evening. */
  const load = (hoursAgo: number) => 2.8 - 2.1 * Math.cos(((new Date(fleet.now - hoursAgo * 3_600_000).getTime() % 86_400_000) / 86_400_000) * 2 * Math.PI - 0.9);
  const podsFor = (cores: number) => Math.min(MAX, Math.max(MIN, Math.ceil(cores / CPU_PER_POD)));
  const times = (from: number) => Array.from({ length: 288 }, (_, i) => from - i * STEP);
  return {
    cpuPerPod: CPU_PER_POD,
    minReplicas: MIN,
    maxReplicas: MAX,
    measured: times(24.5).map((at) => {
      const cpuCores = +(load(at) * (0.93 + 0.14 * random())).toFixed(3);
      return { time: ago(at), cpuCores, pods: podsFor(cpuCores), forecastCpuCores: +load(at).toFixed(3) };
    }),
    forecast: times(0.5).map((at) => ({ time: ago(at), cpuCores: +load(at).toFixed(3), pods: podsFor(load(at)), podsAhead: podsFor(Math.max(load(at), load(at - 0.1))) })),
    checks: Array.from({ length: 30 }, (_, i): Schemas['ScalingForecastSeries']['checks'][number] => {
      const errorPercent = +(10 + 4 * random() + (i > 21 ? (i - 21) * 2.5 : 0)).toFixed(1);
      const extraPodHoursPercent = +(7 + 4 * random()).toFixed(1);
      const good = errorPercent <= LIMITS.maxErrorPercent;
      return {
        day: ago(10 + i * 24).slice(0, 10),
        state: good ? 'ready' : 'notGoodEnough',
        reasons: good ? [] : [{ code: 'NotAccurate', message: `The forecast was off by ${errorPercent}% on average.` }],
        method: 'sameTime',
        errorPercent,
        limits: LIMITS,
        replay: { from: ago(178 + i * 24), to: ago(10 + i * 24), badMinutesBefore: 190 + (i % 7) * 9, badMinutesAfter: 24 + (i % 5) * 4, podHoursBefore: 1200, podHoursAfter: +(12 * (100 + extraPodHoursPercent)).toFixed(0), extraPodHoursPercent },
      };
    }),
  };
}
