import { describe, expect, test } from 'bun:test';
import { formatMoney, priceSourceText, unitPriceText } from './pricing';

describe('formatMoney', () => {
  test('uses the currency of the prices', () => {
    expect(formatMoney(1663.52, 'USD')).toBe('$1,664');
    expect(formatMoney(48900, 'USD')).toBe('$48.9K');
    expect(formatMoney(2.4, 'EUR')).toBe('€2.40');
    expect(formatMoney(-34.24, 'USD')).toBe('−$34');
    expect(formatMoney(0.038955, 'USD', 4)).toBe('$0.0390');
    expect(formatMoney(0, 'USD')).toBe('$0');
  });

  test('never guesses a currency', () => {
    expect(formatMoney(1663.52)).toBe('1,664');
    expect(formatMoney(-0.038955, undefined, 4)).toBe('−0.0390');
    expect(formatMoney(12.5, 'credits')).toBe('12.5 credits');
  });

  test('has a dash for what is not a number', () => {
    for (const value of [undefined, null, NaN, Infinity]) expect(formatMoney(value, 'USD')).toBe('—');
    expect(formatMoney(2e18, 'USD')).toBe('$2.0e18');
    expect(formatMoney(2e18, 'EUR')).toBe('2.0e18 EUR');
  });
});

describe('price source', () => {
  test('names the table, OpenCost or the Atelier', () => {
    expect(priceSourceText({ source: 'static', provider: 'aws', region: 'eu-west-1', asOf: '2026-12-28' })).toMatch(/^AWS on-demand list prices for eu-west-1, read .*2026/);
    expect(priceSourceText({ source: 'opencost', asOf: '2026-12-28' })).toMatch(/^Prices from OpenCost, computed .*2026/);
    expect(priceSourceText({ source: 'override' })).toBe('Prices set in the Atelier');
    expect(priceSourceText({ source: 'static', provider: 'example-cloud', asOf: 'last week' })).toBe('example-cloud on-demand list prices, read last week');
    expect(priceSourceText({})).toBe('Prices from the Sartor server');
  });

  test('lists only the prices there are', () => {
    expect(unitPriceText({ cpuPricePerCoreHour: 0.04, memPricePerGiBHour: 0.005, currency: 'USD' })).toBe('$0.0400 per core and $0.0050 per GiB an hour');
    expect(unitPriceText({ memPricePerGiBHour: 0.005 })).toBe('0.0050 per GiB an hour');
    expect(unitPriceText({ note: 'none' })).toBe('');
  });
});
