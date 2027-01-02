import { chromium } from '@playwright/test';

const PAGES = {
  home: '/',
  clusters: '/clusters',
  cluster: '/clusters/prod-west',
  workloads: '/workloads',
  workload: '/clusters/prod-east/namespaces/shop/workloads/Deployment/checkout-api',
  changes: '/changes',
  policies: '/policies',
  savings: '/savings',
  nodes: '/node-blockers/nodes',
  alerts: '/alerts',
  integrations: '/integrations',
  settings: '/settings',
};

const OUT = process.env.OUT ?? '/cursor/stores/bc-1b8304ab-568a-5b24-8be8-d7e61c86b32d/media/ux-foundation';
const PREFIX = process.env.PREFIX ?? 'after';
const BASE = process.env.BASE ?? 'http://localhost:4173';
const NOW = '2026-12-30T14:00:00Z';

import fs from 'fs';
fs.mkdirSync(OUT, { recursive: true });

const b = await chromium.launch({ executablePath: '/usr/local/bin/google-chrome' });
for (const theme of ['light', 'dark']) {
  for (const collapsed of [false, true]) {
    if (collapsed && theme === 'dark' && PREFIX === 'before') continue;
    const ctx = await b.newContext({ viewport: { width: 1440, height: 1000 }, reducedMotion: 'reduce' });
    await ctx.addCookies([{ name: 'sartor-mock', value: 'full', url: BASE.replace(/:\d+$/, ':4173') }]);
    await ctx.addInitScript(({ theme, collapsed }) => {
      localStorage.setItem('sartor-ui-theme', theme);
      localStorage.setItem('sartor-ui-sidebar-collapsed', collapsed ? '1' : '0');
      document.documentElement.classList.toggle('dark', theme === 'dark');
      document.documentElement.classList.toggle('light', theme !== 'dark');
      document.documentElement.dataset.sidebar = collapsed ? 'collapsed' : 'expanded';
    }, { theme, collapsed });
    const page = await ctx.newPage();
    await page.clock.setFixedTime(NOW);
    for (const [name, path] of Object.entries(PAGES)) {
      await page.goto(`${BASE}${path}`, { waitUntil: 'networkidle' });
      await page.evaluate(() => document.fonts.ready);
      const nav = page.getByRole('navigation', { name: 'Sidebar' });
      const clip =
        (await nav.count()) > 0
          ? await (async () => {
              const box = await nav.boundingBox();
              return { x: box.width, y: 0, width: 1440 - box.width, height: 1000 };
            })()
          : undefined;
      const file = `${OUT}/${PREFIX}-${name}-${theme}${collapsed ? '-collapsed' : ''}.png`;
      await page.screenshot({ path: file, clip });
      console.log(file);
    }
    if (collapsed) {
      await page.goto(`${BASE}/changes`, { waitUntil: 'networkidle' });
      await page.evaluate(() => document.fonts.ready);
      await page.getByRole('navigation', { name: 'Sidebar' }).screenshot({ path: `${OUT}/${PREFIX}-sidebar-collapsed-${theme}.png` });
    }
    await ctx.close();
  }
}
await b.close();