import { once } from "node:events";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { expect, type Locator, type Page, test } from "@playwright/test";
import {
  createSite,
  deleteWorkspace,
  llmProvider,
  newSite,
  type Site,
  uploadDocument,
  waitForIndexing,
} from "./stack.ts";

// The chat widget in Chromium against the running Compose stack: upload, index, question,
// answer with its source. It needs the mock provider, which answers "Mock answer: " and then
// the sources and the question, so the answer cites [S1] and holds the text of the document.

const ci = Boolean(process.env.CI);

// HTML in the title: the widget must show it as text.
const title = "Return policy <img src=x onerror=alert(1)>";
const content = "A product can be returned within 30 days of the purchase with the receipt.";
const question = "How many days do I have to return a product?";
const unavailable = "The answer is not available right now.";

// The conversation, its answers and the list of the sources of one page or frame.
function widget(root: Pick<Page, "getByRole" | "getByLabel">) {
  const log = root.getByRole("log");
  return {
    log,
    input: root.getByLabel("Your question"),
    send: root.getByRole("button", { name: "Send" }),
    retry: log.getByRole("button", { name: "Try again" }),
    answer: log.getByText(/^Mock answer: /),
    sources: log.getByRole("listitem"),
  };
}

async function expectAnswerWithSource(answer: Locator, sources: Locator): Promise<void> {
  await expect(answer).toContainText("30 days");
  await expect(answer).toContainText("[S1]");
  await expect(sources).toHaveText([`[S1] ${title}`]);
}

test.describe("chat widget", () => {
  let site: Site | undefined;
  let server: Server | undefined;
  let port = 0;

  test.beforeAll(async () => {
    test.setTimeout(120_000);
    const provider = await llmProvider();
    if (provider !== "mock") {
      const reason = `the widget tests need LLM_PROVIDER=mock, the gateway runs with "${provider}"`;
      if (ci) throw new Error(reason);
      test.skip(true, reason);
    }

    const baseURL = test.info().project.use.baseURL;
    const ids = newSite();
    // The host page: every path has one frame with the widget.
    server = createServer((_request, response) => {
      const src = new URL(`/embed/${ids.siteKey}`, baseURL).href;
      response.setHeader("Content-Type", "text/html; charset=utf-8");
      response.end(
        `<!doctype html><title>Host page</title><iframe src="${src}" title="Chat" width="400" height="600"></iframe>`,
      );
    });
    server.listen(0, "127.0.0.1");
    await once(server, "listening");
    port = (server.address() as AddressInfo).port;

    site = ids;
    await createSite(site, [`http://localhost:${port}`]);
    const { jobId } = await uploadDocument(site.workspaceId, title, content);
    await waitForIndexing(jobId);
  });

  test.afterAll(async () => {
    server?.closeAllConnections();
    server?.close();
    if (site) await deleteWorkspace(site.workspaceId);
  });

  test("answers a question and names its source", async ({ page }) => {
    const pageErrors: Error[] = [];
    const policyMessages: string[] = [];
    page.on("pageerror", (error) => pageErrors.push(error));
    page.on("console", (message) => {
      const text = `${message.text()} ${message.location().url}`;
      if (text.includes("Content Security Policy") && !text.includes("/favicon.ico")) {
        policyMessages.push(text);
      }
    });
    await page.goto(`/embed/${site?.siteKey}`);
    const { log, input, send, answer, sources } = widget(page);

    await input.fill(question);
    await send.click();

    await expect(log.getByText(question, { exact: true })).toBeVisible();
    await expectAnswerWithSource(answer, sources);
    await expect(log.getByText("Sources", { exact: true })).toBeVisible();
    // The question, then the answer, then its sources.
    await expect(log).toHaveText(/^How many days .*Mock answer: .*Sources\s*\[S1\] Return policy/s);
    await expect(send).toBeEnabled();
    await expect(input).toHaveValue("");
    expect(pageErrors).toEqual([]);
    expect(policyMessages).toEqual([]);
  });

  test("shows HTML in a question and in a title as text", async ({ page }) => {
    const dialogs: string[] = [];
    page.on("dialog", async (dialog) => {
      dialogs.push(dialog.message());
      await dialog.dismiss();
    });
    await page.goto(`/embed/${site?.siteKey}`);
    const { log, input, answer, sources } = widget(page);
    const html = "What is <b>bold</b><img src=x onerror=alert(1)>?";

    await input.fill(html);
    await input.press("Enter");

    await expect(log.getByText(html, { exact: true })).toBeVisible();
    await expect(sources).toHaveText([`[S1] ${title}`]);
    // The mock repeats the title and the question in its answer.
    await expect(answer).toContainText(title);
    await expect(answer).toContainText(html);
    await expect(page.locator("img, b")).toHaveCount(0);
    expect(dialogs).toEqual([]);
  });

  test("gets the stored answer when it tries again after a lost one", async ({ page }) => {
    const requests: { key: string | undefined; body: string | null }[] = [];
    const answers: { status: number; messageId: unknown }[] = [];
    await page.route("**/api/v1/sessions/*/messages", async (route) => {
      const request = route.request();
      requests.push({ key: request.headers()["idempotency-key"], body: request.postData() });
      const response = await route.fetch();
      const body = (await response.json()) as { message_id?: unknown };
      answers.push({ status: response.status(), messageId: body.message_id });
      // go-api has answered; the first answer does not reach the browser.
      if (requests.length === 1) await route.abort();
      else await route.fulfill({ response });
    });
    await page.goto(`/embed/${site?.siteKey}`);
    const { log, input, send, retry, answer, sources } = widget(page);

    await input.fill(question);
    await send.click();

    await expect(log.getByText(unavailable)).toBeVisible();
    await expect(answer).toHaveCount(0);
    await retry.click();

    await expectAnswerWithSource(answer, sources);
    await expect(log.getByText(unavailable)).toHaveCount(0);
    await expect(retry).toHaveCount(0);
    await expect(log.getByText(question, { exact: true })).toHaveCount(1);
    await expect(answer).toHaveCount(1);

    expect(requests).toHaveLength(2);
    expect(requests[0].key).toMatch(
      /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/,
    );
    expect(requests[1]).toEqual(requests[0]);
    expect(answers.map((a) => a.status)).toEqual([200, 200]);
    expect(answers[0].messageId).toEqual(expect.any(String));
    expect(answers[1].messageId).toBe(answers[0].messageId);
  });

  test("says to wait when go-api limits the requests", async ({ page }) => {
    let requests = 0;
    // Every request is answered here: the test creates no session, which would count against the limit.
    await page.route("**/api/v1/sites/*/sessions", async (route) => {
      requests += 1;
      await route.fulfill({
        status: 429,
        headers: { "Retry-After": "12" },
        json: {
          error: { code: "rate_limited", retryable: true },
          request_id: "00000000-0000-4000-8000-000000000000",
        },
      });
    });
    await page.goto(`/embed/${site?.siteKey}`);
    const { log, input, send, retry, answer } = widget(page);
    const limited = log.getByText("Too many questions. Please wait a moment.");

    await input.fill(question);
    await send.click();

    await expect(limited).toBeVisible();
    await expect(log.getByText(unavailable)).toHaveCount(0);
    await expect(answer).toHaveCount(0);
    await retry.click();

    await expect.poll(() => requests).toBe(2);
    await expect(limited).toBeVisible();
    await expect(log.getByText(question, { exact: true })).toHaveCount(1);
  });

  test("works in a frame on an allowed origin", async ({ page }) => {
    await page.goto(`http://localhost:${port}/`);
    const { input, send, answer, sources } = widget(page.frameLocator("iframe"));

    await input.fill(question);
    await send.click();

    await expectAnswerWithSource(answer, sources);
  });

  test("is not shown in a frame on another origin", async ({ page, request }) => {
    // The page itself is there, so only its policy can keep it out of the frame.
    const embed = await request.get(`/embed/${site?.siteKey}`);
    expect(embed.status()).toBe(200);
    expect(embed.headers()["content-security-policy"]).toMatch(
      new RegExp(`frame-ancestors http://localhost:${port}$`),
    );

    // The same server under another name, which is another origin.
    await page.goto(`http://127.0.0.1:${port}/`);

    // First the frame has to finish: before that, it does not show the widget either.
    // Chromium puts its own error page into a frame that the policy blocks.
    await expect
      .poll(() => page.frames().map((frame) => frame.url()))
      .toContain("chrome-error://chromewebdata/");
    await expect(page.frameLocator("iframe").getByLabel("Your question")).toHaveCount(0);
  });
});
