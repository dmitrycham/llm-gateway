import { randomUUID } from "node:crypto";
import { once } from "node:events";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { expect, test } from "@playwright/test";
import { adminUIOrigin, createAdmin, createWorkspace, deleteWorkspace } from "./stack.ts";

// The CORS headers of the admin API in Chromium against the running Compose stack: only a browser
// proves them. It needs a stack started with GO_API_ADMIN_UI_ORIGIN=http://localhost:8099 (the
// root README). Every page and go-api are on localhost, so they are the same site.

const ci = Boolean(process.env.CI);

async function serveEmptyPage(port: number): Promise<Server> {
  const server = createServer((_request, response) => {
    response.setHeader("Content-Type", "text/html; charset=utf-8");
    response.end("<!doctype html><title>Admin UI</title>");
  });
  server.listen(port, "127.0.0.1");
  // Rejects on an "error" event, such as a port that is taken.
  await once(server, "listening");
  return server;
}

function apiURL(): string {
  const url = new URL(test.info().project.use.baseURL ?? "");
  url.hostname = "localhost";
  return url.origin;
}

test.describe("admin API from another origin", () => {
  let workspaceId: string | undefined;
  let adminOrigin = "";
  let password = "";
  const email = `e2e-${randomUUID()}@example.org`;
  const servers: Server[] = [];
  let otherOrigin = "";

  test.beforeAll(async () => {
    test.setTimeout(120_000);
    adminOrigin = await adminUIOrigin();
    if (adminOrigin === "") {
      const reason = "the admin tests need a stack with GO_API_ADMIN_UI_ORIGIN";
      if (ci) throw new Error(reason);
      test.skip(true, reason);
    }

    servers.push(await serveEmptyPage(Number(new URL(adminOrigin).port || 80)));
    const other = await serveEmptyPage(0);
    servers.push(other);
    otherOrigin = `http://localhost:${(other.address() as AddressInfo).port}`;

    workspaceId = randomUUID();
    await createWorkspace(workspaceId);
    password = await createAdmin(email, workspaceId);
  });

  test.afterAll(async () => {
    for (const server of servers) {
      server.closeAllConnections();
      server.close();
    }
    if (workspaceId) await deleteWorkspace(workspaceId);
  });

  test("the admin UI logs in, sends its headers and logs out", async ({ page }) => {
    await page.goto(`${adminOrigin}/`);

    // The tokens stay in the page: only statuses and booleans come back to the assertion.
    const result = await page.evaluate(
      async ({ api, email, password, workspaceId }) => {
        const call = (path: string, init: RequestInit = {}) =>
          fetch(`${api}${path}`, { ...init, credentials: "include" });

        const login = await call("/api/v1/auth/login", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ email, password }),
        });
        const csrfToken: unknown = (await login.json()).csrf_token;
        const session = await call("/api/v1/auth/session");
        const sessionToken: unknown = (await session.json()).csrf_token;

        // No file: go-api refuses the form, so nothing is stored. It gets that far only when the
        // preflight has allowed both headers.
        const form = new FormData();
        form.append("title", "CORS test");
        const upload = await call(`/api/v1/workspaces/${workspaceId}/documents`, {
          method: "POST",
          headers: {
            "X-CSRF-Token": String(csrfToken),
            "Idempotency-Key": crypto.randomUUID(),
          },
          body: form,
        });
        const uploadCode: unknown = (await upload.json()).error?.code;

        const logout = await call("/api/v1/auth/logout", {
          method: "POST",
          headers: { "X-CSRF-Token": String(csrfToken) },
        });
        const after = await call("/api/v1/auth/session");

        return {
          login: login.status,
          hasToken: typeof csrfToken === "string" && csrfToken !== "",
          hasRequestId: Boolean(login.headers.get("X-Request-ID")),
          session: session.status,
          sameToken: sessionToken === csrfToken,
          upload: upload.status,
          uploadCode,
          logout: logout.status,
          after: after.status,
        };
      },
      { api: apiURL(), email, password, workspaceId: workspaceId ?? "" },
    );

    expect(result).toEqual({
      login: 200,
      hasToken: true,
      hasRequestId: true,
      session: 200,
      sameToken: true,
      upload: 422,
      uploadCode: "validation_failed",
      logout: 204,
      after: 401,
    });
  });

  test("a page on another origin gets no answer", async ({ page }) => {
    await page.goto(`${otherOrigin}/`);

    const errors = await page.evaluate(
      async ({ api, email, password }) => {
        const failure = (path: string, init: RequestInit = {}) =>
          fetch(`${api}${path}`, { ...init, credentials: "include" }).then(
            (response) => `answered ${response.status}`,
            (error: Error) => error.name,
          );
        return {
          // Refused at the preflight.
          login: await failure("/api/v1/auth/login", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ email, password }),
          }),
          // No preflight: go-api answers, and the browser keeps the answer from the script.
          session: await failure("/api/v1/auth/session"),
        };
      },
      { api: apiURL(), email, password },
    );

    expect(errors).toEqual({ login: "TypeError", session: "TypeError" });
  });
});
