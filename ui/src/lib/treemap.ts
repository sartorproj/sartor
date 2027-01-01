export interface TreemapRect<T> {
  item: T;
  /** Position and size in percent of the container. */
  left: number;
  top: number;
  width: number;
  height: number;
}

interface Weighted<T> {
  item: T;
  area: number;
}

function worst<T>(row: Weighted<T>[], side: number): number {
  let sum = 0;
  let max = 0;
  let min = Infinity;
  for (const r of row) {
    sum += r.area;
    max = Math.max(max, r.area);
    min = Math.min(min, r.area);
  }
  const s2 = sum * sum;
  const side2 = side * side;
  return Math.max((side2 * max) / s2, s2 / (side2 * min));
}

/**
 * Squarified treemap layout (Bruls, Huizing and van Wijk) of items weighted by
 * `weight`, for a container `aspect` times wider than high. Items with a weight
 * that is not a positive finite number are left out. Returns percentages.
 */
export function squarify<T>(items: T[], weight: (item: T) => number, aspect = 1): TreemapRect<T>[] {
  const ratio = Number.isFinite(aspect) && aspect > 0 ? aspect : 1;
  const weighted = items
    .map((item) => ({ item, w: weight(item) }))
    .filter((x) => Number.isFinite(x.w) && x.w > 0)
    .sort((a, b) => b.w - a.w);
  const total = weighted.reduce((s, x) => s + x.w, 0);
  if (weighted.length === 0 || !(total > 0) || !Number.isFinite(total)) return [];

  const W = ratio;
  const H = 1;
  const scale = (W * H) / total;
  const queue: Weighted<T>[] = weighted.map((x) => ({ item: x.item, area: x.w * scale }));
  const out: TreemapRect<T>[] = [];
  let x = 0;
  let y = 0;
  let w = W;
  let h = H;

  const place = (row: Weighted<T>[]) => {
    const sum = row.reduce((s, r) => s + r.area, 0);
    if (w >= h) {
      const colWidth = h > 0 ? sum / h : 0;
      let cy = y;
      for (const r of row) {
        const rh = colWidth > 0 ? r.area / colWidth : 0;
        out.push({ item: r.item, left: (x / W) * 100, top: (cy / H) * 100, width: (colWidth / W) * 100, height: (rh / H) * 100 });
        cy += rh;
      }
      x += colWidth;
      w -= colWidth;
    } else {
      const rowHeight = w > 0 ? sum / w : 0;
      let cx = x;
      for (const r of row) {
        const rw = rowHeight > 0 ? r.area / rowHeight : 0;
        out.push({ item: r.item, left: (cx / W) * 100, top: (y / H) * 100, width: (rw / W) * 100, height: (rowHeight / H) * 100 });
        cx += rw;
      }
      y += rowHeight;
      h -= rowHeight;
    }
  };

  let row: Weighted<T>[] = [];
  while (queue.length > 0) {
    const side = Math.min(w, h);
    const next = queue[0];
    if (row.length === 0 || worst([...row, next], side) <= worst(row, side)) {
      row.push(next);
      queue.shift();
    } else {
      place(row);
      row = [];
    }
  }
  if (row.length > 0) place(row);
  return out;
}
