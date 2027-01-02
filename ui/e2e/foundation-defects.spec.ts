import { expect, test } from '@playwright/test';
import { open, type Theme } from './open';

async function blockLocalStorage(page: import('@playwright/test').Page) {
  await page.addInitScript(() => {
    const denied = () => {
      throw new DOMException('denied', 'SecurityError');
    };
    const storage = { getItem: denied, setItem: denied, removeItem: denied, clear: denied, key: () => null, length: 0 };
    Object.defineProperty(window, 'localStorage', { value: storage, configurable: true });
  });
}

test('the page renders when localStorage is denied, and the menu can be collapsed', async ({ page }) => {
  await blockLocalStorage(page);
  await open(page, '/workloads');
  await expect(page.locator('main')).toBeVisible();
  await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
  await page.locator('header').getByRole('button', { name: 'Collapse the menu' }).click();
  await expect(page.getByRole('button', { name: 'Expand the menu' })).toBeVisible();
});

test('the cluster switcher works on a phone', async ({ page }) => {
  await open(page, '/workloads', { size: 'phone' });
  await page.getByRole('button', { name: /Cluster:/ }).click();
  await page.getByRole('menuitem', { name: 'prod-west' }).click();
  await expect(page).toHaveURL(/cluster=prod-west/);
});

test('the cluster switcher works below the sidebar breakpoint', async ({ page }) => {
  await open(page, '/workloads');
  await page.setViewportSize({ width: 900, height: 900 });
  await page.reload({ waitUntil: 'networkidle' });
  await page.getByRole('button', { name: /Cluster:/ }).click();
  await page.getByRole('menuitem', { name: 'prod-east' }).click();
  await expect(page).toHaveURL(/cluster=prod-east/);
});

test('links use the link colour token', async ({ page }) => {
  await open(page, '/workloads');
  const link = page.getByRole('link', { name: /PR #/ }).first();
  await expect(link).toBeVisible();
  expect(
    await link.evaluate((el) => {
      const wanted = getComputedStyle(el).color;
      const probe = document.createElement('span');
      probe.style.color = 'var(--color-link)';
      document.body.appendChild(probe);
      const token = getComputedStyle(probe).color;
      probe.remove();
      return wanted === token;
    }),
  ).toBe(true);
});

for (const theme of ['light', 'dark'] as Theme[]) {
  test(`field edges and the chosen tab use visible borders, ${theme}`, async ({ page }) => {
    await open(page, '/new-policy', { theme });
    const input = page.getByLabel(/^Name$/);
    expect(
      await input.evaluate((el) => {
        const wanted = getComputedStyle(el).borderTopColor;
        const probe = document.createElement('span');
        probe.style.borderTopColor = 'var(--color-input)';
        document.body.appendChild(probe);
        const token = getComputedStyle(probe).borderTopColor;
        probe.remove();
        return wanted === token;
      }),
    ).toBe(true);

    await open(page, '/clusters/prod-east/namespaces/shop/workloads/Deployment/checkout-api/sizing', { theme });
    const activeTab = page.getByRole('link', { name: 'Sizing' });
    await expect(activeTab).toHaveAttribute('aria-current', 'page');
    expect(
      await activeTab.evaluate((el) => {
        const wanted = getComputedStyle(el).borderBottomColor;
        const probe = document.createElement('span');
        probe.style.borderBottomColor = 'var(--color-foreground)';
        document.body.appendChild(probe);
        const token = getComputedStyle(probe).borderBottomColor;
        probe.remove();
        return wanted === token;
      }),
    ).toBe(true);
  });
}

test('Settings appears once under More on a phone', async ({ page }) => {
  await open(page, '/workloads', { size: 'phone' });
  await page.getByRole('button', { name: 'More', exact: true }).click();
  const more = page.getByRole('dialog', { name: 'All pages' });
  await expect(more.getByRole('link', { name: 'Settings' })).toHaveCount(1);
});

test('with one cluster, Sartor is in the sidebar and the page header on a phone', async ({ page }) => {
  await open(page, '/workloads', { scenario: 'one' });
  await expect(page.getByRole('navigation', { name: 'Sidebar' }).getByRole('link', { name: 'Sartor home' })).toBeVisible();
  await open(page, '/workloads', { scenario: 'one', size: 'phone' });
  await expect(page.locator('header').getByRole('link', { name: 'Sartor home' })).toBeVisible();
});