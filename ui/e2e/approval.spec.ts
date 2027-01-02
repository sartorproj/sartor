import { expect, test, type Page, type Route } from '@playwright/test';
import { open, problems } from './open';

const CHANGE = '**/api/v2/changes/chg_26';

type Json = Record<string, unknown> & { approval: Record<string, unknown> };

/** Refuses the approval, and has `now` instead of the change from then on. */
async function refuse(page: Page, code: string, now: (change: Json) => Json) {
  let refused = false;
  const sent: unknown[] = [];
  await page.route(`${CHANGE}/approve`, (route: Route) => {
    refused = true;
    sent.push(route.request().postDataJSON());
    return route.fulfill({ status: 409, contentType: 'application/problem+json', json: { type: 'about:blank', title: 'Conflict', status: 409, code, detail: 'Not any more' } });
  });
  await page.route(CHANGE, async (route) => {
    const response = await route.fetch();
    const change = (await response.json()) as Json;
    return route.fulfill({ response, json: refused ? now(change) : change });
  });
  return sent;
}

const panel = (page: Page) => page.getByRole('region', { name: 'Approval' });
const approve = (page: Page) => panel(page).getByRole('button', { name: 'Approve these values' });

test('the second of two approvers is told that theirs did not count', async ({ page }) => {
  await refuse(page, 'already_decided', ({ approval, ...change }) => ({
    ...change,
    approval: { ...approval, mayDecide: undefined, state: 'approved', decision: { by: { kind: 'person', id: 'usr_bob', name: 'Bob Example' }, at: '2026-12-30T13:59:00Z' } },
  }));
  await open(page, '/changes/chg_26', { scenario: 'person' });
  await approve(page).click();
  await expect(panel(page).getByRole('alert')).toHaveText("Your approval didn't count: Bob Example approved the change before you.");
  await expect(approve(page)).toHaveCount(0);
  expect(await problems(page)).toEqual([]);
});

test('says what is different when the change is another one by now', async ({ page }) => {
  await refuse(page, 'change_differs', ({ approval, ...change }) => {
    const requests: Record<string, string> = { cpu: '333m', memory: '512Mi' };
    const fileChanges = (approval.fileChanges as { field: string; to: string }[]).map((e) => ({ ...e, to: (e.field.includes('resources.requests.') && requests[e.field.split('.').pop()!]) || e.to }));
    return { ...change, written: [{ name: 'app', requests }], approval: { ...approval, digest: 'digest-new', fileChanges } };
  });
  await open(page, '/changes/chg_26', { scenario: 'person' });
  await approve(page).click();
  const note = panel(page).getByRole('alert').filter({ hasText: 'This is different now' });
  await expect(note).toContainText('CPU request of app');
  await expect(note).toContainText('333m');
  await expect(approve(page)).toBeDisabled();
  expect(await problems(page)).toEqual([]);
  await expect(panel(page)).toHaveScreenshot('approval-differs.png');
  await note.getByRole('button', { name: 'Show it as it is now' }).click();
  await expect(panel(page).getByRole('alert')).toHaveCount(0);
  await expect(approve(page)).toBeEnabled();
});

test('an open page notices within seconds that an approved change waits again', async ({ page }) => {
  let state = 'approved';
  await page.route(CHANGE, async (route) => {
    const response = await route.fetch();
    const { approval, ...change } = (await response.json()) as Json;
    const decided = { state, mayDecide: undefined, decision: { by: { kind: 'person', id: 'usr_bob', name: 'Bob Example' }, at: '2026-12-30T13:59:00Z' } };
    return route.fulfill({ response, json: { ...change, approval: state === 'approved' ? { ...approval, ...decided } : { ...approval, digest: 'digest-new' } } });
  });
  await open(page, '/changes/chg_26', { scenario: 'person' });
  await expect(panel(page)).toContainText('Bob Example');
  await expect(approve(page)).toHaveCount(0);
  state = 'pending';
  await expect(panel(page)).toContainText('This was approved, but something changed before Sartor could write it.', { timeout: 10_000 });
  await expect(approve(page)).toBeEnabled();
  expect(await problems(page)).toEqual([]);
});

const DECIDED = { mayDecide: undefined, decision: { by: { kind: 'person', id: 'usr_bob', name: 'Bob Example' }, at: '2026-12-30T13:59:00Z' } };
const OPEN_REQUEST = { id: 'chg_open', phase: 'opened', state: 'open', number: 77, waitingFor: undefined };

test('a change that was approved and written to an open pull request is not called another one', async ({ page }) => {
  await refuse(page, 'already_decided', ({ approval, ...change }) => ({ ...change, ...OPEN_REQUEST, approval: { ...approval, ...DECIDED, state: 'used' } }));
  await open(page, '/changes/chg_26', { scenario: 'person' });
  await approve(page).click();
  await expect(panel(page).getByRole('alert')).toHaveText("Your approval didn't count: Bob Example approved the change before you.");
  await expect(page.getByRole('heading', { level: 1 })).toContainText('77');
  await expect(approve(page)).toHaveCount(0);
  expect(await problems(page)).toEqual([]);
});

test('later values in the same open pull request are approved under its own id', async ({ page }) => {
  let written = false;
  await page.route(CHANGE, async (route) => {
    const response = await route.fetch();
    const { approval, ...change } = (await response.json()) as Json;
    return route.fulfill({ response, json: written ? { ...change, ...OPEN_REQUEST, approval: { ...approval, digest: 'digest-new' } } : { ...change, approval: { ...approval, ...DECIDED, state: 'approved' } } });
  });
  const sent: unknown[] = [];
  await page.route('**/api/v2/changes/chg_open/approve', (route) => {
    sent.push(route.request().postDataJSON());
    return answer(route, 409, 'approval_ended', 'Not any more');
  });
  await open(page, '/changes/chg_26', { scenario: 'person' });
  await expect(panel(page)).toContainText('Bob Example');
  written = true;
  await expect(approve(page)).toBeEnabled({ timeout: 10_000 });
  await expect(panel(page)).not.toContainText('Nothing was written');
  await approve(page).click();
  await expect.poll(() => sent).toEqual([{ digest: 'digest-new' }]);
  expect(await problems(page)).toEqual([]);
});

test('lists every value that changes in Git, and marks what else changes', async ({ page }) => {
  await open(page, '/changes/chg_26', { scenario: 'person' });
  const list = panel(page).getByRole('region', { name: 'Everything that changes in Git' });
  await expect(list.getByRole('listitem')).toHaveCount(8);
  await expect(list.getByRole('listitem').filter({ hasText: 'Also changes' })).toHaveCount(2);
  await expect(list).toContainText("2 values also change, but aren't among the calculated ones above.");
  await expect(list.getByRole('listitem').filter({ hasText: 'For Deployment report-worker in reports' })).toHaveCount(1);
  await expect(list).toContainText('This also changes something other than this workload: Deployment report-worker in reports.');
  expect(await problems(page)).toEqual([]);
});

test('somebody who can\'t see everything that changes can only reject it', async ({ page }) => {
  await open(page, '/changes/chg_26', { scenario: 'partial' });
  await expect(panel(page)).toContainText('Something else changes too, in a namespace that you can\u2019t see.');
  await expect(panel(page)).not.toContainText('report-worker');
  await expect(panel(page)).toContainText('You can reject this, but not approve it');
  await expect(approve(page)).toHaveCount(0);
  await expect(panel(page).getByRole('button', { name: 'Reject' })).toBeEnabled();
  expect(await problems(page)).toEqual([]);
  await expect(panel(page)).toHaveScreenshot('approval-partial.png');
});

test('says so when only the person who asked is another one', async ({ page }) => {
  const sent = await refuse(page, 'change_differs', ({ approval, ...change }) => ({ ...change, approval: { ...approval, requesterUnknown: false } }));
  await open(page, '/changes/chg_26', { scenario: 'person' });
  await approve(page).click();
  const note = panel(page).getByRole('alert').filter({ hasText: 'This is different now' });
  await expect(note.getByRole('listitem')).toHaveCount(2);
  await note.getByRole('button', { name: 'Show it as it is now' }).click();
  await expect(panel(page).getByRole('alert')).toHaveCount(0);
  await expect(approve(page)).toBeEnabled();
  expect(sent).toHaveLength(1);
});

const answer = (route: Route, status: number, code: string, detail: string) => route.fulfill({ status, contentType: 'application/problem+json', json: { type: 'about:blank', title: 'Problem', status, code, detail } });

test('a change that is gone is not shown again after one click', async ({ page }) => {
  await open(page, '/changes/chg_26', { scenario: 'person' });
  await page.route(`${CHANGE}/approve`, (route) => answer(route, 404, 'not_found', 'There is no such change'));
  let gone = 0;
  await page.route(CHANGE, async (route) => {
    // The second answer is late, so what is shown until then can be seen.
    if (gone++ > 0) await new Promise((done) => setTimeout(done, 1_000));
    return answer(route, 404, 'not_found', 'There is no such change');
  });
  await approve(page).click();
  await page.getByRole('button', { name: 'Show it as it is now' }).click();
  await expect(approve(page)).toHaveCount(0, { timeout: 500 });
  await expect(page.getByText('There is no such change')).toBeVisible();
});

test('nobody can approve a kept change that could not be checked', async ({ page }) => {
  await open(page, '/changes/chg_26', { scenario: 'person' });
  await expect(approve(page)).toBeEnabled();
  let down = true;
  await page.route(CHANGE, (route) => (down ? answer(route, 500, 'internal', 'The server has a problem') : route.fallback()));
  await page.getByRole('navigation', { name: 'Sidebar' }).getByRole('link', { name: 'Home' }).click();
  await expect(panel(page)).toHaveCount(0);
  await page.goBack();
  await expect(panel(page)).toContainText('could not check whether the change is still the same', { timeout: 15_000 });
  await expect(approve(page)).toBeDisabled();
  expect(await problems(page)).toEqual([]);
  down = false;
  await panel(page).getByRole('button', { name: 'Check again' }).click();
  await expect(approve(page)).toBeEnabled();
});

test('the token of a new cluster is only asked about while it can be used', async ({ page }) => {
  let joined = false;
  const agent = { state: 'connected', version: '0.4.0', problems: [], connectedAt: '2026-12-30T14:00:00Z', lastContactAt: '2026-12-30T14:00:00Z' };
  await page.route('**/api/v2/clusters', async (route) => {
    if (route.request().method() === 'POST') return route.fulfill({ status: 201, json: { cluster: 'new-one', token: 'secret', tokenExpiresAt: '2027-12-30T14:00:00Z', servers: ['https://sartor.example.com'], commands: [{ description: 'Run this', command: 'kubectl apply' }] } });
    const response = await route.fetch();
    const list = (await response.json()) as { items: Record<string, unknown>[] };
    return route.fulfill({ response, json: joined ? { ...list, items: [...list.items, { ...list.items[0], name: 'new-one', agent }] } : list });
  });
  const asks = () => page.evaluate(() => !window.dispatchEvent(new Event('beforeunload', { cancelable: true })));
  await open(page, '/new-cluster');
  await page.getByLabel('Name', { exact: true }).fill('new-one');
  await page.getByRole('button', { name: 'Add cluster' }).click();
  await expect(page.getByText('the token is shown only once')).toBeVisible();
  expect(await asks()).toBe(true);
  joined = true;
  await expect(page.getByText('The token is worth nothing now')).toBeVisible({ timeout: 10_000 });
  expect(await asks()).toBe(false);
});

test('two people who look the same can be told apart in an access rule', async ({ page }) => {
  await page.route('**/api/v2/users?*', async (route) => {
    const response = await route.fetch();
    const { items } = (await response.json()) as { items: Record<string, unknown>[] };
    const sam = (id: string, provider: string) => ({ ...items[0], id, provider, name: 'Sam Lee', email: 'sam@example.com' });
    return route.fulfill({ response, json: { items: [sam('usr_1', 'main'), sam('usr_2', 'partners'), sam('usr_3', 'partners')] } });
  });
  await open(page, '/new-access-rule', { scenario: 'person' });
  await page.getByRole('combobox', { name: 'Who', exact: true }).click();
  await page.getByRole('option', { name: 'A person' }).click();
  await page.getByRole('combobox', { name: 'Person', exact: true }).click();
  await expect(page.getByRole('option', { name: /Sam Lee/ })).toHaveCount(3);
  const labels = await page.getByRole('option').allTextContents();
  const people = labels.filter((l) => l.includes('Sam Lee'));
  expect(new Set(people).size).toBe(3);
  expect(people.slice(1).map((l) => l.split(', ').pop())).toEqual(['usr_2', 'usr_3']);
});
