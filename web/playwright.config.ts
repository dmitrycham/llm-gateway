import { defineConfig } from "@playwright/test";

const ci = Boolean(process.env.CI);

// Runs against a stack that is already up (`docker compose up --build`), as in the smoke
// CI job. No browser projects yet: the placeholder test uses the `request` fixture only,
// so no browser download is needed. Stage 9 adds browsers with the widget tests.
export default defineConfig({
  testDir: "e2e",
  forbidOnly: ci,
  retries: ci ? 1 : 0,
  // The HTML report gives the CI job's failure artifact (web/playwright-report).
  reporter: ci ? [["dot"], ["html", { open: "never" }]] : "list",
  use: {
    baseURL: process.env.E2E_BASE_URL ?? "http://127.0.0.1:8090",
  },
});
