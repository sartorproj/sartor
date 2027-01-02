import { expect, test, type Page } from '@playwright/test';
import type { Schemas } from '../src/mocks/types';
import { open, problems, SIZES } from './open';

/** Emptying nodes as it is used. The mock server saves nothing, so these answers do. */

type Draining = Schemas['ClusterDraining'];
interface Sent {
  method: string;
  path: string;
  body: unknown;
}

const PATH = (cluster: string) => `/node-blockers/emptying?cluster=${cluster}`;
const PERSON: Schemas['AuditActor'] = { kind: 'person', name: 'Sam Rivera' };

/** `after` is the answer to what is sent, and from then on that of the page. */
async function answer(page: Page, after: (now: Draining, sent: Sent) => Draining = (now) => now, refuse?: { status: number; code: string; detail: string }) {
  const sent: Sent[] = [];
  let state: Draining | undefined;
  const control = { sent, set: (next: (now: Draining) => Draining) => (state = next(state!)) };
  await page.route(/\/api\/v2\/clusters\/[^/]+\/(draining|drains)/, async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname.replace('/api/v2', '');
    state ??= (await (await route.fetch({ method: 'GET', url: request.url().replace(/\/(draining|drains).*/, '/draining'), postData: undefined })).json()) as Draining;
    if (request.method() === 'GET') return route.fulfill({ json: state });
    const body = { method: request.method(), path, body: request.postDataJSON() as unknown };
    sent.push(body);
    if (refuse) return route.fulfill({ status: refuse.status, contentType: 'application/problem+json', json: { type: 'about:blank', title: 'Conflict', ...refuse } });
    state = after(state, body);
    return route.fulfill({ json: state });
  });
  return control;
}

test.afterEach(({ page }) => page.unrouteAll({ behavior: 'ignoreErrors' }));

for (const size of Object.keys(SIZES) as Array<keyof typeof SIZES>) {
  test(`what is approved is the plan on the page, ${size}`, async ({ page }) => {
    const { sent } = await answer(page, (now) => ({ ...now, current: { ...now.current!, approval: { ...now.current!.approval!, state: 'approved', decision: { by: PERSON, at: now.current!.checkedAt, comment: 'Go' } } } }));
    await open(page, PATH('prod-east'), { scenario: 'draining', size });
    const plan = page.getByRole('region', { name: 'Plan for node-a7' });
    await expect(plan.getByRole('listitem').filter({ hasText: 'Fits on' })).toHaveCount(3);
    await expect(plan.getByText('Loses what is in cache')).toBeVisible();
    await plan.getByLabel('Comment').fill('Go');
    await plan.getByRole('button', { name: 'Approve this plan' }).click();
    await expect(plan.getByText('Approved, begins soon')).toBeVisible();
    await expect(plan.getByText(/Approved by Sam Rivera .*Go/)).toBeVisible();
    expect(sent).toEqual([{ method: 'POST', path: '/clusters/prod-east/drains/drn_1/approve', body: { digest: 'sha256:5d2c1f0e', comment: 'Go' } }]);
    expect(await problems(page)).toEqual([]);
  });
}

test('a plan that changed meanwhile can’t be approved, and the new one comes on request', async ({ page }) => {
  const server = await answer(page, undefined, { status: 409, code: 'change_differs', detail: 'the plan is another one' });
  await open(page, PATH('prod-east'), { scenario: 'draining' });
  await expect(page.getByRole('button', { name: 'Approve this plan' })).toBeVisible();
  server.set((now) => ({ ...now, current: { ...now.current!, plan: { ...now.current!.plan, evict: now.current!.plan.evict.slice(0, 1) }, approval: { ...now.current!.approval!, digest: 'sha256:other' } } }));
  await page.getByRole('button', { name: 'Approve this plan' }).click();
  await expect(page.getByText('This plan is old')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Approve this plan' })).toHaveCount(0);
  await expect(page.getByText('Fits on')).toHaveCount(3);
  await page.getByRole('button', { name: 'Show it as it is now' }).click();
  await expect(page.getByText('Fits on')).toHaveCount(1);
  await expect(page.getByRole('button', { name: 'Approve this plan' })).toBeVisible();
});

test('rejecting needs a reason', async ({ page }) => {
  const { sent } = await answer(page, (now) => ({ ...now, current: undefined }));
  await open(page, PATH('prod-east'), { scenario: 'draining' });
  await page.getByRole('button', { name: 'Keep the node' }).click();
  await expect(page.getByText('Say why you reject it')).toBeVisible();
  expect(sent).toEqual([]);
  await page.getByLabel('Comment').fill('Busy week');
  await page.getByRole('button', { name: 'Keep the node' }).click();
  await expect.poll(() => sent).toEqual([{ method: 'POST', path: '/clusters/prod-east/drains/drn_1/reject', body: { digest: 'sha256:5d2c1f0e', comment: 'Busy week' } }]);
});

test('emptying is stopped after a question that says what stays', async ({ page }) => {
  const { sent } = await answer(page, (now) => ({ ...now, current: { ...now.current!, stop: { by: PERSON, at: now.current!.checkedAt, message: 'Alerts' } } }));
  await open(page, PATH('prod-west'), { scenario: 'draining' });
  await page.getByRole('button', { name: 'Stop', exact: true }).click();
  const dialog = page.getByRole('dialog', { name: 'Stop emptying node-b3?' });
  await expect(dialog).toContainText('Pods that were evicted stay where they are');
  expect(await problems(page)).toEqual([]);
  expect(sent).toEqual([]);
  await dialog.getByLabel('Why').fill('Alerts');
  await dialog.getByRole('button', { name: 'Stop and uncordon' }).click();
  await expect(page.getByText('Is asked to stop')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Stop', exact: true })).toHaveCount(0);
  expect(sent).toEqual([{ method: 'POST', path: '/clusters/prod-west/drains/drn_2/stop', body: { message: 'Alerts' } }]);
});

test('an admin turns on a dry run, and limits that the server refuses can’t be saved', async ({ page }) => {
  const { sent } = await answer(page, (now, { body }) => ({ ...now, settings: body as Draining['settings'], settingsBy: PERSON, settingsAt: '2026-12-30T14:00:00Z' }));
  await open(page, PATH('prod-east'));
  await expect(page.getByText('Sartor empties no nodes here')).toBeVisible();
  await page.getByRole('button', { name: 'Change' }).click();
  const dialog = page.getByRole('dialog', { name: 'Emptying nodes in prod-east' });
  await dialog.getByLabel('Mode').click();
  await page.getByRole('option', { name: 'Dry run' }).click();
  await dialog.getByLabel('Nodes in 24 hours').fill('0');
  await expect(dialog.getByRole('button', { name: 'Save' })).toBeDisabled();
  await dialog.getByLabel('Nodes in 24 hours').fill('1');
  expect(await problems(page)).toEqual([]);
  await dialog.getByRole('button', { name: 'Save' }).click();
  await expect(dialog).toBeHidden();
  await expect(page.getByText(/Saved by Sam Rivera/)).toBeVisible();
  expect(sent).toEqual([{ method: 'PUT', path: '/clusters/prod-east/draining', body: { mode: 'dryRun', maxNodesPerDay: 1, readyTimeoutSeconds: 600, removalTimeoutSeconds: 1800, allowSelfApproval: false } }]);
});

test('a node is planned on request, and a refusal says why', async ({ page }) => {
  const { sent } = await answer(page, undefined, { status: 409, code: 'drain_busy', detail: 'node-b3 is being emptied' });
  await open(page, PATH('staging'), { scenario: 'draining' });
  await page.getByLabel('Plan another node').fill(' node-c1 ');
  await page.getByRole('button', { name: 'Make a plan' }).click();
  await expect(page.getByRole('alert')).toContainText('There is no plan: node-b3 is being emptied.');
  expect(sent).toEqual([{ method: 'POST', path: '/clusters/staging/drains', body: { node: 'node-c1' } }]);
});

test('who may only look sees the plan and nothing to click', async ({ page }) => {
  await open(page, PATH('prod-east'), { scenario: 'draining-viewer' });
  await expect(page.getByText('You need the role approver for the whole cluster.')).toBeVisible();
  for (const name of ['Approve this plan', 'Keep the node', 'Withdraw', 'Change', 'Make a plan']) await expect(page.getByRole('button', { name })).toHaveCount(0);
  await expect(page.getByRole('button', { name: /^Fix / })).toHaveCount(0);
});

test('with the agent away, the page has the command that uncordons the node', async ({ page }) => {
  await open(page, PATH('prod-west'), { scenario: 'draining-trouble' });
  await expect(page.getByRole('alert').filter({ hasText: 'The agent doesn’t answer' })).toContainText('kubectl uncordon node-b3');
});

test('a blocker is fixed with a pull request, with the file that somebody names', async ({ page }) => {
  const sent: unknown[] = [];
  await page.route('**/api/v2/clusters/prod-east/blocker-fixes', (route) => {
    sent.push(route.request().postDataJSON());
    return sent.length === 1
      ? route.fulfill({ status: 409, contentType: 'application/problem+json', json: { type: 'about:blank', status: 409, code: 'not_in_git', title: 'Conflict', detail: 'The file has no PodDisruptionBudget shop/checkout-api' } })
      : route.fulfill({ status: 201, json: { number: 12, url: 'https://git.example.com/platform/deployments/pull/12', title: 'Let one pod of checkout-api move at a time', created: true } });
  });
  await open(page, '/node-blockers');
  await page.getByRole('button', { name: 'Fix in Git: PodDisruptionBudget shop/checkout-api' }).first().click();
  const dialog = page.getByRole('dialog');
  await dialog.getByRole('button', { name: 'Open a pull request' }).click();
  await expect(dialog.getByRole('alert')).toContainText('There is no pull request: The file has no PodDisruptionBudget');
  await dialog.getByLabel('File in the repository').fill('apps/checkout-api/budget.yaml');
  await dialog.getByRole('button', { name: 'Open a pull request' }).click();
  await expect(dialog.getByRole('link', { name: /#12 Let one pod/ })).toBeVisible();
  expect(await problems(page)).toEqual([]);
  const object = { group: 'policy', kind: 'PodDisruptionBudget', namespace: 'shop', name: 'checkout-api' };
  expect(sent).toEqual([{ code: 'pdbNeverAllows', object }, { code: 'pdbNeverAllows', object, path: 'apps/checkout-api/budget.yaml' }]);
});
