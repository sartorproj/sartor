import { expect, test } from '@playwright/test';
import { open } from './open';

const WORKLOAD = '/clusters/prod-east/namespaces/shop/workloads/Deployment/checkout-api';

test('the tabs of a workload are addresses, and work with the keyboard', async ({ page }) => {
  await open(page, `${WORKLOAD}?cluster=prod-east`);
  const tabs = page.getByRole('navigation', { name: 'Workload' }).getByRole('link');
  await expect(tabs).toHaveText(['Timeline', 'Sizing', 'Usage', 'Scaling', 'Recorded changes', 'Settings']);
  await tabs.first().focus();
  await page.keyboard.press('Tab');
  await page.keyboard.press('Enter');
  await expect(page).toHaveURL(`${WORKLOAD}/sizing?cluster=prod-east`);
  await expect(tabs.nth(1)).toHaveAttribute('aria-current', 'page');
  await expect(page.getByText('Recommendation confidence')).toBeVisible();
  await page.goBack();
  await expect(page.getByRole('group', { name: 'Timeline of checkout-api' })).toBeVisible();
});

test('on a phone the current tab is in view', async ({ page }) => {
  await open(page, `${WORKLOAD}/settings`, { size: 'phone' });
  const tabs = page.getByRole('navigation', { name: 'Workload' }).getByRole('link');
  await expect(tabs.last()).toBeInViewport({ ratio: 0.95 });
  await tabs.first().click();
  await expect(tabs.first()).toBeInViewport({ ratio: 0.95 });
});

test('links to the sections of the earlier page lead to their tabs', async ({ page }) => {
  await open(page, `${WORKLOAD}#override`);
  await expect(page).toHaveURL(`${WORKLOAD}/settings#override`);
  await open(page, `${WORKLOAD}#usage`);
  await expect(page).toHaveURL(`${WORKLOAD}/usage#usage`);
});

test('time, resource and kind of event with the keyboard', async ({ page }) => {
  await open(page, WORKLOAD);
  await page.getByRole('combobox', { name: 'Time' }).focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('option', { name: '7 days' })).toBeFocused();
  await page.keyboard.press('End');
  await expect(page.getByRole('option', { name: '30 days' })).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(page).toHaveURL(`${WORKLOAD}?period=30d`);
  await expect(page.getByRole('group', { name: 'Sartor' }).getByRole('button', { name: /events/ }).first()).toBeVisible();
  await page.getByRole('combobox', { name: 'Resource' }).focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('option', { name: 'Memory' })).toBeFocused();
  await page.keyboard.press('ArrowDown');
  await expect(page.getByRole('option', { name: 'CPU' })).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(page).toHaveURL(`${WORKLOAD}?period=30d&resource=cpu`);
  await expect(page.getByRole('img', { name: /^CPU of the busiest pod/ })).toBeVisible();

  await page.getByRole('combobox', { name: 'Kind of event' }).click();
  await page.getByRole('option', { name: 'Sartor' }).click();
  const events = page.getByRole('region', { name: 'Events' }).getByRole('listitem');
  await expect(events.first()).toContainText('PR #512 opened');
  await expect(events.filter({ hasText: 'Scaling' })).toHaveCount(0);

  const mark = page.getByRole('group', { name: 'Sartor' }).getByRole('button').last();
  await mark.focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('dialog')).toContainText('PR #512 opened');
  await page.keyboard.press('Escape');
  await expect(mark).toBeFocused();
});

test('the filters of the changes are in the address', async ({ page }) => {
  await open(page, '/changes');
  const rows = page.locator('tbody tr');
  await page.getByRole('searchbox').fill('checkout');
  await expect(page).toHaveURL('/changes?q=checkout');
  await expect(rows.filter({ hasNotText: 'checkout-api' })).toHaveCount(0);
  await page.getByRole('combobox', { name: 'State' }).click();
  await page.getByRole('option', { name: 'Regressed' }).click();
  await expect(rows).toHaveCount(1);
  await page.getByRole('button', { name: 'More filters' }).click();
  await page.getByRole('textbox', { name: 'Namespace' }).fill('payments');
  await page.keyboard.press('Enter');
  await expect(page).toHaveURL('/changes?q=checkout&phase=regressed&namespace=payments');
  await expect(page.getByText('No changes like this')).toBeVisible();
  await page.keyboard.press('Escape');
  await page.getByRole('button', { name: 'Clear filters' }).first().click();
  await expect(page).toHaveURL('/changes');
  await expect(rows.first()).toBeVisible();
});
