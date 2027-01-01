import { expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import type { SavingsAmounts } from '@/lib/api';
import { NetSavings } from './NetSavings';

const amounts = (cores: number, gib: number, money?: number) => ({ cpu: { netCores: cores }, memory: { netGiB: gib }, ...(money !== undefined && { cost: { netPerMonth: money } }) }) as SavingsAmounts;
/** The colour of each amount. */
const colours = (totals?: SavingsAmounts) => [...renderToStaticMarkup(<NetSavings totals={totals} currency="USD" />).matchAll(/text-(good|warn|muted-foreground)">([^<,]+)</g)].map(([, colour, text]) => `${text} ${colour}`);

test('each amount has the colour of its own sign', () => {
  expect(colours(amounts(3, -8, 40))).toEqual(['$40/month good', '3.0 cores good', '−8.0 GiB warn']);
  expect(colours(amounts(-3, 8, -40))).toEqual(['−$40/month warn', '−3.0 cores warn', '8.0 GiB good']);
  expect(colours(amounts(0, 0, 0)).every((c) => c.endsWith('muted-foreground'))).toBe(true);
  expect(colours(amounts(2, -1))).toEqual(['2.0 cores good', '−1.0 GiB warn']);
  expect(colours(undefined)).toEqual(['— muted-foreground']);
});
