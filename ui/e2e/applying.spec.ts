import { expect, test, type Page } from '@playwright/test';
import { NOW } from '../playwright.config';
import type { Schemas } from '../src/mocks/types';
import { open, problems, SIZES } from './open';

/** The changes that agents apply without Git, as they are used. The mock server saves nothing, so these answers do. */

interface Sent {
  method: string;
  path: string;
  body: unknown;
}

const PERSON: Schemas['AuditActor'] = { kind: 'person', name: 'Sam Rivera' };

/** Answers what the page sends as the server would, and returns it. */
async function answer(page: Page, { refuse, replaced, undoErrors = [], agentPausesEnded }: { refuse?: boolean; replaced?: Schemas['Brake']; undoErrors?: string[]; agentPausesEnded?: string[] } = {}): Promise<Sent[]> {
  const sent: Sent[] = [];
  let made = 0;
  let brakes: Schemas['Brake'][] | undefined;
  let undo: Schemas['ChangeUndo'] | undefined;
  const refusal = { status: 409, contentType: 'application/problem+json', json: { type: 'about:blank', status: 409, code: 'pull_request_refused', title: 'Conflict', detail: 'The file of this workload is not known.' } };
  await page.route('**/api/v2/**', async (route) => {
    const request = route.request();
    const { pathname, searchParams } = new URL(request.url());
    const path = pathname.replace('/api/v2', '');
    const method = request.method();
    if (method !== 'GET') sent.push({ method, path: path + (searchParams.size > 0 ? `?${searchParams}` : ''), body: request.postDataJSON() });
    if (method !== 'GET' && refuse) return route.fulfill(refusal);
    const applying = async (): Promise<Schemas['Applying']> => {
      const now: Schemas['Applying'] = await (await route.fetch({ method: 'GET', url: request.url().replace(/\/brake.*/, '/applying'), postData: undefined })).json();
      return { ...now, brakes: [...(brakes ?? []), ...now.brakes] };
    };
    if (path === '/clusters/prod-east/brake') {
      const namespace = searchParams.get('namespace') ?? undefined;
      if (method === 'DELETE' && replaced && searchParams.get('id') !== replaced.id) {
        brakes = [replaced];
        return route.fulfill({ status: 409, contentType: 'application/problem+json', json: { type: 'about:blank', status: 409, code: 'brake_differs', title: 'Conflict', detail: 'another one is there now', brake: replaced } });
      }
      brakes = method === 'DELETE' ? [] : [{ id: `brk_new${++made}`, ...(namespace && { namespace }), ...(request.postDataJSON() as Schemas['BrakeInput']), by: PERSON, at: NOW }];
      return route.fulfill({ json: { ...(await applying()), ...(method === 'DELETE' && { agentPausesEnded }) } });
    }
    if (path === '/clusters/prod-east/applying') return route.fulfill({ json: await applying() });
    if (path.startsWith('/changes/chg_2')) {
      const change: Schemas['ChangeDetail'] = await (await route.fetch({ method: 'GET', url: request.url().replace(/chg_2.*/, 'chg_2'), postData: undefined })).json();
      if (path.endsWith('/undo')) undo = { requestedAt: NOW, requestedBy: PERSON, onlyMore: false, message: (request.postDataJSON() as Schemas['ChangeUndoInput']).message ?? '' };
      else if (undo && undoErrors.length > 0) undo = { ...undo, error: undoErrors.shift() };
      return route.fulfill({ json: undo ? { ...change, applied: { ...change.applied, undo } } : change });
    }
    return method === 'GET' ? route.fallback() : route.fulfill({ status: 500 });
  });
  return sent;
}

// The page asks again after an answer, and a test can end before that one is there.
test.afterEach(({ page }) => page.unrouteAll({ behavior: 'ignoreErrors' }));

test('one change is undone after a question, and the page says who asked for it', async ({ page }) => {
  const sent = await answer(page);
  await open(page, '/changes/chg_2', { scenario: 'applying' });
  await page.getByRole('button', { name: 'Undo' }).click();
  const dialog = page.getByRole('dialog', { name: 'Undo the change of shop/catalog?' });
  await dialog.getByLabel('Why').fill('Slow since the change');
  expect(await problems(page)).toEqual([]);
  expect(sent).toEqual([]);
  await dialog.getByRole('button', { name: 'Undo the change' }).click();
  await expect(dialog).toBeHidden();
  await expect(page.getByText(/Sam Rivera undoes it.*Slow since the change/)).toBeVisible();
  await expect(page.getByText("The agent wasn't told yet.")).toBeVisible();
  await expect(page.getByRole('button', { name: 'Undo' })).toHaveCount(0);
  expect(sent).toEqual([{ method: 'POST', path: '/changes/chg_2/undo', body: { message: 'Slow since the change' } }]);
});

test('an undo that the agent refuses at first says why, without a reload', async ({ page }) => {
  await answer(page, { undoErrors: ['the API server is busy'] });
  await open(page, '/changes/chg_2', { scenario: 'applying' });
  await page.getByRole('button', { name: 'Undo' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Undo the change' }).click();
  await expect(page.getByRole('status').filter({ hasText: "The agent didn't do it yet: The API server is busy. Sartor asks it again about every 30 seconds." })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Undo' })).toHaveCount(0);
  expect(await problems(page)).toEqual([]);
});

test('Cancel changes nothing', async ({ page }) => {
  const sent = await answer(page);
  await open(page, '/changes/without-git', { scenario: 'applying' });
  await page.getByRole('button', { name: 'Stop in all of prod-east' }).click();
  await page.getByRole('button', { name: 'Cancel' }).click();
  await expect(page.getByRole('dialog')).toHaveCount(0);
  await page.getByRole('button', { name: 'Undo the change of shop/cart' }).click();
  await page.keyboard.press('Escape');
  await expect(page.getByRole('dialog')).toHaveCount(0);
  expect(sent).toEqual([]);
});

for (const size of Object.keys(SIZES) as Array<keyof typeof SIZES>) {
  test(`a namespace is paused, and goes on again, ${size}`, async ({ page }) => {
    const sent = await answer(page);
    await open(page, '/changes/without-git', { scenario: 'applying', size });
    const shop = page.getByRole('region', { name: 'shop, prod-east' });
    await shop.getByRole('button', { name: 'Pause' }).click();
    await page.getByLabel('Why').fill('Load test');
    await page.getByRole('dialog').getByRole('button', { name: 'Pause' }).click();
    await expect(shop.getByText('Pauses soon')).toBeVisible();
    await expect(shop.getByText(/Paused by Sam Rivera .*Load test/)).toBeVisible();
    await shop.getByRole('button', { name: 'Go on' }).click();
    const dialog = page.getByRole('dialog', { name: 'End the pause in shop, prod-east?' });
    await expect(dialog).toContainText(/Paused by Sam Rivera on .*: Load test\./);
    await dialog.getByRole('button', { name: 'Go on' }).click();
    await expect(shop.getByText('On', { exact: true })).toBeVisible();
    expect(sent).toEqual([
      { method: 'PUT', path: '/clusters/prod-east/brake?namespace=shop', body: { level: 'pause', reason: 'Load test' } },
      { method: 'DELETE', path: '/clusters/prod-east/brake?namespace=shop&id=brk_new1', body: null },
    ]);
  });
}

test('"Go on" ends nothing when somebody made a stop of the pause meanwhile, and asks again', async ({ page }) => {
  const stop: Schemas['Brake'] = { id: 'brk_stop', namespace: 'platform', level: 'stop', reason: 'Data loss', by: { kind: 'person', name: 'Alex Chen' }, at: NOW };
  const sent = await answer(page, { replaced: stop });
  await open(page, '/changes/without-git', { scenario: 'applying' });
  await page.getByRole('button', { name: 'Go on in platform, prod-east' }).click();
  const dialog = page.getByRole('dialog', { name: 'End the stop in platform, prod-east?' });
  await expect(dialog).toContainText(/Stopped by Sam Rivera on .*: Sign-in is slow since yesterday\./);
  await dialog.getByRole('button', { name: 'Go on' }).click();
  await expect(dialog.getByRole('alert')).toContainText('Nothing has ended');
  await expect(dialog).toContainText(/Stopped by Alex Chen on .*: Data loss\./);
  await expect(dialog).not.toContainText('Sam Rivera');
  expect(await problems(page)).toEqual([]);
  await dialog.getByRole('button', { name: 'Go on' }).click();
  await expect(dialog).toBeHidden();
  expect(sent.map((s) => s.path)).toEqual(['brk_2', 'brk_stop'].map((id) => `/clusters/prod-east/brake?namespace=platform&id=${id}`));
});

test('a pause that the agent began is ended as that one', async ({ page }) => {
  const sent = await answer(page);
  await open(page, '/changes/without-git', { scenario: 'applying' });
  await page.getByRole('button', { name: 'Go on in payments, prod-east' }).click();
  const dialog = page.getByRole('dialog', { name: 'End the pause in payments, prod-east?' });
  await expect(dialog).toContainText('The agent paused by itself, because it had to undo several changes.');
  await dialog.getByRole('button', { name: 'Go on' }).click();
  await expect(dialog).toBeHidden();
  expect(sent).toEqual([{ method: 'DELETE', path: '/clusters/prod-east/brake?namespace=payments&id=agent', body: null }]);
});

test('the end of a stop says which pauses of the agent ended too', async ({ page }) => {
  await answer(page, { agentPausesEnded: ['platform'] });
  await open(page, '/changes/without-git', { scenario: 'applying' });
  await page.getByRole('button', { name: 'Go on in platform, prod-east' }).click();
  await expect(page.getByRole('status').filter({ hasText: 'paused platform' })).toHaveCount(0);
  await page.getByRole('dialog').getByRole('button', { name: 'Go on' }).click();
  await expect(page.getByRole('region', { name: 'platform, prod-east' }).getByRole('status')).toContainText('The agent had also paused platform by itself');
  expect(await problems(page)).toEqual([]);
});

test("the rest of what Sartor's own undo left is undone", async ({ page }) => {
  await open(page, '/changes/chg_4', { scenario: 'applying' });
  await expect(page.getByRole('region', { name: 'In the cluster' })).toContainText('New pods get: app: CPU request');
  await page.getByRole('button', { name: 'Undo' }).click();
  const dialog = page.getByRole('dialog', { name: 'Undo the rest of the change of payments/ledger?' });
  await expect(dialog).toContainText('that can happen again');
  expect(await problems(page)).toEqual([]);
});

test('a whole cluster is stopped, with a warning about new pods', async ({ page }) => {
  const sent = await answer(page);
  await open(page, '/changes/without-git', { scenario: 'applying' });
  await page.getByRole('button', { name: 'Stop in all of prod-east' }).click();
  await expect(page.getByRole('dialog')).toContainText('New pods then start with the old values.');
  await page.getByRole('dialog').getByRole('button', { name: 'Stop' }).click();
  await expect(page.getByText('All changes in this cluster are stopped.')).toBeVisible();
  await expect(page.getByRole('region', { name: 'shop, prod-east' }).getByText('Stops soon')).toBeVisible();
  expect(sent).toEqual([{ method: 'PUT', path: '/clusters/prod-east/brake', body: { level: 'stop' } }]);
});

test('says why there is no pull request with the values', async ({ page }) => {
  await answer(page, { refuse: true });
  await open(page, '/changes/chg_2', { scenario: 'applying' });
  await page.getByRole('button', { name: 'Open a pull request' }).click();
  await expect(page.getByRole('alert')).toContainText('There is no pull request: The file of this workload is not known.');
  await expect(page.getByRole('button', { name: 'Open a pull request' })).toBeEnabled();
});

test('what the agent would apply is approved without anything about files', async ({ page }) => {
  await open(page, '/changes/chg_7', { scenario: 'applying' });
  const panel = page.getByRole('region', { name: 'Approval' });
  await expect(panel).toContainText('The agent, without Git');
  await expect(panel).toContainText('Nothing is written to Git');
  await expect(panel).toContainText('CPU request');
  for (const words of ['Everything that changes in Git', 'Pull request', 'Branch', 'Update the UI']) await expect(panel).not.toContainText(words);
  await expect(page.getByRole('button', { name: 'Undo' })).toHaveCount(0);
  await page.route('**/api/v2/changes/chg_7/approve', (route) =>
    route.fulfill({ status: 409, contentType: 'application/problem+json', json: { type: 'about:blank', title: 'Conflict', status: 409, code: 'requester_unknown', detail: 'Nobody knows who asked for it' } }),
  );
  await panel.getByRole('button', { name: 'Approve these values' }).click();
  await expect(panel.getByRole('alert')).toContainText('Nothing was approved. Nobody knows who asked for it.');
  expect(await problems(page)).toEqual([]);
});

test('nobody can approve what somebody unknown asked the agent for', async ({ page }) => {
  await page.route('**/api/v2/changes/chg_7', async (route) => {
    const change: Schemas['ChangeDetail'] = await (await route.fetch()).json();
    return route.fulfill({ json: { ...change, approval: { ...change.approval, requesterUnknown: true, mayDecide: { approve: false, reject: true, code: 'requester_unknown', message: 'The policy production was saved with a key. Sign in and save it again' } } } });
  });
  await open(page, '/changes/chg_7', { scenario: 'applying' });
  const panel = page.getByRole('region', { name: 'Approval' });
  await expect(panel).toContainText('You can reject this, but nobody can approve it. The policy production was saved with a key. Sign in and save it again.');
  await expect(panel.getByRole('button', { name: 'Approve these values' })).toHaveCount(0);
  await expect(panel.getByRole('button', { name: 'Reject' })).toBeEnabled();
});

test('an annotation holds a change up, and the page says that pods keep the values', async ({ page }) => {
  await page.route('**/api/v2/changes/chg_2', async (route) => {
    const change: Schemas['ChangeDetail'] = await (await route.fetch()).json();
    return route.fulfill({ json: { ...change, applied: { ...change.applied, reason: 'OptedOut', message: 'The workload has the annotation sartor.sartorproj.io/write-back.' } } });
  });
  await open(page, '/changes/chg_2', { scenario: 'applying' });
  await expect(page.getByText('Held up')).toBeVisible();
  await expect(page.getByText(/Those that have the values keep them, and new pods still get them\. Undo the change/)).toBeVisible();
  await expect(page.getByRole('button', { name: 'Undo' })).toBeEnabled();
});

test('a policy says how changes are applied only where an agent can', async ({ page }) => {
  await open(page, '/new-policy');
  await expect(page.getByLabel('Changes', { exact: true })).toBeVisible();
  await expect(page.getByLabel('Apply changes with')).toHaveCount(0);
  await open(page, '/new-policy', { scenario: 'applying' });
  await page.getByLabel('Apply changes with').click();
  await expect(page.getByRole('option')).toHaveText(['Left to other policies', 'A pull request', 'The agent, without Git']);
});

test('a policy can let the agent apply changes without an approval, and only the agent', async ({ page }) => {
  await open(page, '/new-policy', { scenario: 'applying' });
  const automatic = page.getByLabel('Without an approval');
  await expect(automatic).toHaveCount(0);
  await page.getByLabel('Apply changes with').click();
  await page.getByRole('option', { name: 'The agent, without Git' }).click();
  await expect(automatic).toHaveText('Left to other policies');
  await automatic.click();
  await page.getByRole('option', { name: 'Yes, what Sartor recommends' }).click();
  await expect(page.getByRole('listbox')).toHaveCount(0);
  expect(await problems(page)).toEqual([]);
  await page.getByRole('textbox', { name: 'Name' }).fill('apply-by-itself');
  await page.getByLabel('Priority').fill('50');
  const sent = page.waitForRequest((r) => r.url().includes('/policies') && r.method() !== 'GET' && !!r.postData()?.includes('apply'));
  await page.getByRole('button', { name: 'Preview the changes' }).click();
  expect(JSON.stringify((await sent).postDataJSON())).toContain('"settings":{"applyWith":"agent","applyAutomatically":true}');

  await page.getByLabel('Apply changes with').click();
  await page.getByRole('option', { name: 'A pull request' }).click();
  await expect(automatic).toHaveCount(0);
});

test('the page of a cluster says whether it can change running pods', async ({ page }) => {
  for (const [cluster, text] of [
    ['prod-east', 'Supported, also for new pods'],
    ['staging', 'Supported'],
    ['prod-west', 'Not supported'],
  ]) {
    await open(page, `/clusters/${cluster}`, { scenario: 'applying' });
    await expect(page.getByText('Change running pods').locator('..')).toContainText(text);
    expect(await problems(page)).toEqual([]);
  }
});

test('an automatic change leads to its pull request', async ({ page }) => {
  await open(page, '/changes/chg_3', { scenario: 'applying' });
  expect(await problems(page)).toEqual([]);
  await expect(page.getByRole('region', { name: 'In the cluster' })).toContainText('Automatic');
  await expect(page.getByRole('button', { name: 'Open a pull request' })).toHaveCount(0);
  await page.getByRole('link', { name: 'Show the pull request' }).click();
  await expect(page).toHaveURL(/chg_automatic/);
});
