// Builds gcp-local and aws-local, starts both with their own homes and ports,
// and applies examples/gcp/terraform/functions to gcp-local, so the flows have
// functions, a topic and buckets, some of them Terraform's. Both run at once,
// so each console can find the other (the cloud picker).
import { execFileSync, spawn } from "node:child_process";
import { cpSync, mkdtempSync, openSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";

const repo = resolve(import.meta.dirname, "../..");

/** Ports for a run: gcp-local's from `base` up, aws-local's 800 above,
 *  github-local's 900 above. */
export function ports() {
  const base = Number(process.env.E2E_PORT_BASE ?? (40000 + 1000 * Number(process.env.TEST_PORT_OFFSET ?? 0)));
  return { gcp: base, aws: base + 800, extra: base + 850, github: base + 900 };
}

/** The environment a pair of instances shares, so each reads the other's run state. */
export function envFor(dir: string) {
  const p = ports();
  return {
    ...process.env,
    // Only gcp is turned on, as on a fresh install; the picker lists aws
    // because it's running.
    STACKYARD_HOME: join(dir, "home", "stackyard"),
    GCP_LOCAL_HOME: join(dir, "home", "gcp"),
    AWS_LOCAL_HOME: join(dir, "home", "aws"),
    // The cloud picker reads github-local's run state from here, so a
    // github-local running on this machine doesn't show up in the tests.
    GITHUB_LOCAL_HOME: join(dir, "home", "github"),
    GITHUB_LOCAL_PORT: String(p.github),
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

async function answers(url: string) {
  try {
    await fetch(url);
    return true;
  } catch {
    return false;
  }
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
  // One stackyard binary, and a wrapper per cloud (gcp-local runs
  // `stackyard gcp …`) that execs it, so signals and pids are its own.
  const stackyard = join(dir, "stackyard");
  execFileSync("go", ["build", "-o", stackyard, "./cmd/stackyard"], { cwd: repo, stdio: "inherit" });
  for (const cloud of ["gcp", "aws", "github"]) {
    writeFileSync(join(dir, `${cloud}-local`), `#!/bin/sh\nexec '${stackyard}' ${cloud} "$@"\n`, { mode: 0o755 });
  }
  const env = envFor(dir);
  const ready = { gcp: `http://localhost:${p.gcp}/_gcp-local/api/v1/projects`, aws: `http://localhost:${p.aws}/_aws-local/health` };
  // A server left over from an earlier run would answer in place of this
  // run's, and every test would pass or fail against the wrong build.
  for (const [name, url] of Object.entries(ready)) {
    if (await answers(url)) throw new Error(`Something already answers at ${url}. Stop the old ${name}-local (lsof -i :${new URL(url).port}), or set TEST_PORT_OFFSET.`);
  }
  const pids: number[] = [];
  try {
    for (const [name, bin] of [["gcp", gcpBin], ["aws", awsBin]] as const) {
      const log = openSync(join(dir, `${name}.log`), "w");
      const server = spawn(bin, ["start"], { env, stdio: ["ignore", log, log], detached: true });
      server.unref();
      pids.push(server.pid!);
      writeFileSync(join(dir, `${name}.pid`), String(server.pid));
    }
    await waitFor(ready.gcp, "gcp-local", join(dir, "gcp.log"));
    await waitFor(ready.aws, "aws-local", join(dir, "aws.log"));
    // Isolated tests with their own fixture can skip the functions deployment.
    if (process.env.E2E_SKIP_FUNCTIONS !== "1") {
      const cfg = join(dir, "functions");
      cpSync(join(repo, "examples/gcp/terraform/functions"), cfg, { recursive: true });
      execFileSync(gcpBin, ["terraform", "init", "-input=false"], { cwd: cfg, env, stdio: "ignore" });
      execFileSync(gcpBin, ["terraform", "apply", "-auto-approve", "-input=false"], { cwd: cfg, env, stdio: "inherit" });
    }
  } catch (e) {
    // Teardown doesn't run when setup fails, so stop what this run started.
    for (const pid of pids) {
      try {
        process.kill(pid, "SIGTERM");
      } catch {
        // already gone
      }
    }
    throw e;
  }
  process.env.E2E_DIR = dir;
  process.env.CONSOLE_URL = `http://localhost:${p.gcp}/_gcp-local`;
  process.env.AWS_CONSOLE_URL = `http://localhost:${p.aws}/_aws-local`;
}
