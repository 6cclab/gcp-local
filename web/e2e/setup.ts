// Builds gcp-local and aws-local, starts both with their own homes and ports,
// and applies examples/gcp/terraform/functions to gcp-local, so the flows have
// functions, a topic and buckets, some of them Terraform's. Both run at once,
// so each console can find the other (the cloud picker).
import { execFileSync, spawn } from "node:child_process";
import { cpSync, mkdtempSync, openSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const repo = resolve(import.meta.dirname, "../..");

/** Ports for a run: gcp-local's from `base` up, aws-local's 800 above. */
export function ports() {
  const base = Number(process.env.E2E_PORT_BASE ?? (40000 + 1000 * Number(process.env.TEST_PORT_OFFSET ?? 0)));
  return { gcp: base, aws: base + 800, extra: base + 850 };
}

/** The environment a pair of instances shares, so each reads the other's run state. */
export function envFor(dir: string) {
  const p = ports();
  return {
    ...process.env,
    GCP_LOCAL_HOME: join(dir, "home", "gcp"),
    AWS_LOCAL_HOME: join(dir, "home", "aws"),
    GCP_LOCAL_PORT_BASE: String(p.gcp),
    AWS_LOCAL_PORT: String(p.aws),
    AWS_LOCAL_DNS_PORT: "0",
    // Any free port: the defaults (5433 for AlloyDB) would clash with a
    // gcp-local already running on this machine.
    GCP_LOCAL_SQL_CONNECTOR_PORT: "0",
    GCP_LOCAL_ALLOYDB_CONNECTOR_PORT: "0",
    GCP_LOCAL_DEFAULT_PROJECT: "my-project",
  };
}

async function waitFor(url: string, what: string, log: string) {
  for (let i = 0; ; i++) {
    try {
      if ((await fetch(url)).ok) return;
    } catch {
      // not listening yet
    }
    if (i > 600) throw new Error(`${what} didn't start; see ${log}`);
    await new Promise((r) => setTimeout(r, 100)); // polling for the server to listen; bounded above
  }
}

export default async function setup() {
  const dir = mkdtempSync(join(tmpdir(), "local-stack-e2e-"));
  const p = ports();
  const gcpBin = join(dir, "gcp-local");
  const awsBin = join(dir, "aws-local");
  execFileSync("go", ["build", "-o", gcpBin, "./cmd/gcp-local"], { cwd: repo, stdio: "inherit" });
  execFileSync("go", ["build", "-o", awsBin, "./cmd/aws-local"], { cwd: repo, stdio: "inherit" });
  const env = envFor(dir);
  for (const [name, bin] of [["gcp", gcpBin], ["aws", awsBin]] as const) {
    const log = openSync(join(dir, `${name}.log`), "w");
    const server = spawn(bin, ["start"], { env, stdio: ["ignore", log, log], detached: true });
    server.unref();
    writeFileSync(join(dir, `${name}.pid`), String(server.pid));
  }
  await waitFor(`http://localhost:${p.gcp}/_gcp-local/api/v1/projects`, "gcp-local", join(dir, "gcp.log"));
  await waitFor(`http://localhost:${p.aws}/_aws-local/health`, "aws-local", join(dir, "aws.log"));
  process.env.E2E_DIR = dir;
  // Isolated tests with their own fixture can skip the functions deployment.
  if (process.env.E2E_SKIP_FUNCTIONS !== "1") {
    const cfg = join(dir, "functions");
    cpSync(join(repo, "examples/gcp/terraform/functions"), cfg, { recursive: true });
    execFileSync(gcpBin, ["terraform", "init", "-input=false"], { cwd: cfg, env, stdio: "ignore" });
    execFileSync(gcpBin, ["terraform", "apply", "-auto-approve", "-input=false"], { cwd: cfg, env, stdio: "inherit" });
  }
  process.env.CONSOLE_URL = `http://localhost:${p.gcp}/_gcp-local`;
  process.env.AWS_CONSOLE_URL = `http://localhost:${p.aws}/_aws-local`;
}
