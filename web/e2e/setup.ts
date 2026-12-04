// Builds gcp-local, starts it with its own home and ports, and applies
// examples/terraform/functions, so the flows have functions, a topic and
// buckets, some of them Terraform's.
import { execFileSync, spawn } from "node:child_process";
import { cpSync, mkdtempSync, openSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const repo = resolve(import.meta.dirname, "../..");

export default async function setup() {
  const dir = mkdtempSync(join(tmpdir(), "gcp-local-e2e-"));
  const home = join(dir, "home");
  const bin = join(dir, "gcp-local");
  const base = 40000 + 1000 * Number(process.env.TEST_PORT_OFFSET ?? 0);
  execFileSync("go", ["build", "-o", bin, "./cmd/gcp-local"], { cwd: repo, stdio: "inherit" });
  const env = { ...process.env, GCP_LOCAL_HOME: home, GCP_LOCAL_PORT_BASE: String(base), GCP_LOCAL_DEFAULT_PROJECT: "my-project" };
  const log = openSync(join(dir, "start.log"), "w");
  const server = spawn(bin, ["start"], { env, stdio: ["ignore", log, log], detached: true });
  server.unref();
  writeFileSync(join(dir, "pid"), String(server.pid));
  const gateway = `http://localhost:${base}`;
  for (let i = 0; ; i++) {
    try {
      if ((await fetch(gateway + "/_gcp-local/api/v1/projects")).ok) break;
    } catch {
      // not listening yet
    }
    if (i > 600) throw new Error(`gcp-local didn't start; see ${join(dir, "start.log")}`);
    await new Promise((r) => setTimeout(r, 100)); // polling for the server to listen; bounded above
  }
  const cfg = join(dir, "functions");
  cpSync(join(repo, "examples/terraform/functions"), cfg, { recursive: true });
  execFileSync(bin, ["terraform", "init", "-input=false"], { cwd: cfg, env, stdio: "ignore" });
  execFileSync(bin, ["terraform", "apply", "-auto-approve", "-input=false"], { cwd: cfg, env, stdio: "inherit" });
  process.env.CONSOLE_URL = gateway + "/_gcp-local";
  process.env.E2E_DIR = dir;
}
