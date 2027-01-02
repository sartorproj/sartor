import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { FitGauge } from './FitGauge';

describe('FitGauge', () => {
  test('unknown use shows dashed indicator, not a zero bar', () => {
    const html = renderToStaticMarkup(<FitGauge requested={4} recommended={2} />);
    expect(html).toContain('Used amount unknown');
    expect(html).toContain('border-dashed');
    expect(html).not.toContain('bg-primary/80');
  });

  test('zero use is shown when explicitly known', () => {
    const html = renderToStaticMarkup(<FitGauge used={0} requested={4} recommended={2} />);
    expect(html).toContain('Used 0');
    expect(html).toContain('bg-primary/80');
  });
});