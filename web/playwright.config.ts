import { defineConfig } from "@playwright/test";

const ci = Boolean(process.env.CI);

// Runs against a stack that is already up (`docker compose up --build`), as in the smoke
// CI job. No `projects` list: Playwright's default browser is Chromium, which `make e2e`
// installs (headless only). Stage 9 can add other browsers.
export default defineConfig({
  testDir: "e2e",
  forbidOnly: ci,
  retries: ci ? 1 : 0,
  // The HTML report gives the CI job's failure artifact (web/playwright-report).
  reporter: ci ? [["dot"], ["html", { open: "never" }]] : "list",
  use: {
    baseURL: process.env.E2E_BASE_URL ?? "http://127.0.0.1:8090",
    // CI retries once, so its HTML report holds the trace of the failure. The trace contains
    // a session token, but only of the throwaway CI database.
    trace: "on-first-retry",
  },
});
