import { expect, test } from '@playwright/test';
import { open, problems, SIZES, type Theme } from './open';

const PAGE = '/dev/components';

for (const theme of ['light', 'dark'] as Theme[]) {
  for (const size of Object.keys(SIZES) as Array<keyof typeof SIZES>) {
    test(`all components, ${size}, ${theme}`, async ({ page }) => {
      await open(page, PAGE, { theme, size });
      await expect.soft(page).toHaveScreenshot(`components-${size}-${theme}.png`, { fullPage: true });
      expect.soft(await problems(page)).toEqual([]);
      expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBeLessThanOrEqual(0);
    });
  }
}

test('a mark of the timeline opens with the keyboard, and Esc gives the focus back', async ({ page }) => {
  await open(page, PAGE);
  const mark = page.getByRole('group', { name: 'Pods' }).getByRole('button');
  await expect(mark).toHaveText('Out of memory, 3×');
  await mark.focus();
  await page.keyboard.press('Enter');
  const popover = page.getByRole('dialog', { name: 'Out of memory, 3×' });
  await expect(popover.getByRole('listitem')).toHaveCount(3);
  expect(await problems(page)).toEqual([]);
  await page.keyboard.press('Escape');
  await expect(popover).toBeHidden();
  await expect(mark).toBeFocused();
});

test('events that fit side by side on a wide screen become one mark on a phone', async ({ page }) => {
  await open(page, PAGE);
  const marks = page.getByRole('group', { name: 'Scaling' }).getByRole('button');
  await expect(marks).toHaveCount(3);
  await page.setViewportSize(SIZES.phone);
  await expect(marks).toHaveCount(1);
  await expect(marks).toHaveText('3 events');
});

test('a dialog keeps the focus inside, is named, and closes with Esc', async ({ page }) => {
  await open(page, PAGE);
  const trigger = page.getByRole('button', { name: 'Open a dialog' });
  await trigger.click();
  const dialog = page.getByRole('dialog', { name: 'Mute this alert for 1 hour?' });
  await expect(dialog).toBeVisible();
  for (let i = 0; i < 6; i++) {
    await page.keyboard.press('Tab');
    expect(await dialog.evaluate((d) => d.contains(document.activeElement))).toBe(true);
  }
  expect(await problems(page)).toEqual([]);
  await page.keyboard.press('Escape');
  await expect(trigger).toBeFocused();
});

test('a tooltip shows for the keyboard too', async ({ page }) => {
  await open(page, PAGE);
  await page.getByRole('button', { name: 'Not possible now' }).scrollIntoViewIfNeeded();
  await page.getByRole('button', { name: 'Delete' }).focus();
  await page.keyboard.press('Tab');
  await expect(page.getByRole('tooltip')).toHaveText('Adds a cluster to this server');
});

test.describe('with a finger', () => {
  test.use({ hasTouch: true, isMobile: true });
  test('buttons and marks are large enough', async ({ page }) => {
    await open(page, PAGE, { size: 'phone' });
    for (const target of [page.getByRole('button', { name: 'Main action' }), page.getByRole('group', { name: 'Alerts' }).getByRole('button'), page.getByRole('link', { name: 'Usage' })]) {
      expect((await target.boundingBox())!.height).toBeGreaterThanOrEqual(43.9);
    }
  });
});
