import { expect, test, type Page, type Request } from '@playwright/test';
import { open, problems } from './open';

/** Answers one endpoint in another way than the mock server. */
const reply = (page: Page, path: string, method: string, status: number, body?: object) =>
  page.route(`**/api/v2${path}`, (route) =>
    route.request().method() === method ? route.fulfill({ status, contentType: status < 400 ? 'application/json' : 'application/problem+json', body: JSON.stringify(body ?? {}) }) : route.fallback(),
  );

const requests = (page: Page, part: string) => {
  const seen: Request[] = [];
  page.on('request', (r) => r.url().includes(part) && seen.push(r));
  return seen;
};

const panel = (page: Page, title: string) => page.locator('section', { has: page.getByRole('heading', { name: title, exact: true }) });

test('thousands of alerts are read page by page, and filters are in the address', async ({ page }) => {
  await open(page, '/alerts', { scenario: 'many' });
  const before = page.getByRole('table', { name: 'Before' });
  await expect(before.getByRole('row')).toHaveCount(51);
  await page.getByRole('button', { name: 'Show more' }).last().click();
  await expect(before.getByRole('row')).toHaveCount(101);
  await expect(page.getByRole('status').filter({ hasText: '100 of' })).toBeVisible();
  expect(await problems(page)).toEqual([]);

  await page.getByRole('combobox', { name: 'State' }).focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('option', { name: 'All states' })).toBeFocused();
  await page.keyboard.press('ArrowDown');
  await expect(page.getByRole('option', { name: 'Firing' })).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(page).toHaveURL('/alerts?state=firing');
  await expect(before).toHaveCount(0);
  await page.goBack();
  await expect(before).toBeVisible();
});

test('texts of other services stay text, and only https becomes a link', async ({ page }) => {
  await open(page, '/alerts/alr_5');
  await expect(page.getByRole('heading', { level: 1 })).toContainText('<img src=x onerror=');
  await expect(page.locator('main img')).toHaveCount(0);
  await expect(page.locator('a[href^="javascript:"]')).toHaveCount(0);
  await expect(page).not.toHaveTitle('1');
  const external = page.locator('main a[target="_blank"]');
  expect(await external.count()).toBeGreaterThan(0);
  for (const link of await external.all()) {
    await expect(link).toHaveAttribute('href', /^https:/);
    await expect(link).toHaveAttribute('rel', /noopener/);
  }
});

test('logs are read only on request, and are gone after leaving the page', async ({ page }) => {
  const logs = requests(page, '/logs');
  await open(page, '/alerts/alr_0#logs');
  await expect(page.getByRole('button', { name: 'Show the logs' })).toBeInViewport();
  expect(logs).toHaveLength(0);
  await page.getByRole('button', { name: 'Show the logs' }).click();
  await expect(page.locator('main pre').first()).toContainText('<img src=x onerror=');
  await expect(page.locator('main img')).toHaveCount(0);
  expect(await problems(page)).toEqual([]);
  expect(await page.evaluate(() => JSON.stringify({ ...localStorage, ...sessionStorage }))).not.toContain('order stored');
  await page.getByRole('link', { name: 'Alerts' }).first().click();
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Alerts');
  await page.goBack();
  await expect(page.getByRole('button', { name: 'Show the logs' })).toBeVisible();
  expect(logs).toHaveLength(1);
});

test('lines from before the alert are not taken for those from its start', async ({ page }) => {
  const message = 'Too much in the log to read up to the start of the alert, so all lines are from before it: cart-1/app. Wrote nothing in this time: cart-1/proxy';
  const log = { pod: 'cart-1', previous: false, source: 'agent', truncated: true, redacted: 0, readAt: '2026-12-31T12:00:00Z' };
  await reply(page, '/alerts/alr_0/logs', 'GET', 200, { status: 'partial', message, items: [{ ...log, container: 'app', beforeStart: true, lines: [{ text: 'order stored' }] }, { ...log, container: 'proxy', lines: [] }, { ...log, container: 'busy', beforeStart: true, lines: [] }] });
  await open(page, '/alerts/alr_0#logs');
  await page.getByRole('button', { name: 'Show the logs' }).click();
  const logs = panel(page, 'Logs');
  await expect(logs.getByRole('status')).toContainText(message);
  await expect(logs.getByRole('region', { name: 'app in cart-1' })).toContainText('All of these lines are from before the alert.');
  await expect(logs.getByRole('region', { name: 'app in cart-1' })).toContainText('There were more lines after these.');
  await expect(logs.getByRole('region', { name: 'busy in cart-1' })).toContainText('There was too much in this log to read up to the alert.');
  await expect(logs.getByRole('region', { name: 'proxy in cart-1' })).not.toContainText('before the alert');
  expect(await problems(page)).toEqual([]);
});

test('a viewer sees the fix and no way to send it, and no logs', async ({ page }) => {
  await open(page, '/alerts/alr_0', { scenario: 'viewer' });
  await expect(panel(page, 'Proposed fix')).toContainText('needs the role operator');
  await expect(page.getByRole('button', { name: 'Open pull request' })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Show the logs' })).toHaveCount(0);
});

test('a fix is sent after a question, with the keyboard alone', async ({ page }) => {
  await open(page, '/alerts/alr_0');
  const sent = page.waitForRequest((r) => r.method() === 'POST' && r.url().endsWith('/alerts/alr_0/fix'));
  const button = page.getByRole('button', { name: 'Open pull request' });
  await button.focus();
  await page.keyboard.press('Enter');
  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('Nothing changes in the cluster until somebody merges it');
  expect(await problems(page)).toEqual([]);
  await page.keyboard.press('Escape');
  await expect(button).toBeFocused();
  await page.keyboard.press('Enter');
  await dialog.getByRole('button', { name: 'Open pull request' }).focus();
  await page.keyboard.press('Enter');
  expect((await sent).postDataJSON()).toEqual({ version: 'v1' });
  await expect(page.getByRole('link', { name: 'See what becomes of it' })).toHaveAttribute('href', /^\/changes\//);
  await expect(page.getByRole('group', { name: 'Fix of the alert' })).toBeFocused();
  await page.keyboard.press('Tab');
  await expect(page.getByRole('link', { name: 'See what becomes of it' })).toBeFocused();
});

test('a fix that waits for an approval is not called a pull request', async ({ page }) => {
  await open(page, '/alerts/alr_9');
  const fix = panel(page, 'Proposed fix');
  await expect(fix).toContainText('waits until somebody approves it');
  await expect(fix).not.toContainText('There is a pull request');
  await expect(fix.getByRole('link', { name: 'Open the change' })).toHaveAttribute('href', /^\/changes\//);
  await expect(fix.getByRole('button')).toHaveCount(0);
  expect(await problems(page)).toEqual([]);
});

test('a fix can be asked for again after the first request ended', async ({ page }) => {
  await open(page, '/alerts/alr_8');
  await expect(panel(page, 'Proposed fix')).toContainText('An earlier request for a fix ended: The policies of the workload changed.');
  await expect(page.getByRole('button', { name: 'Open pull request' })).toBeEnabled();
});

test('an alert without a fix says why, and what became of a merged one', async ({ page }) => {
  await open(page, '/alerts/alr_6');
  const fix = panel(page, 'Proposed fix');
  await expect(fix).toContainText("Sartor can't tell what would help");
  await expect(fix.getByRole('link', { name: 'See the usual recommendation' })).toHaveAttribute('href', /\/workloads\/StatefulSet\/ledger$/);
  expect(await problems(page)).toEqual([]);
  await open(page, '/alerts/alr_7');
  await expect(fix).toContainText('The fix helped');
});

test('only the values that were shown are sent', async ({ page }) => {
  await open(page, '/alerts/alr_0');
  await page.getByRole('button', { name: 'Open pull request' }).click();
  const dialog = page.getByRole('dialog');
  const before = await dialog.innerText();
  const alert = await page.evaluate(async () => (await fetch('/api/v2/alerts/alr_0')).json());
  const [value] = alert.proposedFix.after;
  await reply(page, '/alerts/alr_0', 'GET', 200, { ...alert, proposedFix: { ...alert.proposedFix, version: 'v2', message: 'Another fix by now', after: [{ ...value, limits: { ...value.limits, memory: '9Gi' } }] } });
  await page.clock.runFor(70_000);
  await expect(page.locator('main')).toContainText('Another fix by now');
  expect(await dialog.innerText()).toBe(before);
  const sent = page.waitForRequest((r) => r.method() === 'POST' && r.url().endsWith('/alerts/alr_0/fix'));
  await dialog.getByRole('button', { name: 'Open pull request' }).click();
  expect((await sent).postDataJSON()).toEqual({ version: 'v1' });
});

test('a fix that changed meanwhile is not sent', async ({ page }) => {
  await open(page, '/alerts/alr_0');
  await reply(page, '/alerts/alr_0/fix', 'POST', 409, { title: 'Conflict', status: 409, code: 'fix_changed' });
  await page.getByRole('button', { name: 'Open pull request' }).click();
  const alert = await page.evaluate(async () => (await fetch('/api/v2/alerts/alr_0')).json());
  await reply(page, '/alerts/alr_0', 'GET', 200, { ...alert, proposedFix: { state: 'pending', message: 'Sartor is still looking into it' } });
  await page.getByRole('dialog').getByRole('button', { name: 'Open pull request' }).click();
  await expect(panel(page, 'Proposed fix')).toContainText('Sartor is still looking into it');
  await expect(page.getByRole('alert')).toContainText('The fix is another one by now');
  await expect(page.locator('main')).not.toContainText(/nothing was sent/i);
  await expect(page.getByRole('dialog')).toHaveCount(0);
});

for (const { name, answer, text } of [
  { name: 'takes long', answer: { status: 503, code: 'timeout' }, text: 'Sartor is still sending the fix to Git' },
  { name: 'fails in the server', answer: { status: 500, code: 'internal' }, text: "It isn't known whether the fix was sent" },
  { name: 'gets a timeout of something in between', answer: { status: 504, code: 'timeout' }, text: "It isn't known whether the fix was sent" },
  { name: 'loses its connection', answer: undefined, text: "It isn't known whether the fix was sent" },
]) {
  test(`a request for a fix that ${name} is not called unsent`, async ({ page }) => {
    await open(page, '/alerts/alr_0');
    if (answer) await reply(page, '/alerts/alr_0/fix', 'POST', answer.status, { title: 'Failed', ...answer });
    else await page.route('**/api/v2/alerts/alr_0/fix', (route) => route.abort());
    await page.getByRole('button', { name: 'Open pull request' }).click();
    await page.getByRole('dialog').getByRole('button', { name: 'Open pull request' }).press('Enter');
    await expect(panel(page, 'Proposed fix')).toContainText(text);
    await expect(page.getByRole('dialog')).toHaveCount(0);
    await expect(page.getByRole('group', { name: 'Fix of the alert' })).toBeFocused();
    await expect(page.locator('main')).not.toContainText(/nothing was sent/i);
    await expect(panel(page, 'Proposed fix').getByRole('link', { name: 'See the changes' })).toBeVisible();
    expect(await problems(page)).toEqual([]);
  });
}

test('a refused fix was certainly not sent, and the question stays', async ({ page }) => {
  await open(page, '/alerts/alr_0');
  await reply(page, '/alerts/alr_0/fix', 'POST', 403, { title: 'Forbidden', detail: 'This needs the role operator', status: 403, code: 'forbidden' });
  await page.getByRole('button', { name: 'Open pull request' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Open pull request' }).click();
  await expect(page.getByRole('dialog').getByRole('alert')).toContainText('Nothing was sent: This needs the role operator');
});

test('a server without sign-in and keys gives nobody logs or a fix', async ({ page }) => {
  await open(page, '/');
  const info = await page.evaluate(async () => (await fetch('/api/v2/server-info')).json());
  await reply(page, '/server-info', 'GET', 200, { ...info, caller: { role: 'admin', authenticated: false } });
  await page.goto('/alerts/alr_0');
  await expect(panel(page, 'Logs')).toContainText('Reading logs needs sign-in or an API key');
  await expect(panel(page, 'Logs')).not.toContainText('everyone who can open this UI');
  await expect(panel(page, 'Proposed fix')).toContainText('this server has neither');
  for (const name of ['Show the logs', 'Open pull request']) await expect(page.getByRole('button', { name })).toHaveCount(0);
});

test('that everybody can read the logs is said only where the UI has the key', async ({ page }) => {
  const warning = 'everyone who can open this UI can read these';
  await open(page, '/alerts/alr_0');
  await expect(panel(page, 'Logs')).toContainText(warning);
  await open(page, '/alerts/alr_0', { scenario: 'person' });
  await expect(page.getByRole('button', { name: 'Show the logs' })).toBeVisible();
  await expect(panel(page, 'Logs')).not.toContainText(warning);
});

test('lines of another workload are never shown under the name of the one before', async ({ page }) => {
  await open(page, '/alerts/alr_0');
  const alert = await page.evaluate(async () => (await fetch('/api/v2/alerts/alr_0')).json());
  await reply(page, '/alerts/alr_0', 'GET', 200, { ...alert, title: 'About the other one', workload: { ...alert.workload, name: 'other' } });
  await page.getByRole('button', { name: 'Show the logs' }).click();
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('About the other one');
  await expect(page.getByRole('button', { name: 'Show the logs' })).toBeEnabled();
  await expect(page.locator('pre')).toHaveCount(0);
});

test('the keyboard stays where the logs appeared', async ({ page }) => {
  await open(page, '/alerts/alr_0');
  await page.getByRole('button', { name: 'Show the logs' }).press('Enter');
  const logs = page.getByRole('group', { name: 'Logs of the alert' });
  await expect(logs).toBeFocused();
  await expect(logs.getByRole('status').filter({ hasText: 'Logs loaded' })).toHaveCount(1);
  await page.keyboard.press('Tab');
  await expect(logs.locator('pre').first()).toBeFocused();
});

test('an alert that fired again has the times of its last start, and none when that is not known', async ({ page }) => {
  await open(page, '/alerts/alr_0');
  const [alert, evidence] = await page.evaluate(async () => Promise.all(['', '/evidence'].map(async (path) => (await fetch(`/api/v2/alerts/alr_0${path}`)).json())));
  const empty = { ...evidence, generation: 2, cause: { confidence: 'unknown', summary: 'Nothing found', reasons: [], missing: [] }, changes: { status: 'ready', items: [] }, sartorChanges: { status: 'ready', items: [] }, promotions: { status: 'off', items: [] } };
  await reply(page, '/alerts/alr_0', 'GET', 200, { ...alert, generation: 2 });
  await reply(page, '/alerts/alr_0/evidence', 'GET', 200, empty);
  await page.reload();
  await expect(panel(page, 'Changed before the alert')).toContainText('Nothing was changed in the 2 hours before');
  await reply(page, '/alerts/alr_0/evidence', 'GET', 200, { ...empty, startsAt: undefined });
  await page.reload();
  await expect(panel(page, 'Changed around the alert')).toContainText("Sartor doesn't say which hours it looked at");
  await reply(page, '/alerts/alr_0', 'GET', 200, { ...alert, generation: 2, state: 'resolved', endedAt: alert.lastSeenAt });
  await page.reload();
  await expect(panel(page, 'Changed around the alert')).toContainText('Sartor looked at the hours around its end');
  await expect(page.locator('main')).not.toContainText('Nothing was changed');
  expect(await problems(page)).toEqual([]);
});

test('no message means something else long after the alert', async ({ page }) => {
  await open(page, '/alerts/alr_7');
  const alert = await page.evaluate(async () => (await fetch('/api/v2/alerts/alr_7')).json());
  const before = (days: number) => new Date(Date.parse(alert.endedAt) - days * 86_400_000).toISOString();
  await reply(page, '/alerts/alr_7', 'GET', 200, { ...alert, messages: [] });
  await page.reload();
  await expect(panel(page, 'Messages')).toContainText('No message yet');
  await reply(page, '/alerts/alr_7', 'GET', 200, { ...alert, messages: [], openedAt: before(32), endedAt: before(31) });
  await page.reload();
  await expect(panel(page, 'Messages')).toContainText('No messages are kept any more');
  await reply(page, '/alerts/alr_7', 'GET', 200, { ...alert, messages: [], openedAt: before(40) });
  await page.reload();
  await expect(panel(page, 'Messages')).toContainText('No messages are kept any more');
  await reply(page, '/alerts/alr_7', 'GET', 200, { ...alert, state: 'firing', messages: [], openedAt: before(40), endedAt: undefined });
  await page.reload();
  await expect(panel(page, 'Messages')).toContainText('No message yet');
});

test('what the server did not confirm lately is called out of date', async ({ page }) => {
  await open(page, '/alerts/alr_0');
  await reply(page, '/alerts/alr_0/evidence', 'GET', 500);
  await page.clock.runFor(400_000);
  await expect(page.getByText('What happened may be out of date')).toBeVisible();
  await open(page, '/integrations/slack');
  await reply(page, '/integrations/slack', 'GET', 500);
  await page.clock.runFor(400_000);
  await expect(page.getByText('This state may be out of date')).toBeVisible();
});

test('an integration that works says what is missing', async ({ page }) => {
  await open(page, '/integrations/incidentio');
  await expect(page.getByRole('heading', { name: 'incident.io', exact: true })).toBeVisible();
  await expect(page.locator('main')).not.toContainText('not for everything');
  const integration = await page.evaluate(async () => (await fetch('/api/v2/integrations/incidentio')).json());
  await reply(page, '/integrations/incidentio', 'GET', 200, { ...integration, message: "Some incidents can be missing or out of date: one incident can't be read (2027-01-02 10:00 UTC)" });
  await page.reload();
  await expect(page.getByText('incident.io works, but not for everything')).toBeVisible();
  await expect(page.locator('main')).toContainText("one incident can't be read");
});

test('without a service that sends alerts nothing is called quiet', async ({ page }) => {
  await open(page, '/alerts');
  const integrations = await page.evaluate(async () => (await fetch('/api/v2/integrations')).json());
  await page.route(/\/api\/v2\/alerts(\?|$)/, (route) => route.fulfill({ json: { items: [], total: 0 } }));
  await page.reload();
  await expect(page.locator('main')).toContainText('None is firing.');
  await page.route(/\/api\/v2\/integrations(\?|$)/, (route) => route.fulfill({ json: { ...integrations, items: integrations.items.map((i: object) => ({ ...i, state: 'notConfigured' })) } }));
  await page.reload();
  await expect(page.getByRole('link', { name: /integrations|connect/i }).first()).toBeVisible();
  await expect(page.locator('main')).not.toContainText('None is firing.');
});

test('an alert that is about another workload by now leaves nothing of the one before', async ({ page }) => {
  await open(page, '/alerts/alr_0');
  const [alert, evidence] = await page.evaluate(async () => Promise.all(['', '/evidence'].map(async (path) => (await fetch(`/api/v2/alerts/alr_0${path}`)).json())));
  await page.getByRole('button', { name: 'Show the logs' }).click();
  await expect(panel(page, 'Logs').locator('pre').first()).toBeVisible();
  await reply(page, '/alerts/alr_0/fix', 'POST', 202, { id: 'chg_1', phase: 'proposed' });
  await page.getByRole('button', { name: 'Open pull request' }).click();
  await page.getByRole('dialog').getByRole('button', { name: 'Open pull request' }).click();
  await expect(page.getByRole('link', { name: 'See what becomes of it' })).toBeVisible();

  await reply(page, '/alerts/alr_0', 'GET', 200, { ...alert, workload: { ...alert.workload, name: 'other' } });
  await reply(page, '/alerts/alr_0/evidence', 'GET', 200, { ...evidence, cause: { confidence: 'unknown', summary: 'Nothing is known about the other one', reasons: [], missing: [] } });
  await page.clock.runFor(35_000);
  await expect(page.locator('main')).toContainText('Nothing is known about the other one');
  await expect(panel(page, 'Logs').locator('pre')).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Show the logs' })).toBeEnabled();
  await expect(page.getByRole('link', { name: 'See what becomes of it' })).toHaveCount(0);
  await expect(page.getByRole('button', { name: 'Open pull request' })).toBeEnabled();

  await page.getByRole('button', { name: 'Show the logs' }).click();
  await expect(panel(page, 'Logs').locator('pre').first()).toBeVisible();
  await reply(page, '/alerts/alr_0', 'GET', 404, { title: 'Not Found', status: 404, code: 'not_found' });
  await page.clock.runFor(35_000);
  await expect(page.getByText("This alert isn't there")).toBeVisible();
  await expect(page.locator('main')).not.toContainText(alert.title);
  await expect(page.locator('pre')).toHaveCount(0);
});

test('missing evidence is said, and never looks like nothing happened', async ({ page }) => {
  await open(page, '/alerts/alr_1');
  await expect(panel(page, 'Changed before the alert')).toContainText('The agent was not running.');
  await expect(panel(page, 'What happened')).toContainText('Sartor lacks a permission to read it');
  await open(page, '/alerts/alr_6');
  await expect(page.locator('main')).toContainText('Changes in the cluster: the agent of this cluster needs an update');
  await expect(page.locator('main')).not.toContainText('Nothing changed');
});

test('a cause comes with what speaks for it and what could not be looked at', async ({ page }) => {
  await open(page, '/alerts/alr_0');
  await expect(panel(page, 'Likely cause')).toContainText('never certain');
  await expect(panel(page, 'What happened')).toContainText('Limit at the last analysis:');
  await expect(panel(page, 'Likely cause')).toContainText('Containers fail again and again');
  await expect(panel(page, 'Changed before the alert').getByRole('listitem').filter({ hasText: 'Likely cause' })).toHaveCount(1);
  await open(page, '/alerts/alr_1');
  await expect(panel(page, 'Possible cause')).toContainText('Prometheus answered with status 403');
  await open(page, '/alerts/alr_6');
  await expect(panel(page, 'Cause not known')).toContainText('there can be another cause');
});

test('a server that can not collect evidence yet leaves its panels out', async ({ page }) => {
  await page.route('**/api/v2/alerts/alr_0/evidence', (route) => route.fulfill({ status: 501, contentType: 'application/problem+json', body: JSON.stringify({ status: 501, code: 'not_implemented' }) }));
  await open(page, '/alerts/alr_0');
  await expect(panel(page, 'From Alertmanager')).toBeVisible();
  await expect(page.getByRole('heading', { name: 'What happened' })).toHaveCount(0);
  await expect(page.getByRole('heading', { name: 'What Sartor added to this alert' })).toHaveCount(0);
});

test('a connection is tested, and the page says what came of it', async ({ page }) => {
  await open(page, '/integrations/slack');
  await expect(page.locator('main input')).toHaveCount(0);
  await page.getByRole('button', { name: 'Test the connection' }).click();
  await expect(page.getByRole('status').filter({ hasText: 'The test worked. Nobody got a message.' })).toBeVisible();
  await expect(page.locator('main')).toContainText('Checked less than a minute ago');
  await open(page, '/integrations/slack', { scenario: 'viewer' });
  await expect(page.getByRole('button', { name: 'Test the connection' })).toHaveCount(0);
});

test('a route is written with the keyboard, and what is wrong is next to its field', async ({ page }) => {
  await open(page, '/new-alert-route');
  await page.getByRole('button', { name: 'Create route' }).click();
  await expect(page.getByText('Choose where each message goes, or remove the row')).toBeVisible();
  expect(await problems(page)).toEqual([]);
  await page.getByRole('textbox', { name: 'Name', exact: true }).focus();
  await page.keyboard.type('shop-on-call');
  await page.getByRole('checkbox', { name: 'Critical' }).focus();
  await page.keyboard.press('Space');
  await page.getByRole('textbox', { name: 'Namespaces' }).fill('shop');
  await expect(page.locator('main')).toContainText('So it is for: Critical alerts in the namespace shop');
  await page.getByRole('combobox', { name: 'Service' }).first().focus();
  await page.keyboard.press('Enter');
  await page.getByRole('option', { name: 'Slack' }).press('Enter');
  const sent = page.waitForRequest((r) => r.method() === 'PUT');
  await page.getByRole('button', { name: 'Create route' }).press('Enter');
  const request = await sent;
  expect(request.url()).toContain('/alert-routes/shop-on-call');
  expect(request.headers()['if-none-match']).toBe('*');
  expect(request.postDataJSON()).toMatchObject({ position: 40, match: { severities: ['critical'], namespaces: ['shop'] }, destinations: [{ integration: 'slack' }] });
  await expect(page).toHaveURL('/integrations/routes');
});

test('a change by somebody else is shown before it could be overwritten', async ({ page }) => {
  await open(page, '/integrations/routes/payments-on-call');
  await page.getByRole('textbox', { name: 'Description' }).fill('Mine');
  await page.route('**/api/v2/alert-routes/payments-on-call', async (route) => {
    if (route.request().method() === 'PUT') return route.fulfill({ status: 412, contentType: 'application/problem+json', body: JSON.stringify({ status: 412, code: 'precondition_failed' }) });
    const route1 = await (await route.fetch()).json();
    return route.fulfill({ json: { ...route1, revision: 3, position: 15 } });
  });
  await page.getByRole('button', { name: 'Save route' }).click();
  await expect(page.locator('main')).toContainText('Position');
  await expect(page.getByRole('button', { name: 'Save route' })).toBeDisabled();
  await expect(page.getByRole('textbox', { name: 'Description' })).toHaveValue('Mine');
  expect(await problems(page)).toEqual([]);
});

test('the test of a route says before that it sends, and after what became of it', async ({ page }) => {
  const tests = requests(page, '/test');
  await open(page, '/integrations/routes');
  await page.getByRole('button', { name: 'Test payments-on-call' }).click();
  const dialog = page.getByRole('dialog');
  await expect(dialog).toContainText('It really goes to: Slack, C0EXAMPLE1; Microsoft Teams, default channel');
  expect(tests).toHaveLength(0);
  await dialog.getByRole('button', { name: 'Send it' }).click();
  await expect(dialog.getByRole('status')).toContainText('The webhook answered with status 404');
  expect(await problems(page)).toEqual([]);
});

test('a key for one cluster gets no tabs that lead nowhere', async ({ page }) => {
  await open(page, '/alerts', { scenario: 'limited' });
  await expect(page.locator('main').getByRole('link', { name: 'Incidents' })).toHaveCount(0);
  await expect(page.getByRole('table').first()).not.toContainText('prod-east');
  await open(page, '/integrations/routes', { scenario: 'limited' });
  await expect(page.locator('main')).toContainText('only for those who see all clusters');
});

test('a key for one namespace works with its alerts and finds no others', async ({ page }) => {
  await open(page, '/alerts', { scenario: 'namespace' });
  const table = page.getByRole('table').first();
  await expect(table).toContainText('checkout-api');
  for (const hidden of ['ledger', 'fraud-scoring', 'Certificate ends', 'A probe failed']) await expect(table).not.toContainText(hidden);
  await expect(page.locator('main').getByRole('link', { name: 'Incidents' })).toHaveCount(0);

  await open(page, '/alerts/alr_0', { scenario: 'namespace' });
  await expect(page.getByRole('button', { name: 'Show the logs' })).toBeVisible();
  await expect(page.getByRole('button', { name: 'Open pull request' })).toBeEnabled();
  await expect(panel(page, 'Changed before the alert')).toContainText("if your key also covers the Kargo project's namespace");

  await open(page, '/alerts/alr_6', { scenario: 'namespace' });
  await expect(page.locator('main')).toContainText("This alert isn't there");
});

test('servers of before show no alerts and no integrations, and everything else works', async ({ page }) => {
  for (const path of ['/', '/clusters/prod-east/namespaces/shop/workloads/Deployment/checkout-api']) {
    await open(page, path, { scenario: 'previous' });
    const navigation = page.getByRole('navigation', { name: 'Main' });
    await expect(navigation.getByRole('link', { name: 'Alerts' })).toHaveCount(0);
    await expect(navigation.getByRole('link', { name: 'Integrations' })).toHaveCount(0);
    await expect(page.locator('main')).not.toContainText('Could not load');
  }
});

test('the connections say how alerts are sent on, and an incident leads to its alert', async ({ page }) => {
  await open(page, '/integrations');
  await expect(page.getByRole('link', { name: /incident\.io alert source.*Last alert sent/ })).toBeVisible();
  await page.getByRole('link', { name: /PagerDuty events/ }).click();
  await expect(page.getByRole('heading', { name: 'Forwarding' })).toBeVisible();
  await expect(page.getByText('Given up in the last 24 hours')).toBeVisible();
  await expect(page.getByText('Sartor waits before it sends anything again.')).toBeVisible();
  expect(await problems(page)).toEqual([]);

  await open(page, '/incidents');
  await page.getByRole('link', { name: 'Alert in Sartor' }).click();
  await expect(page).toHaveURL(/\/alerts\/alr_0/);
  await expect(page.getByText('incident.io alert source')).toBeVisible();
});
