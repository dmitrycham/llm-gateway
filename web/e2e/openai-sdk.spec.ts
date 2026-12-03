import { expect, test } from "@playwright/test";
import OpenAI, { APIError, AuthenticationError, OpenAIError } from "openai";

// Contract test: the gateway must work with the official OpenAI Node SDK, not only with
// our own clients. Env vars are described in README "OpenAI SDK contract test".
const apiKey = process.env.GATEWAY_API_KEY;
const baseURL = process.env.GATEWAY_BASE_URL ?? "http://127.0.0.1:8080/v1";
const provider = process.env.GATEWAY_PROVIDER ?? "mock";
const ci = Boolean(process.env.CI);
const mock = provider === "mock";

const question = "ping";
// The mock echoes the last user message; Ollama answers are not deterministic.
const mockAnswer = `Mock answer: ${question}`;
const messages = [{ role: "user" as const, content: question }];

// maxRetries 0: an SDK retry must not hide a failed first call.
function client(key = apiKey): OpenAI {
  return new OpenAI({ baseURL, apiKey: key, maxRetries: 0 });
}

function expectUsage(usage: OpenAI.CompletionUsage | undefined): void {
  expect(usage).toBeDefined();
  expect(usage?.prompt_tokens).toEqual(expect.any(Number));
  expect(usage?.completion_tokens).toEqual(expect.any(Number));
  expect(usage?.total_tokens).toEqual(expect.any(Number));
}

test.describe("OpenAI SDK contract", () => {
  // Locally the test needs a running stack and a dev key, so it is opt-in. In CI a
  // missing key is a broken job, not a reason to skip: beforeAll fails instead.
  test.skip(!apiKey && !ci, "GATEWAY_API_KEY is not set");
  // The first Ollama call after idle loads the model and can take a minute.
  test.describe.configure({ timeout: provider === "ollama" ? 120_000 : 30_000 });

  test.beforeAll(() => {
    if (!apiKey) {
      throw new Error("GATEWAY_API_KEY is required when CI is set (make -s dev-key NAME=sdk)");
    }
    if (provider !== "mock" && provider !== "ollama") {
      throw new Error(`GATEWAY_PROVIDER must be "mock" or "ollama", got "${provider}"`);
    }
  });

  test("plain completion", async () => {
    const completion = await client().chat.completions.create({ model: "default-chat", messages });

    expect(completion.object).toBe("chat.completion");
    expect(completion.model).toBe("default-chat");
    expect(completion.choices).toHaveLength(1);
    const [choice] = completion.choices;
    expect(choice.message.role).toBe("assistant");
    expect(choice.message.content).toBeTruthy();
    expect(choice.finish_reason).toBe("stop");
    expectUsage(completion.usage);
    if (mock) {
      expect(choice.message.content).toBe(mockAnswer);
    }
  });

  test("stream that ends normally", async () => {
    const stream = client().chat.completions.stream({
      model: "default-chat",
      messages,
      stream_options: { include_usage: true },
    });
    const deltas: string[] = [];
    stream.on("content", (delta) => deltas.push(delta));

    const completion = await stream.finalChatCompletion();

    expect(completion.model).toBe("default-chat");
    const [choice] = completion.choices;
    expect(choice.finish_reason).toBe("stop");
    expect(choice.message.content).toBeTruthy();
    // The final answer is built from the deltas only: nothing lost or added on the way.
    expect(deltas.join("")).toBe(choice.message.content);
    // include_usage: the extra usage chunk after finish_reason must reach the SDK.
    expectUsage(completion.usage);
    if (mock) {
      expect(choice.message.content).toBe(mockAnswer);
      // The mock streams word by word, so a single delta would mean no real streaming.
      expect(deltas.length).toBeGreaterThan(1);
    }
  });

  test("stream broken by the provider is an error, not an answer", async () => {
    test.skip(!mock, "needs the mock-broken-stream model of the mock provider");

    const stream = client().chat.completions.stream({ model: "mock-broken-stream", messages });
    const deltas: string[] = [];
    stream.on("content", (delta) => deltas.push(delta));

    // The gateway just closes the stream (ADR-004): no finish_reason and no [DONE]. The
    // raw create({ stream: true }) iterator ends silently then, so the helper is the
    // SDK path that must notice the partial answer.
    const error = await stream.finalChatCompletion().then(
      () => undefined,
      (err: unknown) => err,
    );

    expect(error, "finalChatCompletion() must reject").toBeInstanceOf(OpenAIError);
    // Not an HTTP error: the stream started with 200 and broke after the first chunks.
    expect(error).not.toBeInstanceOf(APIError);
    expect((error as Error).message).toMatch(/missing finish_reason/);
    expect(deltas.length).toBeGreaterThan(0);
    const partial = deltas.join("");
    expect(mockAnswer.startsWith(partial)).toBe(true);
    expect(partial.length).toBeLessThan(mockAnswer.length);
    expect(stream.allChatCompletions()).toEqual([]);
  });

  test("invalid API key is rejected with 401", async () => {
    // Never issued, so the request fails on the key lookup (401), not on a missing header.
    const error = await client(`lgw_${"A".repeat(43)}`)
      .chat.completions.create({ model: "default-chat", messages })
      .then(
        () => undefined,
        (err: unknown) => err,
      );

    expect(error, "create() must reject").toBeInstanceOf(AuthenticationError);
    expect((error as AuthenticationError).status).toBe(401);
  });
});
