import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { AkashiClient } from "../dist/index.js";

// Exercise the package entry point under native ESM, without Vitest transforms.
test("trace scopes bindings to the current Git project and respects explicit projects", async (t) => {
  const base = mkdtempSync(join(tmpdir(), "akashi-sdk-"));
  const previous = process.cwd();
  t.after(() => {
    process.chdir(previous);
    rmSync(base, { recursive: true, force: true });
  });
  const traces = [];
  t.mock.method(globalThis, "fetch", async (url, request) => {
    if (String(url).endsWith("/v1/trace")) {
      traces.push(JSON.parse(request.body));
      return Response.json({ data: { decision_id: "id", run_id: "run" } });
    }
    return Response.json({ data: {
      token: "stub", expires_at: new Date(Date.now() + 3600000).toISOString(),
    } });
  });
  const client = new AkashiClient({
    baseUrl: "http://localhost", agentId: "tester", apiKey: "stub", maxRetries: 0,
  });
  const bindings = [{ parameter: "engine", value: "postgres" }];
  const input = { decisionType: "database", outcome: "Use PostgreSQL", confidence: 0.9, bindings };
  for (const project of ["catalog", "search"]) {
    const dir = join(base, project);
    execFileSync("git", ["init", "--quiet", dir]);
    process.chdir(dir);
    execFileSync("git", ["remote", "add", "origin", `git@example.invalid:org/${project}.git`]);
    await client.trace(input);
    assert.equal(traces.at(-1).context.project, project);
    assert.deepEqual(traces.at(-1).decision.bindings, bindings);
  }
  await client.trace({ ...input, context: { project: "override" } });
  assert.equal(traces.at(-1).context.project, "override");
});
