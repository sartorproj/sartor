import { describe, expect, test } from 'bun:test';
import { squarify } from './treemap';

const area = (r: { width: number; height: number }) => r.width * r.height;

describe('squarify', () => {
  test('tiles the container with areas proportional to the weights', () => {
    const values = [6, 6, 4, 3, 2, 2, 1];
    const rects = squarify(values, (v) => v, 1.5);
    expect(rects).toHaveLength(values.length);
    const total = values.reduce((a, b) => a + b, 0);
    for (const r of rects) {
      expect(area(r) / 10000).toBeCloseTo(r.item / total, 6);
      expect(r.left).toBeGreaterThanOrEqual(-1e-9);
      expect(r.top).toBeGreaterThanOrEqual(-1e-9);
      expect(r.left + r.width).toBeLessThanOrEqual(100 + 1e-9);
      expect(r.top + r.height).toBeLessThanOrEqual(100 + 1e-9);
    }
    expect(rects.reduce((s, r) => s + area(r), 0)).toBeCloseTo(10000, 6);
  });

  test('tiles do not overlap', () => {
    const rects = squarify([5, 4, 3, 2, 1, 1, 1], (v) => v, 4);
    for (let i = 0; i < rects.length; i++) {
      for (let j = i + 1; j < rects.length; j++) {
        const a = rects[i];
        const b = rects[j];
        const overlapX = Math.min(a.left + a.width, b.left + b.width) - Math.max(a.left, b.left);
        const overlapY = Math.min(a.top + a.height, b.top + b.height) - Math.max(a.top, b.top);
        expect(overlapX <= 1e-9 || overlapY <= 1e-9).toBe(true);
      }
    }
  });

  test('leaves out weights that are not positive finite numbers', () => {
    const rects = squarify([3, 0, -2, NaN, Infinity, 1], (v) => v);
    expect(rects.map((r) => r.item)).toEqual([3, 1]);
  });

  test('copes with an empty list, a single item and extreme ratios', () => {
    expect(squarify([], (v: number) => v)).toEqual([]);
    expect(squarify([7], (v) => v)).toEqual([{ item: 7, left: 0, top: 0, width: 100, height: 100 }]);
    const rects = squarify([1e12, 1e-6], (v) => v, NaN);
    expect(rects).toHaveLength(2);
    for (const r of rects) expect(Number.isFinite(r.width) && Number.isFinite(r.height)).toBe(true);
  });
});
