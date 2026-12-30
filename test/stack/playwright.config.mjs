import { defineConfig, devices } from '@playwright/test';
import { hosts } from './containers.mjs';

const alone = process.env.EDITY_STACK_ALONE === '1';

// `mise run stack:test` starts what these tests need and says where it is.
export default defineConfig({
  testDir: './tests',
  outputDir: './results',
  fullyParallel: true,
  forbidOnly: !!process.env.CI,
  // No retry: a test that passes the second time found something too.
  ...(alone ? { grep: /@alone/, workers: 1 } : { grepInvert: /@alone/, workers: 6 }),
  timeout: 90_000,
  expect: { timeout: 15_000 },
  reporter: [['list', { printSteps: false }]],
  use: {
    baseURL: `https://${hosts.site}`,
    proxy: { server: process.env.EDITY_STACK_PROXY },
    // The stack's certificates are throwaways.
    ignoreHTTPSErrors: true,
    locale: 'en-US',
    navigationTimeout: 30_000,
    screenshot: 'only-on-failure',
  },
  projects: [
    { name: 'chromium', use: devices['Desktop Chrome'] },
    { name: 'firefox', use: devices['Desktop Firefox'] },
    { name: 'webkit', use: devices['Desktop Safari'] },
    { name: 'iphone', use: devices['iPhone 13'] },
  ],
});
