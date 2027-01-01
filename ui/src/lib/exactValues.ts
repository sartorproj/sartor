import type { Schemas } from './v2/client';

type Change = Schemas['Change'];

export interface ExactValue {
  what: string;
  before: string;
  /** Undefined when the change leaves it as it is. */
  after?: string;
}

export const RESOURCES = { cpu: 'CPU', memory: 'Memory' } as const;

/** The values of a change as they are applied, without rounding or other units. */
export function exactValues({ before, written }: Pick<Change, 'before' | 'written'>): Array<{ container: string; values: ExactValue[] }> {
  const old = new Map(before.map((c) => [c.name, c]));
  return written.map((c) => ({
    container: c.name,
    values: (['requests', 'limits'] as const).flatMap((kind) => {
      const [from, to]: Array<Record<string, string | undefined>> = [old.get(c.name)?.[kind] ?? {}, c[kind] ?? {}];
      return [...new Set([...Object.keys(RESOURCES), ...Object.keys(from), ...Object.keys(to)])]
        .filter((name) => from[name] !== undefined || to[name] !== undefined)
        .map((name) => ({ what: `${Object.hasOwn(RESOURCES, name) ? RESOURCES[name as keyof typeof RESOURCES] : name} ${kind === 'requests' ? 'request' : 'limit'}`, before: from[name] ?? 'none', after: to[name] }));
    }),
  }));
}
