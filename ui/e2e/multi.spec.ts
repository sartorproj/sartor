import { expect, test, type Page } from '@playwright/test';
import { open, problems, SIZES, type View } from './open';

/** Many clusters that report to one server, each with something else that is wrong. */

const LONG = 'example-cluster-with-a-very-long-name-in-a-region-far-away';
const multi = (page: Page, path: string, view: View = {}) => open(page, path, { scenario: 'multi', ...view });
const workload = (cluster: string, rest = 'shop/workloads/Deployment/checkout-api') => `/clusters/${cluster}/namespaces/${rest}`;

/** What the server answered with an error. */
function refused(page: Page) {
  const urls: string[] = [];
  page.on('response', (r) => r.status() >= 400 && urls.push(`${r.status()} ${r.url()}`));
  return urls;
}

for (const size of Object.keys(SIZES) as Array<keyof typeof SIZES>) {
  for (const path of ['/', '/clusters', '/workloads', '/workloads/left-out', '/savings', '/node-blockers', '/node-blockers/nodes', '/settings', '/fitprofiles', '/clusters/example-cluster-2', '/clusters/example-cluster-8', `/clusters/${LONG}`, workload('example-cluster-4'), `${workload('example-cluster-4')}/sizing`, workload('example-cluster-7')]) {
    test(`${path} is accessible and as wide as the screen, ${size}`, async ({ page }) => {
      const errors = refused(page);
      await multi(page, path, { size, theme: size === 'phone' ? 'dark' : 'light' });
      expect(errors).toEqual([]);
      expect(await problems(page)).toEqual([]);
      expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBeLessThanOrEqual(0);
    });
  }
}

test('a workload that was deleted is not shown as current', async ({ page }) => {
  await multi(page, `${workload('example-cluster-4')}/sizing`);
  await expect(page.getByText('This workload is no longer in example-cluster-4')).toBeVisible();
  await expect(page.getByRole('heading', { name: 'This is what Sartor recommended while the workload was there' })).toBeVisible();
  await expect(page.getByText('Over-provisioned')).toHaveCount(0);

  await multi(page, `${workload('example-cluster-1')}/sizing`);
  await expect(page.getByText(/no longer in/)).toHaveCount(0);
});

test('a workload that is scaled to zero is not called deleted', async ({ page }) => {
  await multi(page, `${workload('example-cluster-4', 'platform/workloads/Deployment/notifications')}/sizing`);
  await expect(page.getByText('This workload has no pods')).toBeVisible();
  await expect(page.getByRole('heading', { name: 'This is what Sartor recommended while the workload had pods' })).toBeVisible();
  await expect(page.getByText(/no longer in/)).toHaveCount(0);

  await multi(page, '/workloads?state=noPods');
  await expect(page.getByText('notifications').first()).toBeVisible();
});

test('a FitProfile is only used in the clusters that have it', async ({ page }) => {
  const errors = refused(page);
  await multi(page, workload('example-cluster-7'));
  await expect(page.getByText('not in this cluster, so the percentile strategy with its defaults applies').first()).toBeVisible();
  await expect(page.getByRole('link', { name: 'balanced' })).toHaveCount(0);
  await multi(page, '/fitprofiles?search=balanced');
  await expect(page.getByRole('cell', { name: 'example-cluster-1', exact: true }).first()).toBeVisible();
  await expect(page.getByRole('cell', { name: 'example-cluster-7', exact: true })).toHaveCount(0);
  await expect(page.getByText('All Strategies')).toBeVisible();
  expect(errors).toEqual([]);
});

test('the clusters list says which do not report, and agrees with the nodes', async ({ page }) => {
  await multi(page, '/clusters');
  await expect(page.getByText('7 of 9 clusters need attention. example-cluster-5 has never reported. example-cluster-6 has not reported for more than a week.')).toBeVisible();
  const row = (name: string) => page.getByRole('row').filter({ hasText: name });
  await expect(row('example-cluster-5')).toContainText('Never reported');
  await expect(row('example-cluster-6')).toContainText('Stopped reporting');
  await expect(row('example-cluster-2')).toContainText('6 of 9 nodes blocked');
  await expect(row('example-cluster-2')).toContainText('Saving not known');

  await multi(page, '/clusters/example-cluster-2');
  await expect(page.getByText('6 of 9 nodes blocked')).toBeVisible();
  await multi(page, '/node-blockers/nodes?cluster=example-cluster-2');
  await expect(page.getByText('6 of 9 nodes have something')).toBeVisible();
});

test('savings have the colour of their own sign', async ({ page }) => {
  await multi(page, '/clusters');
  const row = page.getByRole('row').filter({ hasText: 'example-cluster-3' });
  const color = (text: RegExp) => row.getByText(text).last().evaluate((e) => getComputedStyle(e).color);
  const [cores, memory] = [await color(/^[\d.]+ cores$/), await color(/GiB$/)];
  expect(memory).not.toBe(cores);
});

test('every number of what needs attention leads to as many workloads', async ({ page }) => {
  await multi(page, '/workloads');
  const links = page.getByRole('main').locator('a[href*="state="]');
  const found = await links.evaluateAll((all) => all.map((a) => ({ text: a.textContent!, href: a.getAttribute('href')! })));
  expect(found.length).toBeGreaterThan(2);
  let counted = 0;
  for (const { text, href } of found) {
    const count = Number(/\d+/.exec(text)?.[0]);
    if (!count) continue;
    counted++;
    await multi(page, href);
    await expect(page.getByText(new RegExp(`^${count} of \\d+ workloads`)), `${text} ${href}`).toBeVisible();
  }
  expect(counted).toBeGreaterThan(2);
});

test('what the metrics backend said is short, with all of it below', async ({ page }) => {
  await multi(page, '/workloads/left-out');
  await expect(page.getByText('A query needs more memory than the metrics backend allows.').first()).toBeVisible();
  await expect(page.getByText('The metrics backend refused a query without a reason (HTTP 422).').first()).toBeVisible();
  const all = page.getByLabel('All that the server said').first();
  await expect(all).toBeHidden();
  await page.getByText('Details').first().click();
  await expect(all).toBeVisible();
  await expect(all).toContainText('422');
});

test('settings have names and times that people use', async ({ page }) => {
  await multi(page, '/settings');
  const main = page.getByRole('main');
  await expect(main).not.toContainText(/signIn|gitWriteback/);
  await expect(main).not.toContainText(/\d+h0m/);
});

test('cluster names stay whole, or are cut with the whole name at hand', async ({ page }) => {
  await multi(page, '/node-blockers');
  const name = page.getByText('example-cluster-3', { exact: true });
  expect(await name.evaluate((e) => e.getClientRects().length)).toBe(1);
  await multi(page, '/node-blockers/nodes');
  await expect(page.getByTitle(LONG).first()).toBeVisible();
});

test('the savings map tells clusters with the same namespaces apart', async ({ page }) => {
  await multi(page, '/savings');
  const map = page.getByRole('region', { name: 'Savings map' });
  const titles = await map.locator('[title]').evaluateAll((all) => all.map((e) => e.getAttribute('title')!.split(':')[0]));
  expect(titles.length).toBeGreaterThan(10);
  expect(new Set(titles).size).toBe(titles.length);
  expect(titles.every((t) => t.includes(' / '))).toBe(true);
  await expect(page.getByText('Per cluster').locator('xpath=ancestor::section[1]').getByText('129 → 85.9 cores')).toBeVisible();
});

test('breadcrumbs end with the last name', async ({ page }) => {
  for (const path of ['/clusters/example-cluster-1', workload('example-cluster-1')]) {
    await multi(page, path);
    expect((await page.getByRole('navigation', { name: 'Breadcrumb' }).innerText()).trim()).not.toMatch(/\/$/);
  }
});

test('a promotion names each version once', async ({ page }) => {
  await multi(page, workload('example-cluster-1'));
  const text = await page.getByRole('main').innerText();
  expect(text).toContain('2.15.0');
  expect(text).not.toMatch(/2\.15\.0, 2\.15\.0/);
});

test('without alerts, how long they are kept is said once', async ({ page }) => {
  await open(page, '/alerts', { scenario: 'empty' });
  expect((await page.getByRole('main').innerText()).match(/kept for 90 days|for 90 days/g)).toHaveLength(1);
});

test('one cluster has none of this', async ({ page }) => {
  await open(page, '/savings', { scenario: 'one' });
  await expect(page.getByText('Per cluster')).toHaveCount(0);
  await expect(page.getByRole('region', { name: 'Savings map' })).toContainText('by namespace');
  await open(page, '/workloads', { scenario: 'one' });
  await expect(page.getByText(/reported/)).toHaveCount(0);
});
