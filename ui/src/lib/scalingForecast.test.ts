import { describe, expect, test } from 'bun:test';
import { checkRows, extraText, forecastFootnote, forecastState, forecastTiles, hourTicks, loadRows, methodText, overLimitText, reasonText } from './scalingForecast';
import type { Schemas } from './v2/client';
import { draftsOf, GUARDRAIL_FIELDS, parseDrafts, SETTING_FIELDS, settingValue } from './sizing';
import { scalingForecast } from './v2/testFixtures';

type Series = Schemas['ScalingForecastSeries'];

const replay = scalingForecast().replay!;
const limits = { maxErrorPercent: 20, maxExtraPodHoursPercent: 15 };
const tile = (over: Partial<Schemas['ScalingForecast']>, label: string) => forecastTiles(scalingForecast(over)).find((t) => t.label === label);

test('fewer pod hours have a real minus sign, and zero has no sign', () => {
  const extra = (extraPodHoursPercent: number) => extraText({ ...replay, extraPodHoursPercent });
  expect([-12.4, -2.84, -0.04, 0, 2.84].map(extra)).toEqual(['−12%', '−2.8%', '0%', '0%', '+2.8%']);
});

describe('names', () => {
  test('the message of the server comes before the own text', () => {
    expect(reasonText({ code: 'NoKeda', message: 'KEDA is missing in example-east.' })).toBe('KEDA is missing in example-east.');
    expect(reasonText({ code: 'NoKeda', message: '' })).toBe('KEDA isn’t installed in the cluster.');
  });

  test('values of a newer server stay readable', () => {
    expect(reasonText({ code: 'SomethingNew', message: '' } as unknown as Schemas['ForecastReason'])).toBe('SomethingNew');
    expect(forecastState('somethingNew')).toEqual({ label: 'somethingNew', tone: 'neutral', text: '' });
    expect(forecastState('constructor').label).toBe('constructor');
    expect(methodText('prophet')).toBe('prophet');
  });
});

describe('over a limit but still good enough', () => {
  test('says why, with the value at which it pauses', () => {
    const error = overLimitText({ state: 'ready', errorPercent: 26, limits, replay });
    expect(error).toContain('Over the limit for average error,');
    expect(error).toContain('so above 30% average error.');
    expect(overLimitText({ state: 'ready', errorPercent: 26, limits: { maxErrorPercent: 25, maxExtraPodHoursPercent: 5 }, replay })).toContain('above 35% average error or above 15% extra pod hours.');
  });

  test('nothing at the limit, below it, without values or in another state', () => {
    expect(overLimitText({ state: 'ready', errorPercent: 20, limits, replay: { ...replay, extraPodHoursPercent: 15 } })).toBeUndefined();
    expect(overLimitText({ state: 'ready', limits })).toBeUndefined();
    expect(overLimitText({ state: 'paused', errorPercent: 45, limits, replay })).toBeUndefined();
    expect(overLimitText({ state: 'notGoodEnough', errorPercent: 25, limits, replay })).toBeUndefined();
  });
});

describe('tiles', () => {
  test('what the forecast would have done', () => {
    expect(forecastTiles(scalingForecast()).map((t) => `${t.label}: ${t.value}`)).toEqual([
      'Time with too few pods: 212 → 31 min',
      'Extra pod hours: +8.7%',
      'Average error: 12%',
      'Looks ahead: 6 min',
      'Pods by the forecast: 7',
    ]);
    expect(tile({ errorPercent: 26 }, 'Average error')).toMatchObject({ tone: 'warn', note: 'limit 20%' });
    expect(tile({}, 'Average error')?.tone).toBeUndefined();
  });

  test('the cost can be negative and without a currency', () => {
    const cost = (extraCost: Schemas['ForecastReplay']['extraCost']) => tile({ replay: { ...replay, extraCost } }, 'Cost of the extra pods');
    expect(cost({ perMonth: 38, currency: 'USD' })?.value).toBe('$38 a month');
    expect(cost({ perMonth: 38 })?.value).toBe('38.0 a month');
    expect(cost({ perMonth: -12, currency: 'EUR' })).toMatchObject({ value: '−€12 a month', note: 'less than without the forecast' });
    expect(cost(undefined)).toBeUndefined();
  });

  test('only what is known', () => {
    const bare = { mode: 'show', state: 'checking', reasons: [], limits } as Schemas['ScalingForecast'];
    expect(forecastTiles(bare)).toEqual([]);
    expect(forecastFootnote(bare)).toBe('');
    expect(tile({ lead: { minutes: 10, source: 'default', pods: 2, waitedForNode: 0 } }, 'Looks ahead')?.note).toBe('assumed, too few starts measured');
    expect(tile({ pods: 0 }, 'Pods by the forecast')?.value).toBe('0');
  });
});

describe('rows of the charts', () => {
  const at = (minutes: number) => new Date(Date.parse('2026-01-08T10:00:00Z') + minutes * 60_000).toISOString();
  const series = (over: Partial<Series>): Series => ({ measured: [], forecast: [], checks: [], ...over });

  test('the earlier forecast lies over the measured load', () => {
    const rows = loadRows(
      series({
        measured: [{ time: at(-10), cpuCores: 2, pods: 3 }, { time: at(-5), cpuCores: 2.5, pods: 4, forecastCpuCores: 2.2 }],
        forecast: [{ time: at(0), cpuCores: 3, podsAhead: 5 }] as Series['forecast'],
      }),
    );
    expect(rows.map((r) => [r.measured, r.forecast])).toEqual([[2, null], [2.5, 2.2], [undefined, 3]]);
  });

  test('times without data break the line', () => {
    const rows = loadRows(series({ measured: [at(-60), at(-55), at(-5)].map((time) => ({ time, cpuCores: 1, pods: 1 })) }));
    expect(rows.map((r) => r.measured)).toEqual([1, 1, null, 1]);
  });

  test('each check keeps the limits of its day, and days without one break the line', () => {
    const check = (day: string, maxErrorPercent: number) => ({ day, state: 'ready', reasons: [], errorPercent: 10, limits: { ...limits, maxErrorPercent } }) as Series['checks'][number];
    const rows = checkRows([check('2026-01-08', 30), check('2026-01-05', 20), check('2026-01-04', 20)]);
    expect(rows.map((r) => [r.error, r.errorLimit])).toEqual([[10, 20], [10, 20], [null, null], [10, 30]]);
    expect(rows[0].extra).toBeNull();
  });

  test('ticks are full hours', () => {
    const from = new Date(2026, 0, 8, 10, 20).getTime();
    expect(hourTicks(from, from + 24 * 3600_000, 6).map((t) => new Date(t).getHours())).toEqual([12, 18, 0, 6]);
  });
});

describe('settings', () => {
  const setting = (value: string) => parseDrafts(SETTING_FIELDS, { ...draftsOf(SETTING_FIELDS, {}), 'autoscaling.forecast': value }, {}).value;
  const guardrail = (value: string) => parseDrafts(GUARDRAIL_FIELDS, { ...draftsOf(GUARDRAIL_FIELDS, {}), maxForecastErrorPercent: value }, {});

  test('off, show and write can be chosen', () => {
    expect(SETTING_FIELDS.find((f) => f.path === 'autoscaling.forecast')?.options?.map((o) => o.value)).toEqual(['off', 'show', 'write']);
    expect(setting('show')).toEqual({ autoscaling: { forecast: 'show' } });
    expect(setting('write')).toEqual({ autoscaling: { forecast: 'write' } });
    expect(setting('')).toEqual({});
    expect(settingValue('autoscaling.forecast', 'show')).toBe('Only show it');
  });

  test('the age is in whole hours, up to a day', () => {
    const age = (value: string) => parseDrafts(GUARDRAIL_FIELDS, { ...draftsOf(GUARDRAIL_FIELDS, {}), maxForecastAgeHours: value }, {});
    expect(age('6')).toMatchObject({ value: { maxForecastAgeHours: 6 }, errors: {} });
    for (const wrong of ['0', '25', '1.5']) expect(Object.keys(age(wrong).errors)).toEqual(['maxForecastAgeHours']);
    expect(settingValue('guardrails.maxForecastAgeHours', 6)).toBe('6 h');
  });

  test('limits are whole percentages', () => {
    expect(guardrail('25')).toMatchObject({ value: { maxForecastErrorPercent: 25 }, errors: {} });
    for (const wrong of ['0', '51', '2.5']) expect(Object.keys(guardrail(wrong).errors)).toEqual(['maxForecastErrorPercent']);
  });
});
