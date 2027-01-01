import { accessRoutes } from './areas/access.ts';
import { alertsRoutes } from './areas/alerts.ts';
import { applyingRoutes } from './areas/applying.ts';
import { drainingRoutes } from './areas/draining.ts';
import { fleetRoutes } from './areas/fleet.ts';
import { integrationsRoutes } from './areas/integrations.ts';
import { nodesRoutes } from './areas/nodes.ts';
import { savingsRoutes } from './areas/savings.ts';
import { setupRoutes } from './areas/setup.ts';
import { makeFleet } from './fleet.ts';
import { SCENARIOS, type ScenarioName } from './scenarios.ts';
import { problem, type MockRoute } from './types.ts';

export const ROUTES: MockRoute[] = [...applyingRoutes, ...drainingRoutes, ...fleetRoutes, ...savingsRoutes, ...setupRoutes, ...alertsRoutes, ...nodesRoutes, ...integrationsRoutes, ...accessRoutes];

const BASE = '/api/v2';

/** The parts of a path that differ, or undefined when it is another one. */
export function matchPath(pattern: string, path: string): Record<string, string> | undefined {
  const names = pattern.split('/');
  const parts = path.split('/');
  if (names.length !== parts.length) return undefined;
  const params: Record<string, string> = {};
  for (const [i, name] of names.entries()) {
    if (name.startsWith(':')) params[name.slice(1)] = decodeURIComponent(parts[i]);
    else if (name !== parts[i]) return undefined;
  }
  return params;
}

export interface MockRequest {
  method: string;
  /** With the query, as `/api/v2/workloads?cluster=staging`. */
  url: string;
  body?: unknown;
}

/** Answers like a server that is in the state of the scenario. Nothing is saved. */
export function handle({ method, url, body }: MockRequest, name: ScenarioName, now = Date.now()): Response {
  const scenario = SCENARIOS[name];
  const { pathname, searchParams } = new URL(url, 'http://mock');
  if (!pathname.startsWith(`${BASE}/`) || ('server' in scenario && scenario.server === 'old')) return new Response('404 page not found', { status: 404, headers: { 'content-type': 'text/plain' } });
  if ('server' in scenario && scenario.server === 'down') return problem(503, 'database_unavailable', 'The database is not available, so API keys cannot be checked');

  const path = pathname.slice(BASE.length);
  if ('server' in scenario && scenario.server === 'signedOut' && path !== '/auth/session') return problem(401, 'sign_in_required', 'Sign in first');
  if (scenario.caller.role === 'none' && !['/auth/session', '/server-info'].includes(path)) return problem(403, 'forbidden', 'You have no rights here yet');

  const ago = (hours: number) => new Date(now - hours * 3_600_000).toISOString();
  for (const route of ROUTES) {
    const params = (route.method ?? 'GET') === method ? matchPath(route.path, path) : undefined;
    if (!params) continue;
    const answer = route.answer({ params, query: searchParams, body, scenario, ago, fleet: makeFleet(scenario, now, ago) });
    return answer instanceof Response ? answer : Response.json(answer);
  }
  return method === 'GET' ? problem(501, 'not_implemented', 'The mock server does not know this endpoint') : problem(501, 'not_implemented', 'The mock server cannot change anything here');
}
