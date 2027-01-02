import { expect, test } from '@playwright/test';
import { open } from './open';

test('from a blocker to its nodes, with the filters in the address', async ({ page }) => {
  await open(page, '/node-blockers');
  const rows = page.getByRole('region', { name: 'Blockers' }).getByRole('listitem');
  await expect(rows).toHaveCount(8);

  await page.getByRole('combobox', { name: 'Effect' }).focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('option', { name: 'Any effect' })).toBeFocused();
  await page.keyboard.press('ArrowDown');
  await expect(page.getByRole('option', { name: 'Blocks', exact: true })).toBeFocused();
  await page.keyboard.press('Enter');
  await expect(page).toHaveURL('/node-blockers?effect=blocks');
  await expect(rows).toHaveCount(5);

  await page.getByRole('searchbox', { name: 'Object or workload' }).fill('checkout');
  await page.keyboard.press('Enter');
  await expect(page).toHaveURL('/node-blockers?effect=blocks&search=checkout');
  await expect(rows).toHaveCount(1);
  await expect(rows).toContainText('$561 a month');

  await rows.getByRole('link', { name: '2 nodes' }).click();
  await expect(page).toHaveURL('/node-blockers/nodes?cluster=prod-east&blocker=budget-checkout');
  await expect(page.getByRole('row')).toHaveCount(3);
  await page.getByRole('button', { name: /^Held by PodDisruptionBudget checkout-api/ }).click();
  await expect(page).toHaveURL('/node-blockers/nodes?cluster=prod-east');
  await expect(page.getByRole('row')).toHaveCount(10);
});

test('sorting is behind "More filters"', async ({ page }) => {
  await open(page, '/node-blockers/nodes');
  await page.getByRole('button', { name: 'More filters' }).click();
  await page.getByRole('combobox', { name: 'Sort by' }).click();
  await page.getByRole('option', { name: 'Highest price' }).click();
  await expect(page).toHaveURL('/node-blockers/nodes?sort=price');
  await expect(page.getByRole('row').nth(1)).toContainText('node-g1');
});

test('a workload that holds nodes says so, and links to why', async ({ page }) => {
  await open(page, '/clusters/prod-east/namespaces/shop/workloads/Deployment/checkout-api');
  await page.getByRole('link', { name: '1 blocker' }).click();
  await expect(page.getByRole('region', { name: 'Keeps nodes from being removed' })).toBeInViewport();
});

test('a server that can’t check the nodes has no menu entry, and the address explains it', async ({ page }) => {
  await open(page, '/node-blockers', { scenario: 'nodb' });
  await expect(page.getByText("This server can't check the nodes")).toBeVisible();
  await expect(page.getByRole('navigation', { name: 'Sidebar' }).getByRole('link', { name: 'Nodes' })).toHaveCount(0);
});
