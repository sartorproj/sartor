import { expect, test, type Page } from '@playwright/test';
import { appNavigation, open, problems, type Theme } from './open';

const WORKLOAD = '/clusters/prod-east/namespaces/shop/workloads/Deployment/checkout-api';
const navigation = appNavigation;
const search = (page: Page) => page.getByRole('combobox', { name: 'Search pages, workloads and clusters' });

for (const theme of ['light', 'dark'] as Theme[]) {
  test(`navigation, ${theme}`, async ({ page }) => {
    await open(page, '/changes', { theme });
    await expect(navigation(page)).toHaveScreenshot(`navigation-wide-${theme}.png`);
    await page.getByRole('button', { name: 'Search' }).click();
    await search(page).fill('checkout');
    await expect(page.getByRole('option').first()).toBeVisible();
    await expect.soft(page.getByRole('dialog')).toHaveScreenshot(`search-${theme}.png`);
    expect(await problems(page)).toEqual([]);
  });
}

for (const theme of ['light', 'dark'] as Theme[]) {
  test(`collapsed navigation, ${theme}`, async ({ page }) => {
    await open(page, '/changes', { theme });
    await page.evaluate(() => localStorage.setItem('sartor-ui-sidebar-collapsed', '1'));
    await page.reload();
    await page.evaluate(() => document.fonts.ready);
    await expect(page.getByRole('heading', { level: 1 })).toBeVisible();
    await expect(navigation(page)).toHaveScreenshot(`navigation-collapsed-${theme}.png`);
    expect(await problems(page)).toEqual([]);
  });
}

test('the collapsed menu stays after a reload', async ({ page }) => {
  await open(page, '/workloads');
  await page.locator('header').getByRole('button', { name: 'Collapse the menu' }).click();
  await page.reload();
  await expect(page.getByRole('button', { name: 'Expand the menu' })).toBeVisible();
});

test('a phone has a bar at the bottom, and all pages under More', async ({ page }) => {
  await open(page, WORKLOAD, { size: 'phone' });
  await expect.soft(navigation(page)).toHaveScreenshot('navigation-phone.png');
  await page.getByRole('button', { name: 'More' }).click();
  const more = page.getByRole('dialog', { name: 'All pages' });
  await expect(more.getByRole('link', { name: 'Workloads' })).toHaveAttribute('aria-current', 'page');
  await expect.soft(more).toHaveScreenshot('more-phone.png');
  expect(await problems(page)).toEqual([]);
  await more.getByRole('link', { name: 'Policies' }).click();
  await expect(more).toBeHidden();
  await expect(page).toHaveURL('/policies');
});

for (const theme of ['light', 'dark'] as Theme[]) {
  test(`the account of somebody who signed in, ${theme}`, async ({ page }) => {
    await open(page, '/changes', { theme, scenario: 'person' });
    // Not with the open menu: that hides the page from screen readers, which axe takes for a page without content.
    expect(await problems(page)).toEqual([]);
    await page.getByRole('button', { name: 'Account of Alex Moreno' }).click();
    await expect(page.getByRole('menuitem', { name: 'Sign out' })).toBeVisible();
    await expect.soft(page).toHaveScreenshot(`account-wide-${theme}.png`, { clip: { x: 0, y: 700, width: 400, height: 300 } });
  });
}

test('the account is under More on a phone, and a page chosen there closes both', async ({ page }) => {
  await open(page, '/changes', { size: 'phone', scenario: 'person' });
  await page.getByRole('button', { name: 'More 2 waiting for your approval' }).click();
  await page.getByRole('button', { name: 'Account of Alex Moreno' }).click();
  await expect(page.getByRole('menuitem', { name: 'Sign out' })).toBeVisible();
  await expect.soft(page).toHaveScreenshot('account-phone.png');
  await page.getByRole('menuitem', { name: 'Personal tokens' }).click();
  await expect(page).toHaveURL('/personal-tokens');
  await expect(page.getByRole('dialog', { name: 'All pages' })).toBeHidden();
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Personal tokens');
});

test('whoever has to sign in comes back to the page they opened', async ({ page }) => {
  await open(page, '/changes?phase=approval', { scenario: 'signedout' });
  await expect(page).toHaveURL('/sign-in?return=%2Fchanges%3Fphase%3Dapproval');
  await expect(page.getByRole('link', { name: 'Sign in with Example ID' })).toHaveAttribute('href', /\/api\/v2\/auth\/login\/main\?return=%2Fchanges%3Fphase%3Dapproval$/);
});

test('pages fit on tablets, with the bar below and with the sidebar', async ({ page }) => {
  for (const width of [768, 1023, 1024]) {
    for (const path of ['/', '/workloads', '/savings', '/policies', WORKLOAD]) {
      await open(page, path);
      await page.setViewportSize({ width, height: 900 });
      // Charts follow a moment after the window.
      await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth - innerWidth), `${path} at ${width}`).toBeLessThanOrEqual(0);
      expect.soft(await page.locator('main h1').evaluate((h) => h.getBoundingClientRect().width), `title of ${path} at ${width}`).toBeGreaterThan(30);
    }
  }
});

test('the end of a page is above the bar of a phone', async ({ page }) => {
  await open(page, '/settings', { size: 'phone' });
  await page.evaluate(() => scrollTo(0, document.documentElement.scrollHeight));
  const end = await page.locator('main').evaluate((main) => main.lastElementChild!.getBoundingClientRect().bottom);
  expect(end).toBeLessThanOrEqual((await navigation(page).boundingBox())!.y + 1);
});

test('the search is used with the keyboard alone', async ({ page }) => {
  await open(page, '/changes?cluster=prod-east');
  await page.keyboard.press('Control+k');
  await expect(search(page)).toBeFocused();
  // The name of a page before it was called Settings.
  await page.keyboard.type('atelier');
  await expect(page.getByRole('option')).toHaveText(['Settings']);
  await page.keyboard.press('Enter');
  await expect(page).toHaveURL('/settings?cluster=prod-east');
  await expect(page).toHaveTitle('Settings · Sartor');
  await expect(page.locator('main')).toBeFocused();

  await page.keyboard.press('Control+k');
  await page.keyboard.type('checkout-api');
  const second = page.getByRole('option').nth(1);
  await expect(second).toBeVisible();
  await page.keyboard.press('ArrowDown');
  await expect(second).toHaveAttribute('aria-selected', 'true');
  await expect(search(page)).toHaveAttribute('aria-activedescendant', (await second.getAttribute('id'))!);
  await page.keyboard.press('ArrowUp');
  await page.keyboard.press('ArrowUp');
  await expect(page.getByRole('option').last()).toHaveAttribute('aria-selected', 'true');
  await page.keyboard.press('Home');
  await page.keyboard.press('Escape');
  await expect(search(page)).toBeHidden();
  await expect(page).toHaveURL('/settings?cluster=prod-east');
});

test('Esc gives the focus back to the search button', async ({ page }) => {
  await open(page, '/changes');
  const button = page.getByRole('button', { name: 'Search' });
  await button.focus();
  await page.keyboard.press('Enter');
  await search(page).fill('nothing is called this');
  await expect(page.getByRole('dialog').getByRole('status')).toHaveText('Nothing is called “nothing is called this”.');
  await page.keyboard.press('Escape');
  await expect(button).toBeFocused();
});

test('addresses of before lead to the new ones, with their filters', async ({ page }) => {
  for (const [from, to] of [
    ['/analytics?namespace=shop', '/savings?namespace=shop'],
    ['/costs#nodes', '/savings/costs#nodes'],
    ['/atelier', '/settings'],
    ['/tailorings?cluster=prod-east', '/workloads?cluster=prod-east'],
  ]) {
    await open(page, from);
    await expect(page).toHaveURL(to);
  }
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Workloads');
});

test('without a choice the theme is that of the system, also when it changes', async ({ page }) => {
  await page.emulateMedia({ colorScheme: 'dark' });
  await page.goto('/changes');
  const html = page.locator('html');
  await expect(html).toHaveClass('dark');
  await page.emulateMedia({ colorScheme: 'light' });
  await expect(html).toHaveClass('light');
  await page.getByRole('button', { name: 'Dark' }).click();
  await expect(html).toHaveClass('dark');
  await page.reload();
  await expect(page.getByRole('button', { name: 'Dark' })).toHaveAttribute('aria-pressed', 'true');
  await expect(html).toHaveClass('dark');
});

test('the theme is there before the UI has loaded', async ({ page }) => {
  await page.emulateMedia({ colorScheme: 'dark' });
  await page.route('**/assets/*.js', (route) => route.abort());
  await page.goto('/');
  await expect(page.locator('html')).toHaveClass('dark');
});

test('another page starts at its top, and Back goes to where one was', async ({ page }) => {
  await open(page, '/', { size: 'phone' });
  await page.evaluate(() => scrollTo(0, 600));
  await navigation(page).getByRole('link', { name: 'Workloads' }).click();
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Workloads');
  expect(await page.evaluate(() => scrollY)).toBe(0);
  await expect(page.locator('main')).toBeFocused();
  await page.goBack();
  await expect(page.getByRole('heading', { level: 1 })).toHaveText(/need attention/);
  await expect.poll(() => page.evaluate(() => scrollY)).toBeGreaterThan(300);
});

test('the first Tab offers to skip the navigation', async ({ page }) => {
  await open(page, '/changes');
  await page.keyboard.press('Tab');
  const skip = page.getByRole('link', { name: 'Skip to the page' });
  await expect(skip).toBeFocused();
  await expect(skip).toBeInViewport();
  await page.keyboard.press('Enter');
  await expect(page.locator('main')).toBeFocused();
  await expect(page).toHaveURL('/changes');
});

test('a key for one cluster has no clusters and no costs in the navigation, and the address says why', async ({ page }) => {
  await open(page, '/savings', { scenario: 'limited' });
  await expect(navigation(page).getByRole('link', { name: 'Clusters' })).toHaveCount(0);
  await expect(page.getByRole('link', { name: 'Costs' })).toHaveCount(0);
  await page.goto('/savings/costs');
  await expect(page.locator('main')).toContainText('They need a role for all clusters and namespaces');
});

test('the navigation stays when a page can not be loaded', async ({ page }) => {
  await open(page, '/changes');
  await page.route('**/assets/Policies-*.js', (route) => route.abort());
  await navigation(page).getByRole('link', { name: 'Policies' }).click();
  await expect(page.getByRole('alert')).toContainText('loading the page again gets the new version');
  await expect(page.getByRole('button', { name: 'Reload' })).toBeVisible();
  await navigation(page).getByRole('link', { name: 'Savings' }).click();
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Savings');
});
