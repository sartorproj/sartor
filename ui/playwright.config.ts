import { defineConfig } from '@playwright/test';

export const NOW = '2026-12-30T14:00:00Z';

/** Pictures differ between systems, so they are only compared in the container of `scripts/e2e.sh` and CI. */
export default defineConfig({
  testDir: 'e2e',
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  retries: 0,
  reporter: process.env.CI ? [['github'], ['list'], ['html', { open: 'never' }]] : [['line'], ['html', { open: 'never' }]],
  ignoreSnapshots: !process.env.COMPARE_PICTURES,
  snapshotPathTemplate: 'e2e/pictures/{arg}{ext}',
  expect: { toHaveScreenshot: { animations: 'disabled', maxDiffPixels: 60 } },
  use: {
    baseURL: 'http://localhost:4173',
    locale: 'en-GB',
    timezoneId: 'UTC',
    contextOptions: { reducedMotion: 'reduce' },
  },
  webServer: {
    command: 'node node_modules/vite/bin/vite.js preview --mode mock --port 4173 --strictPort',
    url: 'http://localhost:4173',
    env: { MOCK_NOW: NOW },
    reuseExistingServer: false,
  },
});
