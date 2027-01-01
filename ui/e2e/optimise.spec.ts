import { expect, test, type Page } from '@playwright/test';
import { open, problems, SIZES } from './open';

/** Home, Workloads and Savings as they are used. */

const params = (page: Page) => new URL(page.url()).searchParams;
const visible = async (page: Page, text: string) => {
  const box = (await page.getByText(text).boundingBox())!;
  const bar = (await page.getByRole('navigation', { name: 'Main' }).boundingBox())!;
  return box.y >= 0 && box.y + box.height <= (bar.y > 0 ? bar.y : page.viewportSize()!.height);
};

for (const size of Object.keys(SIZES) as Array<keyof typeof SIZES>) {
  test(`Home shows an expired token without scrolling, ${size}`, async ({ page }) => {
    await open(page, '/', { size });
    expect(await visible(page, "Sartor can't write to GitHub")).toBe(true);
    await page.getByRole('link', { name: 'Renew the token' }).click();
    await expect(page).toHaveURL('/settings');
  });
}

test('what needs attention leads to the workloads it is about', async ({ page }) => {
  await open(page, '/');
  const about = page.getByRole('listitem').filter({ hasText: 'fraud-scoring runs out of memory' });
  await about.getByRole('link', { name: 'See them' }).click();
  await expect(page.getByLabel('Search workloads')).toHaveValue('fraud-scoring');
  await expect(page.getByText('1 of', { exact: false }).or(page.getByText('3 of 51 workloads'))).toBeVisible();
});

test('the filters of Workloads are in the address, and leaving and coming back keeps them', async ({ page }) => {
  await open(page, '/workloads');
  await page.getByLabel('Search workloads').fill('api');
  await expect.poll(() => params(page).get('search')).toBe('api');
  await page.getByRole('combobox', { name: 'State' }).click();
  await page.getByRole('option', { name: /Needs attention/ }).click();
  await expect.poll(() => params(page).get('state')).toBe('attention');
  await page.getByRole('link', { name: /Left out/ }).click();
  await expect(page).toHaveURL('/workloads/left-out');
  await page.goBack();
  await expect(page.getByLabel('Search workloads')).toHaveValue('api');
  expect(params(page).get('state')).toBe('attention');
  await page.getByRole('button', { name: 'Clear' }).first().click();
  await expect(page).toHaveURL('/workloads');
});

test('a workload is opened with the keyboard alone', async ({ page }) => {
  await open(page, '/workloads?search=ledger');
  const details = page.getByRole('button', { name: /Show details of payments\/ledger/ });
  await details.focus();
  await page.keyboard.press('Enter');
  const place = page.getByRole('region', { name: 'ledger in prod-east' });
  await expect(place).toBeVisible();
  expect(await problems(page)).toEqual([]);
  await page.keyboard.press('Tab');
  await page.keyboard.press('Tab');
  await expect(place.getByRole('link', { name: 'prod-east' })).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(page).toHaveURL('/clusters/prod-east/namespaces/payments/workloads/StatefulSet/ledger');
});

test('no workload is in two lists', async ({ page }) => {
  const names = async () => (await page.getByRole('button', { name: /Show details of/ }).evaluateAll((all) => all.map((b) => b.getAttribute('aria-label')!))).sort();
  await open(page, '/workloads');
  const followed = await names();
  await page.getByRole('link', { name: /Not followed yet/ }).click();
  await expect(page.getByText('invoice-export').first()).toBeVisible();
  const others = await names();
  expect(followed.length).toBeGreaterThan(0);
  expect(others.length).toBeGreaterThan(0);
  expect(others.filter((name) => followed.includes(name))).toEqual([]);
});

const OLD: Array<[from: string, to: string]> = [
  ['/tailorings?search=api&cluster=prod-east', '/workloads?search=api&cluster=prod-east'],
  ['/discovery?cluster=staging', '/workloads/not-followed?cluster=staging'],
  ['/analytics?namespaces=shop&directions=under', '/savings?namespaces=shop&directions=under'],
  ['/analytics#resources', '/savings/costs#resources'],
  ['/savings?view=resources&cluster=staging', '/savings/costs?cluster=staging#resources'],
  ['/costs', '/savings/costs'],
  ['/?window=720h&scope=all', '/savings?window=720h&scope=all'],
];

for (const [from, to] of OLD) {
  test(`the old address ${from} still works`, async ({ page }) => {
    await open(page, from);
    await expect(page).toHaveURL(to);
    await expect(page.locator('main h1')).toHaveText(to.startsWith('/workloads') ? 'Workloads' : to.startsWith('/savings/costs') ? 'Costs' : 'Savings');
  });
}

test('More filters finds the workloads of an autoscaler', async ({ page }) => {
  await open(page, '/workloads');
  await page.getByRole('button', { name: /More filters/ }).click();
  await page.getByRole('combobox', { name: 'Autoscaler' }).click();
  await page.getByRole('option', { name: /^KEDA/ }).click();
  await expect.poll(() => params(page).get('autoscalerKind')).toBe('KEDA');
  await expect(page.getByRole('listbox')).toHaveCount(0);
  expect(await problems(page)).toEqual([]);
  await page.keyboard.press('Escape');
  await expect(page.getByRole('button', { name: 'More filters 1 in use' })).toBeVisible();
  await expect(page.getByRole('status').filter({ hasText: /of \d+ workloads/ })).toBeVisible();
  await page.getByRole('button', { name: /^Show details of/ }).first().click();
  await expect(page.getByText('KEDA', { exact: true }).first()).toBeVisible();
});

test('one click on Savings shows the largest first, and the filters and the window keep each other', async ({ page }) => {
  await open(page, '/savings');
  await page.getByRole('group', { name: 'Window' }).getByRole('button', { name: '30d' }).click();
  await expect.poll(() => params(page).get('window')).toBe('720h');
  await page.getByLabel('Search workloads').fill('ledger');
  await expect.poll(() => params(page).get('search')).toBe('ledger');
  expect(params(page).get('window')).toBe('720h');
  await page.getByRole('link', { name: 'Largest savings first' }).click();
  await expect(page.getByRole('columnheader', { name: 'A month' })).toHaveAttribute('aria-sort', 'descending');
  await expect(page.getByRole('heading', { name: 'By workload' })).toBeInViewport();
  expect(Object.fromEntries(params(page))).toMatchObject({ window: '720h', search: 'ledger', sort: 'cost.netPerMonth' });
});

test('merged changes of the chosen window have their total', async ({ page }) => {
  await open(page, '/savings', { size: 'phone' });
  const merged = page.getByLabel('Fleet totals').getByText('Merged changes', { exact: true }).locator('..');
  await expect(merged).toContainText('−19.2 cores · −32.0 GiB');
  expect(await merged.locator('div').last().evaluate((e) => e.scrollWidth - e.clientWidth)).toBeLessThanOrEqual(0);
});

test('the open filters of Savings have no problems', async ({ page }) => {
  await open(page, '/savings');
  await page.getByRole('button', { name: /More filters/ }).click();
  await page.getByText('No autoscaler').click();
  await expect.poll(() => params(page).toString()).toContain('none');
  expect(await problems(page)).toEqual([]);
});

test('a key for one cluster sees no costs of all of them', async ({ page }) => {
  await open(page, '/savings', { scenario: 'limited' });
  await expect(page.getByText('Costs now')).toHaveCount(0);
  await expect(page.getByRole('link', { name: 'Costs' })).toHaveCount(0);
});
