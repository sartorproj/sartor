import { expect, test } from 'bun:test';
import { handle, ROUTES } from './handle.ts';
import { SCENARIOS, type ScenarioName } from './scenarios.ts';

/*
 * The types alone let wrong values through: where the specification has a plain text with its values
 * only in the description, as "`ok`, `overProvisioned`, `underProvisioned` or `unknown`", any text fits.
 */

interface Schema {
  $ref?: string;
  allOf?: Schema[];
  oneOf?: Schema[];
  anyOf?: Schema[];
  type?: string | string[];
  nullable?: boolean;
  enum?: unknown[];
  format?: string;
  description?: string;
  required?: string[];
  properties?: Record<string, Schema>;
  additionalProperties?: boolean | Schema;
  items?: Schema;
  minimum?: number;
  maximum?: number;
}

interface Response {
  $ref?: string;
  content?: Record<string, { schema?: Schema }>;
}

const SPEC = Bun.YAML.parse(await Bun.file(new URL('../../api/v2.yaml', import.meta.url)).text()) as {
  paths: Record<string, Record<string, { responses: Record<string, Response> }>>;
  components: Record<string, Record<string, unknown>>;
};

const NOW = Date.parse('2026-12-30T14:00:00Z');

const deref = <T extends { $ref?: string }>(value: T): T => {
  if (!value.$ref) return value;
  const [, , kind, name] = value.$ref.split('/');
  return deref(SPEC.components[kind][name] as T);
};

/** The properties of a schema and of all it is made of. */
function parts(schema: Schema): Schema[] {
  const own = deref(schema);
  return [own, ...(own.allOf ?? []).flatMap(parts)];
}

const typeOf = (value: unknown) => (value === null ? 'null' : Array.isArray(value) ? 'array' : typeof value);

function problems(value: unknown, schema: Schema, at: string): string[] {
  const all = parts(schema);
  const choices = all.flatMap((s) => s.oneOf ?? s.anyOf ?? []);
  if (choices.length > 0) {
    const tries = choices.map((choice) => problems(value, choice, at));
    return tries.some((found) => found.length === 0) ? [] : tries[0];
  }
  const types = all.flatMap((s) => s.type ?? []);
  if (value === null) return types.includes('null') || all.some((s) => s.nullable) ? [] : [`${at}: null`];
  const type = typeOf(value);
  if (types.length > 0 && !types.includes(type) && !(type === 'number' && types.includes('integer') && Number.isInteger(value))) return [`${at}: ${type} instead of ${types.join(' or ')}`];

  const found: string[] = [];
  if (type === 'string' || type === 'number') {
    for (const s of all) {
      if (s.enum && !s.enum.includes(value)) found.push(`${at}: ${JSON.stringify(value)} is not one of ${s.enum.join(', ')}`);
      if (s.format === 'date-time' && Number.isNaN(Date.parse(value as string))) found.push(`${at}: ${JSON.stringify(value)} is not a time`);
      if (typeof value === 'number' && (value < (s.minimum ?? -Infinity) || value > (s.maximum ?? Infinity))) found.push(`${at}: ${value} is out of range`);
    }
    const listed = type === 'string' && !all.some((s) => s.enum) ? valuesIn(all.map((s) => s.description ?? '').join(' ')) : [];
    if (listed.length > 1 && !listed.includes(value as string)) found.push(`${at}: ${JSON.stringify(value)} is not one of ${listed.join(', ')}, as the description says`);
  }
  if (Array.isArray(value)) {
    const items = all.find((s) => s.items)?.items;
    if (items) value.forEach((item) => found.push(...problems(item, items, `${at}[]`)));
  } else if (type === 'object') {
    const properties: Record<string, Schema> = Object.assign({}, ...all.map((s) => s.properties ?? {}));
    const rest = all.map((s) => s.additionalProperties).find((s) => s !== undefined);
    for (const name of all.flatMap((s) => s.required ?? [])) if ((value as Record<string, unknown>)[name] === undefined) found.push(`${at}.${name}: missing`);
    for (const [name, inner] of Object.entries(value as Record<string, unknown>)) {
      if (inner === undefined) continue;
      if (Object.hasOwn(properties, name)) found.push(...problems(inner, properties[name], `${at}.${name}`));
      else if (typeof rest === 'object') found.push(...problems(inner, rest, `${at}.*`));
      else if (!rest && Object.keys(properties).length > 0) found.push(`${at}.${name}: not in the specification`);
    }
  }
  return found;
}

/** Values that a description lists. Those after "such as" are only examples, one alone is something else, and where there can be others any text fits. */
const valuesIn = (description: string): string[] => (/such as|\bname\b|`id` of|^The id of|^As in|there can be others/i.test(description) ? [] : [...description.matchAll(/`([A-Za-z][\w.]*)`/g)].map((m) => m[1]));

/** What newer servers send and the copy of the specification doesn't have yet. Remove it after an update of `api/v2.yaml`. */
const NEWER = new Set<string>();

const ask = (path: string, scenario: ScenarioName) => handle({ method: 'GET', url: `/api/v2${path}` }, scenario, NOW);

type Item = Record<string, string>;

/** Paths with everything that the answers of the lists have. `/changes/:change` takes the ids or names of `/changes`. */
async function pathsOf(route: string, scenario: ScenarioName): Promise<string[]> {
  if (!route.includes(':')) return [route];
  const [parent, rest] = route.split('/:');
  const [name] = rest.split('/');
  const list = route.includes('/workloads/:kind/') ? '/workloads' : route.includes('/fit-profiles/') ? '/fit-profiles' : parent;
  const answer = ask(list, scenario);
  if (!answer.ok) return [];
  const { items } = (await answer.json()) as { items: Item[] };
  return items.map((item) => {
    const values: Item = list === parent ? { [name]: item.id ?? item.name } : item;
    return route.replace(/:(\w+)/g, (_, part: string) => encodeURIComponent(values[part]));
  });
}

const tested = new Set<string>();

for (const scenario of Object.keys(SCENARIOS) as ScenarioName[]) {
  test(`the answers are as in the specification: ${scenario}`, async () => {
    const found = new Set<string>();
    for (const route of ROUTES) {
      if ((route.method ?? 'GET') !== 'GET') continue;
      const path = route.path.replace(/:(\w+)/g, '{$1}');
      const operation = SPEC.paths[path]?.get;
      if (!operation) {
        found.add(`${path}: not in the specification`);
        continue;
      }
      for (const url of await pathsOf(route.path, scenario)) {
        const answer = ask(url, scenario);
        if (!answer.headers.get('content-type')?.includes('json')) continue;
        const { content } = deref(operation.responses[answer.status] ?? operation.responses.default ?? {});
        const schema = Object.values(content ?? {})[0]?.schema;
        if (!schema) found.add(`${path}: no answer with status ${answer.status}`);
        else for (const problem of problems(await answer.json(), schema, `${path} ${answer.status}`)) if (!NEWER.has(problem)) found.add(problem);
        tested.add(route.path);
      }
    }
    expect([...found]).toEqual([]);
  });
}

test('every endpoint had an answer to compare', () => {
  expect(ROUTES.filter((route) => (route.method ?? 'GET') === 'GET' && !tested.has(route.path)).map((route) => route.path)).toEqual([]);
});

test('a wrong value is found, also where only the description has the right ones', async () => {
  const [workload] = ((await ask('/workloads', 'full').json()) as { items: Item[] }).items;
  const schema = { $ref: '#/components/schemas/Workload' };
  expect(problems(workload, schema, 'w')).toEqual([]);
  expect(problems({ ...workload, provisioning: 'under' }, schema, 'w')).toEqual(['w.provisioning: "under" is not one of ok, overProvisioned, underProvisioned, unknown, as the description says']);
  expect(problems({ ...workload, kind: undefined, extra: 1, paused: 'no' }, schema, 'w').sort()).toEqual(['w.extra: not in the specification', 'w.kind: missing', 'w.paused: string instead of boolean']);
});
