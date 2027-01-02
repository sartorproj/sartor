import { expect, test } from '@playwright/test';
import type { ScenarioName } from '../src/mocks/scenarios';
import { besideNavigation, open, problems, SIZES, type Theme, type View } from './open';

const WORKLOAD = '/clusters/prod-east/namespaces/shop/workloads/Deployment/checkout-api';

/** One of each kind of page. The name is the one of its picture. */
const PAGES: Record<string, string> = {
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
  'alert-incomplete': '/alerts/alr_1',
  incidents: '/incidents',
  integrations: '/integrations',
  integration: '/integrations/kargo',
  'alert-routes': '/integrations/routes',
  'alert-route': '/integrations/routes/payments-on-call',
  'sign-in': '/sign-in',
  approvals: '/changes?phase=approval',
  approval: '/changes/chg_26',
};

/** Pages that have something to show only where people sign in. */
const SCENARIOS: Partial<Record<string, ScenarioName>> = { emptying: 'draining', people: 'person', groups: 'person', 'personal-tokens': 'person', 'sign-in': 'signedout', approvals: 'person', approval: 'person' };

const VIEWS = (['light', 'dark'] as Theme[]).flatMap((theme) => (Object.keys(SIZES) as Array<keyof typeof SIZES>).map((size) => ({ theme, size })));

for (const [name, path] of Object.entries(PAGES)) {
  for (const view of VIEWS) {
    test(`${name}, ${view.size}, ${view.theme}`, async ({ page }) => {
      const errors: string[] = [];
      page.on('pageerror', (e) => errors.push(e.message));
      await open(page, path, { ...view, scenario: SCENARIOS[name] });
      // The dark phone has nothing that the other three don't show, and pictures make the repository large.
      if (view.size === 'wide' || view.theme === 'light') await expect.soft(page).toHaveScreenshot(`${name}-${view.size}-${view.theme}.png`, await besideNavigation(page));
      expect.soft(await problems(page)).toEqual([]);
      expect.soft(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth), 'wider than the screen').toBeLessThanOrEqual(0);
      expect(errors).toEqual([]);
    });
  }
}

/** What a page looks like when something is missing. */
const STATES: Array<[name: string, path: string, view: View]> = [
  ['empty-home', '/', { scenario: 'empty' }],
  ['empty-workloads', '/workloads', { scenario: 'empty' }],
  ['empty-savings', '/savings', { scenario: 'empty' }],
  ['empty-not-followed', '/workloads/not-followed', { scenario: 'empty' }],
  ['limited-savings', '/savings', { scenario: 'limited' }],
  ['one-workloads', '/workloads', { scenario: 'one' }],
  ['empty-changes', '/changes', { scenario: 'empty' }],
  ['filtered-changes', '/changes?q=nothing-like-this', {}],
  ['new-workload', '/clusters/prod-east/namespaces/platform/workloads/Deployment/event-relay', {}],
  ['starved-workload', '/clusters/prod-east/namespaces/payments/workloads/Deployment/fraud-scoring', {}],
  ['applying', '/changes/without-git', { scenario: 'applying' }],
  ['applying-phone', '/changes/without-git', { scenario: 'applying', size: 'phone' }],
  ['applying-dark', '/changes/without-git', { scenario: 'applying', theme: 'dark' }],
  ['applying-off', '/changes/without-git', {}],
  ['applying-change', '/changes/chg_2', { scenario: 'applying' }],
  ['applying-automatic', '/changes/chg_3', { scenario: 'applying' }],
  ['applying-cluster', '/clusters/staging', { scenario: 'applying' }],
  ['applying-undone', '/changes/chg_4', { scenario: 'applying' }],
  ['applying-approval', '/changes/chg_7', { scenario: 'applying' }],
  ['applying-new-policy', '/new-policy', { scenario: 'applying' }],
  ['risky-pull-request', '/clusters/prod-east/namespaces/shop/workloads/Deployment/cart', {}],
  ['missing-workload', '/clusters/prod-east/namespaces/shop/workloads/Deployment/nothing-here', {}],
  ['empty-node-blockers', '/node-blockers', { scenario: 'empty' }],
  ['filtered-node-blockers', '/node-blockers?search=nothing-like-this', {}],
  ['nodb-node-blockers', '/node-blockers', { scenario: 'nodb' }],
  ['emptying-off', '/node-blockers/emptying?cluster=prod-east', {}],
  ['emptying-runs', '/node-blockers/emptying?cluster=prod-west', { scenario: 'draining' }],
  ['emptying-dry-run', '/node-blockers/emptying?cluster=staging', { scenario: 'draining' }],
  ['emptying-clusters', '/node-blockers/emptying', { scenario: 'draining' }],
  ['emptying-away', '/node-blockers/emptying?cluster=prod-west', { scenario: 'draining-trouble' }],
  ['emptying-held', '/node-blockers/emptying?cluster=prod-east', { scenario: 'draining-trouble' }],
  ['nodb-policies', '/policies', { scenario: 'nodb' }],
  ['viewer-policies', '/policies', { scenario: 'viewer' }],
  ['viewer-access', '/access', { scenario: 'viewer' }],
  ['nodb-audit', '/audit', { scenario: 'nodb' }],
  ['norights-home', '/', { scenario: 'norights' }],
  ['approver-home', '/', { scenario: 'approver' }],
  ['restored-home', '/', { scenario: 'restored' }],
  ['nogroups-home', '/', { scenario: 'nogroups' }],
  ['sign-in-refused', '/sign-in?error=denied&provider=main', { scenario: 'signedout' }],
  ['sign-in-expired', '/sign-in', { scenario: 'expired' }],
  ['certificate-access', '/access', { scenario: 'certificate' }],
  ['own-approval', '/changes/chg_16', { scenario: 'person' }],
  ['restored-groups', '/groups', { scenario: 'restored' }],
  ['restored-access', '/access', { scenario: 'restored' }],
  ['restored-audit', '/audit', { scenario: 'restored' }],
  ['limited-costs', '/savings/costs', { scenario: 'limited' }],
  ['down-home', '/', { scenario: 'down' }],
  ['old-home', '/', { scenario: 'old' }],
  ['empty-alerts', '/alerts', { scenario: 'empty' }],
  ['nodb-alerts', '/alerts', { scenario: 'nodb' }],
  ['limited-incidents', '/incidents', { scenario: 'limited' }],
  ['previous-integrations', '/integrations', { scenario: 'previous' }],
  ['hostile-alert', '/alerts/alr_5', { size: 'phone' }],
  ['viewer-alert', '/alerts/alr_0', { scenario: 'viewer' }],
  ['fresh', '/', { scenario: 'fresh' }],
  ['fresh-admin', '/', { scenario: 'fresh-admin' }],
  ['fresh-nometrics', '/', { scenario: 'fresh-nometrics' }],
  ['fresh-noatelier', '/', { scenario: 'fresh-noatelier' }],
  ['fresh-settings', '/settings', { scenario: 'fresh' }],
  ['failing-settings', '/settings', { scenario: 'fresh-nometrics' }],
  ['fresh-policies', '/policies', { scenario: 'fresh-admin' }],
  ['viewer-new-cluster', '/new-cluster', { scenario: 'viewer' }],
  ['missing-cluster', '/clusters/nothing-here', {}],
  ['missing-page', '/nothing-here', {}],
];

test('Home tells an admin about an expired certificate, and the page for signing in does not', async ({ page }) => {
  await open(page, '/', { scenario: 'certificate' });
  await page.getByRole('button', { name: /^Show \d+ more$/ }).click();
  await expect(page.getByText('The certificate of Partner login has expired', { exact: true })).toBeVisible();
  expect(await problems(page)).toEqual([]);
  await open(page, '/sign-in', { scenario: 'expired' });
  await expect(page.getByRole('link', { name: 'Sign in with Partner login' })).toBeVisible();
  await expect(page.getByText('certificate')).toHaveCount(0);
});

for (const [name, path, view] of STATES) {
  test(`${name}`, async ({ page }) => {
    await open(page, path, view);
    await expect.soft(page).toHaveScreenshot(`state-${name}.png`, await besideNavigation(page));
    expect(await problems(page)).toEqual([]);
  });
}
