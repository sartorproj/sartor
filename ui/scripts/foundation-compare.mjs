import fs from 'fs';
import { chromium } from '@playwright/test';

const PAGES = {
  home: '/',
  clusters: '/clusters',
  cluster: '/clusters/prod-west',
  'new-cluster': '/new-cluster',
  workloads: '/workloads',
  workload: '/clusters/prod-east/namespaces/shop/workloads/Deployment/checkout-api',
  changes: '/changes',
  change: '/changes/chg_4',
  approval: '/changes/chg_26',
  policies: '/policies',
  'new-policy': '/new-policy',
  policy: '/policies/production-guardrails',
  savings: '/savings',
  costs: '/savings/costs',
  'node-blockers': '/node-blockers',
  nodes: '/node-blockers/nodes',
  alerts: '/alerts',
  alert: '/alerts/alr_0',
  incidents: '/incidents',
  integrations: '/integrations',
  integration: '/integrations/kargo',
  'alert-routes': '/integrations/routes',
  access: '/access',
  'access-rule': '/access/shop-operators',
  people: '/people',
  groups: '/groups',
  audit: '/audit',
  'personal-tokens': '/personal-tokens',
  settings: '/settings',
  generator: '/generator',
  'sign-in': '/sign-in',
  overrides: '/overrides',
  'fit-profiles': '/fitprofiles',
  'not-followed': '/workloads/not-followed',
};

const SCENARIOS = {
  approval: 'person',
  people: 'person',
  groups: 'person',
  'personal-tokens': 'person',
  'sign-in': 'signedout',
  'new-access-rule': 'person',
};

const OUT = process.env.OUT ?? '/opt/cursor/artifacts/ux-foundation';
const PREFIX = process.env.PREFIX ?? 'after';
const BASE = process.env.BASE ?? 'http://localhost:4173';
const NOW = '2026-12-30T14:00:00Z';

fs.mkdirSync(OUT, { recursive: true });

const browser = await chromium.launch();
for (const theme of ['light', 'dark']) {
  for (const collapsed of [false, true]) {
    const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, reducedMotion: 'reduce' });
    await context.addCookies([{ name: 'sartor-mock', value: 'full', url: BASE }]);
    await context.addInitScript(({ theme, collapsed }) => {
      localStorage.setItem('sartor-ui-theme', theme);
      localStorage.setItem('sartor-ui-sidebar-collapsed', collapsed ? '1' : '0');
      document.documentElement.classList.toggle('dark', theme === 'dark');
      document.documentElement.classList.toggle('light', theme !== 'dark');
      document.documentElement.dataset.sidebar = collapsed ? 'collapsed' : 'expanded';
    }, { theme, collapsed });
    const page = await context.newPage();
    await page.clock.setFixedTime(NOW);
    for (const [name, path] of Object.entries(PAGES)) {
      const scenario = SCENARIOS[name] ?? 'full';
      await context.addCookies([{ name: 'sartor-mock', value: scenario, url: BASE }]);
      await page.goto(`${BASE}${path}`, { waitUntil: 'networkidle' });
      await page.evaluate(() => document.fonts.ready);
      const file = `${OUT}/${PREFIX}-${name}-${theme}${collapsed ? '-collapsed' : ''}.png`;
      await page.screenshot({ path: file, fullPage: false });
      console.log(file);
    }
    if (collapsed) {
      await page.goto(`${BASE}/settings`, { waitUntil: 'networkidle' });
      await page.evaluate(() => document.fonts.ready);
      await page.getByRole('navigation', { name: 'Sidebar' }).screenshot({ path: `${OUT}/${PREFIX}-sidebar-collapsed-${theme}.png` });
      await page.screenshot({ path: `${OUT}/${PREFIX}-settings-${theme}-collapsed.png`, fullPage: false });
    }
    await context.close();
  }
}
await browser.close();