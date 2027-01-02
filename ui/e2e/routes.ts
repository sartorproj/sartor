import type { ScenarioName } from '../src/mocks/scenarios';

const WORKLOAD = '/clusters/prod-east/namespaces/shop/workloads/Deployment/checkout-api';

/** Representative routes for foundation coverage (matches `pages.spec.ts`). */
export const FOUNDATION_PAGES: Record<string, string> = {
  home: '/',
  clusters: '/clusters',
  cluster: '/clusters/prod-west',
  'new-cluster': '/new-cluster',
  workloads: '/workloads',
  workload: WORKLOAD,
  'workload-sizing': `${WORKLOAD}/sizing`,
  'workload-usage': `${WORKLOAD}/usage`,
  'workload-scaling': `${WORKLOAD}/scaling`,
  'workload-forecast': '/clusters/prod-east/namespaces/shop/workloads/Deployment/catalog/scaling',
  'workload-settings': `${WORKLOAD}/settings`,
  changes: '/changes',
  change: '/changes/chg_4',
  policies: '/policies',
  'new-policy': '/new-policy',
  policy: '/policies/production-guardrails',
  overrides: '/overrides',
  'fit-profiles': '/fitprofiles',
  'fit-profile': '/clusters/prod-east/namespaces/sartor-system/fit-profiles/balanced',
  savings: '/savings',
  'not-followed': '/workloads/not-followed',
  'left-out': '/workloads/left-out',
  'node-blockers': '/node-blockers',
  nodes: '/node-blockers/nodes',
  emptying: '/node-blockers/emptying?cluster=prod-east',
  costs: '/savings/costs',
  generator: '/generator',
  access: '/access',
  'access-rule': '/access/shop-operators',
  people: '/people',
  groups: '/groups',
  'personal-tokens': '/personal-tokens',
  audit: '/audit',
  settings: '/settings',
  alerts: '/alerts',
  alert: '/alerts/alr_0',
  incidents: '/incidents',
  integrations: '/integrations',
  integration: '/integrations/kargo',
  'alert-routes': '/integrations/routes',
  'alert-route': '/integrations/routes/payments-on-call',
  'sign-in': '/sign-in',
  approval: '/changes/chg_26',
};

export const FOUNDATION_SCENARIOS: Partial<Record<string, ScenarioName>> = {
  emptying: 'draining',
  people: 'person',
  groups: 'person',
  'personal-tokens': 'person',
  'sign-in': 'signedout',
  approval: 'person',
  'new-access-rule': 'person',
};

export { WORKLOAD };