import { expect, test } from '@playwright/test';
import type { Theme } from './open';
import { appNavigation, open, problems } from './open';
import { FOUNDATION_PAGES, FOUNDATION_SCENARIOS, WORKLOAD } from './routes';

const navigation = appNavigation;

for (const theme of ['light', 'dark'] as Theme[]) {
  for (const [name, path] of Object.entries({ ...FOUNDATION_PAGES, 'new-access-rule': '/new-access-rule' })) {
    test(`route renders, ${name}, ${theme}`, async ({ page }) => {
      await open(page, path, { theme, scenario: name === 'new-access-rule' ? 'person' : FOUNDATION_SCENARIOS[name] });
      await expect(page.locator('main')).toBeVisible();
      expect(await problems(page)).toEqual([]);
      expect.soft(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth), name).toBeLessThanOrEqual(0);
    });
  }
}

for (const theme of ['light', 'dark'] as Theme[]) {
  test(`collapsed sidebar survives reload, ${theme}`, async ({ page }) => {
    await open(page, '/workloads', { theme });
    await page.getByRole('button', { name: 'Collapse the menu' }).click();
    await page.reload();
    await expect(page.getByRole('button', { name: 'Expand the menu' })).toBeVisible();
    await expect(page.getByRole('navigation', { name: 'Sidebar' })).toBeVisible();
  });
}

test('keyboard focus in the sidebar and search dialog', async ({ page }) => {
  await open(page, '/changes');
  await page.keyboard.press('Tab');
  await expect(page.getByRole('link', { name: 'Skip to the page' })).toBeFocused();
  await page.keyboard.press('Tab');
  const sidebar = navigation(page);
  await expect(sidebar.getByRole('button', { name: /Cluster:/ })).toBeFocused();
  await page.getByRole('button', { name: 'Search' }).click();
  await expect(page.getByRole('combobox', { name: 'Search pages, workloads and clusters' })).toBeFocused();
  await page.keyboard.press('Escape');
  await expect(page.getByRole('button', { name: 'Search' })).toBeFocused();
});

test('cluster switcher opens from the keyboard', async ({ page }) => {
  await open(page, '/workloads');
  await navigation(page).getByRole('button', { name: /Cluster:/ }).focus();
  await page.keyboard.press('Enter');
  await expect(page.getByRole('menuitem', { name: /prod-east/ }).first()).toBeVisible();
  await page.keyboard.press('Escape');
});

for (const theme of ['light', 'dark'] as Theme[]) {
  test(`contrast on workloads, ${theme}`, async ({ page }) => {
    await open(page, '/workloads', { theme });
    expect(await problems(page)).toEqual([]);
  });
}

test('1024px width without horizontal scroll on key pages', async ({ page }) => {
  for (const path of ['/', '/workloads', '/changes', '/settings', WORKLOAD]) {
    await open(page, path);
    await page.setViewportSize({ width: 1024, height: 900 });
    await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth - innerWidth), path).toBeLessThanOrEqual(0);
  }
});

test('long cluster and workload names stay within the layout', async ({ page }) => {
  await open(page, '/workloads?cluster=prod-east');
  await page.setViewportSize({ width: 1280, height: 900 });
  const switcher = navigation(page).getByRole('button', { name: /Cluster:/ });
  const box = await switcher.boundingBox();
  const sidebar = await navigation(page).boundingBox();
  expect(box && sidebar && box.x + box.width).toBeLessThanOrEqual(sidebar.x + sidebar.width + 1);
});

for (const [label, path, scenario] of [
  ['empty workloads', '/workloads', 'empty'],
  ['loading gate', '/', 'down'],
  ['missing page', '/nothing-here', 'full'],
] as const) {
  test(`state: ${label}`, async ({ page }) => {
    await open(page, path, { scenario });
    await expect(page.locator('main')).toBeVisible();
    expect(await problems(page)).toEqual([]);
  });
}