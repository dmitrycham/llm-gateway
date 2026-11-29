import { expect, test } from "@playwright/test";

// Placeholder until the widget exists (Stage 9): proves the E2E runner reaches go-api.
test("go-api liveness answers with a request ID", async ({ request }) => {
  const response = await request.get("/health/live");

  expect(response.status()).toBe(200);
  expect(await response.json()).toEqual({ status: "ok" });
  expect(response.headers()["x-request-id"]).toMatch(
    /^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[0-9a-f]{4}-[0-9a-f]{12}$/,
  );
});
