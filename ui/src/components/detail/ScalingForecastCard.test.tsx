import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { MemoryRouter } from 'react-router';
import { ProblemError, type Schemas } from '@/lib/v2/client';
import { scalingForecastQuery } from '@/lib/v2/queries';
import { scalingForecast } from '@/lib/v2/testFixtures';
import { ForecastTrigger } from './ForecastTrigger';
import { ScalingForecastCard } from './ScalingForecastCard';

const target = { cluster: 'example-east', namespace: 'apps', kind: 'Deployment', name: 'example-api', component: undefined };
const limits = { maxErrorPercent: 20, maxExtraPodHoursPercent: 15 };

function card(over: Partial<Schemas['ScalingForecast']> = {}, series?: Partial<Schemas['ScalingForecastSeries']> | Error) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, retryOnMount: false } } });
  const { queryKey } = scalingForecastQuery(target);
  if (series instanceof Error) client.getQueryCache().build(client, { queryKey }).setState({ status: 'error', error: series, fetchStatus: 'idle' });
  else if (series) client.setQueryData(queryKey, { measured: [], forecast: [], checks: [], ...series });
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <ScalingForecastCard target={target} forecast={scalingForecast(over)} />
      </MemoryRouter>
    </QueryClientProvider>,
  )
    .replace(/<[^>]+>/g, ' ')
    .replace(/\s+/g, ' ');
}

describe('ScalingForecastCard', () => {
  test('says that nothing scales on it, unless there is a trigger', () => {
    expect(card({}, {})).toContain('Nothing scales on this forecast.');
    expect(card({ mode: 'write', trigger: { state: 'read' } }, {})).not.toContain('Nothing scales');
    expect(card({ trigger: { state: 'leftOver' } }, {})).not.toContain('Nothing scales');
  });

  test('links the open pull request only while the trigger waits for it', () => {
    const html = (state: Schemas['ForecastTrigger']['state'], url?: string) => renderToStaticMarkup(<ForecastTrigger trigger={{ state }} pullRequest={{ label: 'MR !7', url }} />);
    expect(html('proposed', 'https://git.example.com/7')).toContain('href="https://git.example.com/7"');
    expect(html('proposed')).not.toContain('<a');
    expect(html('read', 'https://git.example.com/7')).not.toContain('MR !7');
  });

  test('all reasons', () => {
    const t = card({ state: 'notCovered', reasons: [{ code: 'PlainHPA', message: '' }, { code: 'ScalesToZero', message: 'It scales to zero.' }], replay: undefined }, {});
    expect(t).toContain('Not possible');
    expect(t).toContain('A forecast needs a ScaledObject.');
    expect(t).toContain('It scales to zero.');
    expect(t).toContain('There is no forecast to show yet');
  });

  test('good enough although over a limit', () => {
    const t = card({ errorPercent: 26 }, {});
    expect(t).toContain('Good enough');
    expect(t).toContain('so above 30% average error');
    expect(t).not.toContain('passed all checks. ');
  });

  test('checks with their own limits, and the earlier forecast only when there is one', () => {
    const checks = [
      { day: '2026-01-08', state: 'ready', reasons: [], errorPercent: 26, limits },
      { day: '2026-01-07', state: 'notGoodEnough', reasons: [{ code: 'NotAccurate', message: '' }], errorPercent: 34, limits: { ...limits, maxErrorPercent: 10 } },
    ] as Schemas['ScalingForecastSeries']['checks'];
    const point = { time: '2026-01-08T09:55:00Z', cpuCores: 2, pods: 3 };
    const t = card({}, { checks, measured: [point] });
    expect(t).toContain('26% / 20%');
    expect(t).toContain('34% / 10%');
    expect(t).toContain('Jan 8 Good enough');
    expect(t).toContain('The forecast was too far off.');
    expect(t).not.toContain('For the past');
    expect(card({}, { measured: [{ ...point, forecastCpuCores: 2.1 }] })).toContain('For the past, it shows what was forecast early enough');
  });

  test('an error of the endpoint keeps the rest', () => {
    const t = card({}, new ProblemError('Boom', 500));
    expect(t).toContain('212 → 31 min');
    expect(t).toMatch(/Could not load the forecast: Boom.*Retry/);
  });
});
