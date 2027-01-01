import type { components } from '../lib/v2/schema.d.ts';
import type { MockFleet } from './fleet.ts';
import type { Scenario } from './scenarios.ts';

export type Schemas = components['schemas'];

export interface MockContext {
  /** From the path: `/changes/:change` gives `change`. */
  params: Record<string, string>;
  query: URLSearchParams;
  /** The JSON of a request that has one. */
  body: unknown;
  scenario: Scenario;
  fleet: MockFleet;
  /** Some hours ago as the API writes times; negative for later. */
  ago: (hours: number) => string;
}

export interface MockRoute {
  /** GET when it isn't given. */
  method?: string;
  /** Below `/api/v2`, with `:name` for a part that differs. The first route that fits answers. */
  path: string;
  /** An object of the API, or `problem(…)`. */
  answer: (context: MockContext) => object;
}

/** An error as the API sends it. */
export const problem = (status: number, code: string, detail: string): Response =>
  new Response(JSON.stringify({ title: code, status, code, detail } satisfies Schemas['Problem']), { status, headers: { 'content-type': 'application/problem+json' } });
