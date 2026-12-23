import { execFile } from "node:child_process";
import { randomBytes, randomUUID } from "node:crypto";
import { resolve } from "node:path";
import { expect } from "@playwright/test";

// Helpers for the Compose stack on this machine, the same steps as in scripts/smoke-test.sh.
// Every command is an argument list, never a shell string.

const root = resolve(import.meta.dirname, "../..");

// Runs `docker compose exec -T` in a service and returns its stdout.
function exec(service: string, command: string[], input = ""): Promise<string> {
  return new Promise((done, fail) => {
    const child = execFile(
      "docker",
      ["compose", "exec", "-T", service, ...command],
      { cwd: root, timeout: 30_000 },
      (error, stdout, stderr) => {
        if (error) {
          fail(new Error(`docker compose exec ${service} failed: ${stderr || error.code}`));
        } else {
          done(stdout);
        }
      },
    );
    // A command that exits without reading its input gives EPIPE; the callback has the error.
    child.stdin?.on("error", () => {});
    child.stdin?.end(input);
  });
}

// Runs SQL as the superuser, whom RLS does not bind. Prints the rows alone, columns separated
// by "|". Values go in as psql variables (:'name'), never into the SQL text.
function sql(statements: string, variables: Record<string, string>): Promise<string> {
  const args = Object.entries(variables).flatMap(([name, value]) => ["-v", `${name}=${value}`]);
  // $POSTGRES_* and $@ expand inside the container.
  const script = 'exec psql -v ON_ERROR_STOP=1 -qAt -U "$POSTGRES_USER" -d "$POSTGRES_DB" "$@"';
  return exec("postgres", ["sh", "-c", script, "psql", ...args], statements);
}

export async function llmProvider(): Promise<string> {
  return (await exec("gateway", ["printenv", "LLM_PROVIDER"])).trim().toLowerCase();
}

// The origin of the admin UI that the running go-api allows, or "".
export async function adminUIOrigin(): Promise<string> {
  return (await exec("go-api", ["printenv", "GO_API_ADMIN_UI_ORIGIN"])).trim();
}

export async function createWorkspace(workspaceId: string): Promise<void> {
  await sql("INSERT INTO app.workspaces (id, name) VALUES (:'workspace', 'Admin E2E test');\n", {
    workspace: workspaceId,
  });
}

// Creates an owner of the workspace and returns the password, the only thing on stdout.
export async function createAdmin(email: string, workspaceId: string): Promise<string> {
  const output = await exec("go-api", [
    "go-api",
    "create-admin",
    "--email",
    email,
    "--workspace-id",
    workspaceId,
  ]);
  return output.trim();
}

export interface Site {
  workspaceId: string;
  siteKey: string;
}

// IDs for a new site. Nothing is written yet, so the caller can delete them also when
// createSite fails half way.
export function newSite(): Site {
  return { workspaceId: randomUUID(), siteKey: `e2e-${randomBytes(8).toString("hex")}` };
}

export async function createSite(site: Site, allowedOrigins: string[]): Promise<void> {
  await sql(
    `BEGIN;
INSERT INTO app.workspaces (id, name) VALUES (:'workspace', 'Widget E2E test');
INSERT INTO app.sites (id, workspace_id, site_key, allowed_origins)
VALUES (:'site', :'workspace', :'site_key',
        ARRAY(SELECT json_array_elements_text(:'origins'::json)));
COMMIT;
`,
    {
      workspace: site.workspaceId,
      site: randomUUID(),
      site_key: site.siteKey,
      origins: JSON.stringify(allowedOrigins),
    },
  );
}

// Runs inside the ai-service container, which has the token in its environment, so the token
// is in no argument, no output and no error text.
const uploadProgram = `
import os, sys, uuid

import httpx

workspace_id, title, content = sys.argv[1:]
response = httpx.post(
    "http://127.0.0.1:8000/internal/v1/workspaces/%s/documents" % workspace_id,
    headers={
        "Authorization": "Bearer " + os.environ["AI_SERVICE_INTERNAL_API_TOKEN"],
        "X-Request-ID": str(uuid.uuid4()),
        "X-Request-Deadline-Ms": "10000",
    },
    data={"title": title},
    files={"file": ("e2e.md", content.encode(), "text/markdown")},
    timeout=15,
)
if response.status_code != 202:
    sys.exit("status %d: %s" % (response.status_code, response.text))
body = response.json()
print(body["document_id"], body["job_id"])
`;

export async function uploadDocument(
  workspaceId: string,
  title: string,
  content: string,
): Promise<{ documentId: string; jobId: string }> {
  const output = await exec("ai-service", [
    "python",
    "-c",
    uploadProgram,
    workspaceId,
    title,
    content,
  ]);
  const [documentId, jobId] = output.trim().split(" ");
  return { documentId, jobId };
}

export async function waitForIndexing(jobId: string): Promise<void> {
  let row = "";
  await expect
    .poll(
      async () => {
        const output = await sql(
          "SELECT status, coalesce(error_code, '') FROM ai.ingestion_jobs WHERE id = :'job';",
          { job: jobId },
        );
        row = output.trim();
        return row.split("|")[0];
      },
      { message: "the indexing job did not end", timeout: 60_000 },
    )
    // Also failed and dead: they are an error at once, not after the timeout.
    .toMatch(/^(completed|failed|dead)$/);
  expect(row, "status|error_code of the indexing job").toBe("completed|");
}

const uuidPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

// Deletes the files and rows of the workspace. The gateway.* rows stay: audit events refer to
// them. Every step runs, also after an earlier one failed.
export async function deleteWorkspace(workspaceId: string): Promise<void> {
  // The guard of the rm below: an empty ID would delete the files of every workspace.
  if (!uuidPattern.test(workspaceId)) {
    throw new Error(`refusing to delete the workspace "${workspaceId}": not a UUID`);
  }
  const steps = [
    () => exec("ai-service", ["rm", "-rf", `/data/documents/workspaces/${workspaceId}`]),
    () =>
      sql(
        `BEGIN;
DELETE FROM ai.ingestion_jobs WHERE workspace_id = :'workspace';
UPDATE ai.documents SET active_version_id = NULL WHERE workspace_id = :'workspace';
DELETE FROM ai.chunk_embeddings WHERE workspace_id = :'workspace';
DELETE FROM ai.chunks WHERE workspace_id = :'workspace';
DELETE FROM ai.document_versions WHERE workspace_id = :'workspace';
DELETE FROM ai.documents WHERE workspace_id = :'workspace';
COMMIT;
`,
        { workspace: workspaceId },
      ),
    // The messages go with their guest session, and the memberships and sessions of an
    // administrator with the user (ON DELETE CASCADE).
    () =>
      sql(
        `BEGIN;
DELETE FROM app.visitor_sessions WHERE workspace_id = :'workspace';
DELETE FROM app.sites WHERE workspace_id = :'workspace';
DELETE FROM app.users
WHERE id IN (SELECT user_id FROM app.workspace_members WHERE workspace_id = :'workspace');
DELETE FROM app.workspaces WHERE id = :'workspace';
COMMIT;
`,
        { workspace: workspaceId },
      ),
  ];
  const errors: unknown[] = [];
  for (const step of steps) {
    await step().catch((error: unknown) => errors.push(error));
  }
  if (errors.length > 0) {
    throw new AggregateError(errors, `could not delete the workspace ${workspaceId}`);
  }
}
