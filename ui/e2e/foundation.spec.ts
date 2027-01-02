import { expect, test } from '@playwright/test';
import type { Theme } from './open';
import { appNavigation, open, problems, SIZES } from './open';
import { FOUNDATION_PAGES, FOUNDATION_SCENARIOS } from './routes';
import { LONG_CLUSTER, LONG_NAMESPACE, LONG_WORKLOAD } from '../src/mocks/trouble';

const navigation = appNavigation;
const LONG_WORKLOAD_PATH = `/clusters/${LONG_CLUSTER}/namespaces/${LONG_NAMESPACE}/workloads/Deployment/${LONG_WORKLOAD}`;

const collapseButton = (page: import('@playwright/test').Page) => page.locator('header').getByRole('button', { name: /Collapse the menu|Expand the menu/ });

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
    await collapseButton(page).click();
    await page.reload();
    await expect(collapseButton(page)).toHaveAccessibleName('Expand the menu');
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

const layoutPages = Object.values(FOUNDATION_PAGES);

for (const collapsed of [false, true] as const) {
  for (const theme of ['light', 'dark'] as Theme[]) {
    test(`1024px width without horizontal scroll, ${collapsed ? 'collapsed' : 'expanded'}, ${theme}`, async ({ page }) => {
      test.setTimeout(180_000);
      await page.setViewportSize({ width: 1024, height: 900 });
      await page.addInitScript((value) => localStorage.setItem('sartor-ui-sidebar-collapsed', value), collapsed ? '1' : '0');
      for (const path of layoutPages) {
        await open(page, path, { theme });
        await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth - innerWidth), path).toBeLessThanOrEqual(0);
      }
    });
  }
}

test('long cluster and workload names stay within the layout', async ({ page }) => {
  await open(page, `/workloads?cluster=${LONG_CLUSTER}`, { scenario: 'multi' });
  await page.setViewportSize({ width: 1280, height: 900 });
  const switcher = navigation(page).getByRole('button', { name: new RegExp(LONG_CLUSTER.slice(0, 24)) });
  await expect(switcher).toBeVisible();
  const switcherBox = await switcher.boundingBox();
  const sidebarBox = await navigation(page).boundingBox();
  expect(switcherBox).not.toBeNull();
  expect(sidebarBox).not.toBeNull();
  expect(switcherBox!.x + switcherBox!.width).toBeLessThanOrEqual(sidebarBox!.x + sidebarBox!.width + 1);
  await expect(page.getByRole('cell', { name: new RegExp(LONG_WORKLOAD.slice(0, 20)) }).first()).toBeVisible();
  await expect(page.getByRole('heading', { level: 1 })).toBeVisible();

  await open(page, LONG_WORKLOAD_PATH, { scenario: 'multi' });
  await expect(page.getByRole('heading', { level: 1 })).toContainText(LONG_WORKLOAD.slice(0, 20));
  const mainBox = await page.locator('main').boundingBox();
  const headingBox = await page.getByRole('heading', { level: 1 }).boundingBox();
  expect(mainBox).not.toBeNull();
  expect(headingBox).not.toBeNull();
  expect(headingBox!.x + headingBox!.width).toBeLessThanOrEqual(mainBox!.x + mainBox!.width + 1);
});

test('state: empty workloads', async ({ page }) => {
  await open(page, '/workloads', { scenario: 'empty' });
  await expect(page.locator('main')).toBeVisible();
  expect(await problems(page)).toEqual([]);
});

test('state: loading gate', async ({ page }) => {
  await page.setViewportSize(SIZES.wide);
  await page.context().addCookies([{ name: 'sartor-mock', value: 'full', url: 'http://localhost:4173' }]);
  await page.route('**/api/v2/**', () => {});
  await page.goto('/', { waitUntil: 'commit' });
  await expect(page.getByText('Loading the Sartor server')).toBeVisible();
});

test('state: server error', async ({ page }) => {
  await open(page, '/', { scenario: 'down' });
  await expect(page.getByText(/database is not available/i)).toBeVisible();
  expect(await problems(page)).toEqual([]);
});

test('state: missing page', async ({ page }) => {
  await open(page, '/nothing-here', { scenario: 'full' });
  await expect(page.locator('main')).toBeVisible();
  expect(await problems(page)).toEqual([]);
});