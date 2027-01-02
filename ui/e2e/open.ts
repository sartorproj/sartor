import AxeBuilder from '@axe-core/playwright';
import { expect, type Page } from '@playwright/test';
import { NOW } from '../playwright.config';
import type { ScenarioName } from '../src/mocks/scenarios';

export type Theme = 'dark' | 'light';

/** Phones show less at once; the wide size fits most laptops. */
export const SIZES = { wide: { width: 1440, height: 1000 }, phone: { width: 390, height: 844 } } as const;

export interface View {
  theme?: Theme;
  size?: keyof typeof SIZES;
  scenario?: ScenarioName;
}

/** Opens a page as it is for someone with these settings, and waits until all is there. */
export async function open(page: Page, path: string, { theme = 'light', size = 'wide', scenario = 'full' }: View = {}) {
  await page.setViewportSize(SIZES[size]);
  await page.clock.setFixedTime(NOW);
  await page.context().addCookies([{ name: 'sartor-mock', value: scenario, url: 'http://localhost:4173' }]);
  await page.addInitScript((value) => localStorage.setItem('sartor-ui-theme', value), theme);
  await page.goto(path, { waitUntil: 'networkidle' });
  await page.evaluate(() => document.fonts.ready);
  await expect(page.locator('html')).toHaveClass(new RegExp(theme));
}

/** The navigation that frames the page on this viewport. */
export function appNavigation(page: Page) {
  const { width } = page.viewportSize() ?? { width: 1440 };
  return page.getByRole('navigation', { name: width >= 1024 ? 'Sidebar' : 'Main' });
}

/** The part of the screen beside the navigation, which has its own picture: a new entry there would change all others. */
export async function besideNavigation(page: Page) {
  const { width, height } = page.viewportSize()!;
  const navigation = appNavigation(page);
  // The page for signing in has none.
  if ((await navigation.count()) === 0) return {};
  const nav = (await navigation.boundingBox())!;
  const below = nav.y > 0;
  const x = below ? 0 : nav.width;
  return { clip: { x, y: 0, width: width - x, height: below ? nav.y : height } };
}

/** What axe finds, short enough to be read in the log of CI. */
export async function problems(page: Page): Promise<string[]> {
  const { violations } = await new AxeBuilder({ page }).analyze();
  return violations.flatMap((v) => v.nodes.map((n) => `${v.id}: ${n.target.join(' ')} ${n.html.slice(0, 160)}`));
}
