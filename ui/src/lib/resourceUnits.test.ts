import { describe, expect, test } from 'bun:test';
import { formatCpu, formatMemoryBytes, formatPercentChange, formatRatio, formatTotal, GIB, MIB, memoryUnitFor, seriesToBase } from './resourceUnits';

describe('formatCpu', () => {
  test.each([
    [2, '2000m'],
    [0.25, '250m'],
    [0.0045, '4.5m'],
    [1.2345, '1235m'],
    [-0.15, '−150m'],
  ])('%p cores is %p', (cores, text) => {
    expect(formatCpu(cores)).toBe(text);
  });

  test('never prints a bare 0m for a tiny value', () => {
    expect(formatCpu(0.0004)).not.toBe('0m');
  });

  test('has no thousands separator', () => {
    expect(formatCpu(12.5)).not.toContain(',');
  });
});

describe('memory', () => {
  test('picks Mi under a GiB and Gi above', () => {
    expect(memoryUnitFor(512 * MIB)).toBe('Mi');
    expect(memoryUnitFor(512 * MIB, 3 * GIB)).toBe('Gi');
  });

  test('formats both sides of a row in one unit', () => {
    const unit = memoryUnitFor(512 * MIB, 2 * GIB);
    expect(formatMemoryBytes(512 * MIB, unit)).toBe('0.5Gi');
    expect(formatMemoryBytes(2 * GIB, unit)).toBe('2Gi');
  });

  test('converts the endpoint MiB to bytes', () => {
    expect(seriesToBase('memory', 1024)).toBe(GIB);
    expect(seriesToBase('cpu', 0.5)).toBe(0.5);
  });
});

describe('totals and changes', () => {
  test('workload totals switch to cores', () => {
    expect(formatTotal('cpu', 20)).toBe('20 cores');
    expect(formatTotal('cpu', 0.4)).toBe('400m');
  });

  test('percent change is signed and undefined without a base', () => {
    expect(formatPercentChange(1, 0.1)).toBe('−90%');
    expect(formatPercentChange(1, 1.5)).toBe('+50%');
    expect(formatPercentChange(0, 1)).toBeUndefined();
    expect(formatPercentChange(undefined, 1)).toBeUndefined();
  });

  test('ratios', () => {
    expect(formatRatio(10)).toBe('10×');
    expect(formatRatio(3.24)).toBe('3.2×');
  });
});
