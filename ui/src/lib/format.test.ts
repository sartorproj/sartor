import { describe, expect, test } from 'bun:test';
import {
  changeTone,
  displayText,
  pluralCount,
  formatUsd,
  formatAmount,
  formatChangePercent,
  formatCount,
  formatSignedAmount,
  requestChangePercent,
} from './format';

const GARBAGE: unknown[] = [undefined, null, NaN, Infinity, -Infinity, '12', {}, [], true, () => 1];
const BROKEN = /NaN|Infinity|undefined|null|\[object/;

describe('formatAmount', () => {
  test.each([
    [0, '0'],
    [1184, '1,184'],
    [412.6, '413'],
    [14, '14.0'],
    [6.84, '6.8'],
    [0.25, '0.25'],
    [0.005, '0.005'],
    [0.0001, '<0.001'],
    [-0.0001, '>−0.001'],
    [-7.25, '−7.3'],
    [12_345_678, '12.3M'],
    [4.2e12, '4.2T'],
    [1.5e18, '1.5e18'],
    [Number.MAX_VALUE, '1.8e308'],
    [Number.MIN_VALUE, '<0.001'],
  ])('%p → %p', (value, text) => {
    expect(formatAmount(value)).toBe(text);
  });

  test('garbage becomes a dash', () => {
    for (const v of GARBAGE) expect(formatAmount(v as number)).toBe('—');
  });
});

describe('formatSignedAmount', () => {
  test.each([
    [1.6, '+1.6'],
    [-7.2, '−7.2'],
    [0, '0'],
    [0.0001, '<+0.001'],
    [-2e9, '−2B'],
  ])('%p → %p', (value, text) => {
    expect(formatSignedAmount(value)).toBe(text);
  });
});

describe('formatChangePercent', () => {
  test.each([
    [-35, '−35.0%'],
    [12.54, '+12.5%'],
    [0, '0.0%'],
    [0.01, '<+0.1%'],
    [-0.01, '>−0.1%'],
    [1234.5, '+1,235%'],
    [123_456, '+123.5K%'],
  ])('%p → %p', (value, text) => {
    expect(formatChangePercent(value)).toBe(text);
  });

  test('null and garbage become a dash', () => {
    for (const v of GARBAGE) expect(formatChangePercent(v as number)).toBe('—');
  });
});

describe('requestChangePercent and changeTone', () => {
  test('a saving of requests is a negative change and green', () => {
    expect(requestChangePercent(35)).toBe(-35);
    expect(changeTone(requestChangePercent(35))).toBe('good');
  });

  test('an increase is a positive change and amber', () => {
    expect(requestChangePercent(-20)).toBe(20);
    expect(changeTone(20)).toBe('warn');
  });

  test('null stays null and is neutral', () => {
    expect(requestChangePercent(null)).toBeNull();
    expect(requestChangePercent(NaN)).toBeNull();
    expect(requestChangePercent(0)).toBe(0);
    expect(changeTone(null)).toBe('neutral');
    expect(changeTone(0)).toBe('neutral');
  });
});

describe('formatCount and displayText', () => {
  test('counts are grouped integers', () => {
    expect(formatCount(1234.4)).toBe('1,234');
    expect(formatCount(NaN)).toBe('—');
  });

  test('displayText keeps strings and finite numbers only', () => {
    expect(displayText('  example-app ')).toBe('example-app');
    expect(displayText(3)).toBe('3');
    expect(displayText('')).toBe('—');
    expect(displayText({}, '?')).toBe('?');
  });

  test('pluralCount pluralises and treats non-counts as zero', () => {
    expect(pluralCount(1, 'Tailoring')).toBe('1 Tailoring');
    expect(pluralCount(12345, 'Tailoring')).toBe('12,345 Tailorings');
    expect(pluralCount(-3, 'Tailoring')).toBe('0 Tailorings');
    expect(pluralCount('7', 'Tailoring')).toBe('0 Tailorings');
  });

  test('formatUsd stays short at any magnitude', () => {
    expect(formatUsd(12.4)).toBe('$12.40');
    expect(formatUsd(0)).toBe('$0.00');
    expect(formatUsd(0.0042, 4)).toBe('$0.0042');
    expect(formatUsd(3518.6)).toBe('$3.52K');
    expect(formatUsd(1e12)).toBe('$1T');
    expect(formatUsd(-5)).toBe('−$5.00');
    expect(formatUsd(1e300)).toBe('$1.0e300');
    expect(formatUsd('12')).toBe('—');
  });

  test('no helper ever prints NaN, Infinity, undefined, null or [object Object]', () => {
    for (const v of GARBAGE) {
      const out = [formatAmount, formatSignedAmount, formatChangePercent, formatCount].map((f) => f(v as number));
      out.push(displayText(v), pluralCount(v, 'Tailoring'), formatUsd(v));
      for (const s of out) expect(s).not.toMatch(BROKEN);
    }
  });
});
