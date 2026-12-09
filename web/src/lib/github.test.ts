import { describe, expect, it } from "vitest";
import { addLines, atEnd, blockedReason, groupStatus, jobRows, neededJobs, opensByItself, problem, chosenJob, elapsed, initialInputs, missingInputs, parseLine, refName, runRequest, runTook, splitEvents, statusOf, workflowLabel, workflowsOn, type Job, type Run } from "./github";
import { cardMatches, cloudHome, cloudOf, scopeCards, type CloudInfo } from "./cloud";
import { href, parse } from "./routes";

describe("statusOf", () => {
  it("reads a state and a conclusion as a word and a colour", () => {
    expect(statusOf({ status: "queued" })).toEqual({ label: "queued", tone: "outline" });
    expect(statusOf({ status: "in_progress" })).toEqual({ label: "in progress", tone: "info" });
    expect(statusOf({ status: "completed", conclusion: "success" })).toEqual({ label: "succeeded", tone: "ok" });
    expect(statusOf({ status: "completed", conclusion: "failure" })).toEqual({ label: "failed", tone: "destructive" });
    expect(statusOf({ status: "completed", conclusion: "skipped" }).label).toBe("skipped");
  });
});

describe("elapsed", () => {
  const t = "2026-12-07T12:00:00Z";
  it("counts seconds, minutes and hours", () => {
    expect(elapsed(t, "2026-12-07T12:00:07Z")).toBe("7s");
    expect(elapsed(t, "2026-12-07T12:01:05Z")).toBe("1m 05s");
    expect(elapsed(t, "2026-12-07T13:02:00Z")).toBe("1h 02m");
  });
  it("counts to now while it runs, and nothing before it starts", () => {
    expect(elapsed(t, undefined, Date.parse("2026-12-07T12:00:30Z"))).toBe("30s");
    expect(elapsed(undefined)).toBe("");
  });
});

describe("parseLine", () => {
  it("turns the runner's marks into kinds and drops colour codes", () => {
    expect(parseLine("##[group]Run make")).toEqual({ kind: "group", text: "Run make" });
    expect(parseLine("##[endgroup]")).toBeNull();
    expect(parseLine("##[error]Process completed with exit code 3.")).toEqual({ kind: "error", text: "Process completed with exit code 3." });
    expect(parseLine("[command]/usr/bin/git version")).toEqual({ kind: "command", text: "/usr/bin/git version" });
    expect(parseLine("\x1b[36;1mecho hi\x1b[0m")).toEqual({ kind: "text", text: "echo hi" });
  });
});

describe("addLines", () => {
  it("groups lines by job and step, and keeps lines without a step", () => {
    let logs = addLines({}, [
      { type: "line", job: "build", step_id: "s1", text: "##[group]Run make" },
      { type: "line", job: "build", step_id: "s1", text: "##[endgroup]" },
      { type: "line", job: "build", step_id: "s1", text: "ok" },
      { type: "step", job: "build", step_id: "s1", status: "completed" },
      { type: "line", job: "build", text: "The runner exited (status 1) before the job finished." },
    ]);
    expect(logs.build.s1.map((l) => l.text)).toEqual(["Run make", "ok"]);
    expect(logs.build[""].map((l) => l.text)).toEqual(["The runner exited (status 1) before the job finished."]);
    const before = logs;
    logs = addLines(logs, [{ type: "job", job: "build", status: "completed" }]);
    expect(logs).toBe(before); // nothing new, same object
    logs = addLines(logs, [{ type: "line", job: "test", step_id: "s9", text: "x" }]);
    expect(logs).not.toBe(before);
    expect(before.test).toBeUndefined();
  });
});

describe("the Run workflow form", () => {
  const inputs = [
    { name: "env", required: true, type: "choice", options: ["staging", "prod"] },
    { name: "debug", type: "boolean" },
    { name: "note", default: "hi" },
    { name: "ticket", required: true },
  ];
  it("starts from defaults, a choice's first option and false", () => {
    expect(initialInputs(inputs)).toEqual({ env: "staging", debug: "false", note: "hi", ticket: "" });
  });
  it("names the required inputs left empty", () => {
    expect(missingInputs(inputs, { env: "prod", ticket: "  " })).toEqual(["ticket"]);
  });
  it("sends inputs only with a dispatch, and a ref only when given", () => {
    expect(runRequest({ dir: " /r ", event: "push", workflow: "", ref: "", inputs: { a: "b" } })).toEqual({ dir: "/r", event: "push" });
    expect(runRequest({ dir: "/r", event: "workflow_dispatch", workflow: ".github/workflows/d.yml", ref: "main", inputs: { a: "b" } })).toEqual({
      dir: "/r",
      event: "workflow_dispatch",
      workflow: ".github/workflows/d.yml",
      ref: "main",
      inputs: { a: "b" },
    });
  });
  it("offers the workflows that run on the event", () => {
    const wfs = [
      { path: "a.yml", name: "A", events: ["push"] },
      { path: "b.yml", name: "B", events: ["push", "workflow_dispatch"] },
    ];
    expect(workflowsOn(wfs, "workflow_dispatch").map((w) => w.name)).toEqual(["B"]);
  });
});

describe("chosenJob", () => {
  const job = (id: string, status: Job["status"], conclusion?: Job["conclusion"]): Job => ({ id, name: id, status, conclusion, steps: [] });
  const run = { jobs: [job("a", "completed", "success"), job("b", "in_progress"), job("c", "completed", "failure")] } as Run;
  it("shows the job in the address, else a failed one, else one running", () => {
    expect(chosenJob(run, "a")?.id).toBe("a");
    expect(chosenJob(run, "")?.id).toBe("c");
    expect(chosenJob({ ...run, jobs: run.jobs.slice(0, 2) }, "")?.id).toBe("b");
    expect(chosenJob({ ...run, jobs: [] }, "")).toBeUndefined();
  });
});

describe("GitHub routes and cloud", () => {
  it("parses and builds the runs and run pages", () => {
    expect(parse("/_github-local/runs", "?repository=acme%2Fdemo")).toEqual({ page: "runs", repository: "acme/demo" });
    expect(parse("/_github-local/runs/12", "?job=build")).toEqual({ page: "run", id: 12, job: "build" });
    expect(parse("/_github-local/runs/x", "")).toEqual({ page: "notfound", cloud: "github" });
    expect(parse("/_github-local/", "")).toEqual({ page: "home", cloud: "github" });
    expect(href({ page: "runs", repository: "acme/demo" })).toBe("/_github-local/runs?repository=acme%2Fdemo");
    expect(href({ page: "run", id: 12, job: "" })).toBe("/_github-local/runs/12");
    expect(refName("refs/heads/feature/x")).toBe("feature/x");
  });
  it("knows github-local's prefix", () => {
    expect(cloudOf("/_github-local/runs")).toBe("github");
    expect(cloudOf("/_github-localx")).toBe("gcp");
  });
  it("lists repositories on the picker, and lands on all runs", () => {
    const c: CloudInfo = {
      name: "github", title: "GitHub", current: false, running: true, url: "http://localhost:9900/_github-local/", command: "stackyard github start",
      scopes: { repositories: [{ name: "acme/demo", dir: "/src/demo", runs: 3 }, { name: "acme/api", dir: "/src/api", runs: 1 }] },
    };
    const cards = scopeCards(c);
    expect(cards.map((x) => [x.name, x.sub, x.href])).toEqual([
      ["acme/demo", "3 runs · /src/demo", "http://localhost:9900/_github-local/runs?repository=acme%2Fdemo"],
      ["acme/api", "1 run · /src/api", "http://localhost:9900/_github-local/runs?repository=acme%2Fapi"],
    ]);
    expect(cardMatches(cards[1], "api")).toBe(true);
    expect(cloudHome(c)).toBe("http://localhost:9900/_github-local/runs");
    // An older github-local sent null while it had no runs.
    expect(scopeCards({ ...c, scopes: { repositories: null as unknown as [] } })).toEqual([]);
  });
});

describe("splitEvents", () => {
  it("keeps a half-sent line for the next chunk", () => {
    const a = splitEvents('{"type":"line","text":"a"}\n{"type":"li');
    expect(a.events).toEqual([{ type: "line", text: "a" }]);
    const b = splitEvents(a.rest + 'ne","text":"b"}\n');
    expect(b).toEqual({ events: [{ type: "line", text: "b" }], rest: "" });
  });
});

describe("runTook", () => {
  const job = (completed_at?: string): Job => ({ id: "j", name: "j", status: "completed", conclusion: "success", steps: [], completed_at });
  const base = { created_at: "2026-12-07T12:00:00Z" } as Run;
  it("ends when the last job finished, or counts on while it runs", () => {
    expect(runTook({ ...base, status: "completed", jobs: [job("2026-12-07T12:01:00Z"), job("2026-12-07T12:01:31Z")] })).toBe("1m 31s");
    expect(runTook({ ...base, status: "completed", jobs: [] })).toBe("0s");
    expect(runTook({ ...base, status: "in_progress", jobs: [] }, Date.parse("2026-12-07T12:00:48Z"))).toBe("48s");
  });
});

describe("blockedReason", () => {
  const wfs = [
    { path: ".github/workflows/ci.yml", name: "CI", events: ["push"] },
    { path: ".github/workflows/compat.yml", name: "Compatibility", events: ["push"], unsupported: "github-local can't run strategy and matrix yet (jobs.node)" },
  ];
  it("names the reason for the chosen workflow, or for any a push would run", () => {
    expect(blockedReason(wfs, ".github/workflows/ci.yml")).toBe("");
    expect(blockedReason(wfs, ".github/workflows/compat.yml")).toBe("github-local can't run strategy and matrix yet (jobs.node).");
    expect(blockedReason(wfs, "")).toBe("Compatibility: github-local can't run strategy and matrix yet (jobs.node). Pick a workflow to run the others.");
    expect(blockedReason(wfs.slice(0, 1), "")).toBe("");
  });
  it("labels a workflow by its name and file", () => {
    expect(workflowLabel(wfs[0])).toBe("CI · ci.yml");
    expect(workflowLabel({ path: ".github/workflows/x.yml", name: ".github/workflows/x.yml", events: [] })).toBe("x.yml");
  });
});

describe("problem", () => {
  it("reads a failed fetch as github-local not answering", () => {
    expect(problem("Failed to fetch")).toBe("Couldn't reach github-local. Run stackyard github status to see whether it's running.");
  });
  it("makes a Go error a sentence, keeping names and paths as they are", () => {
    expect(problem("there's no run 5: github-local keeps the newest 100 runs")).toBe("There's no run 5: github-local keeps the newest 100 runs.");
    expect(problem("github-local can't run services yet (jobs.db)")).toBe("github-local can't run services yet (jobs.db).");
    expect(problem("/Users/ana/Downloads isn't a git repository")).toBe("/Users/ana/Downloads isn't a git repository.");
    expect(problem("Done.")).toBe("Done.");
  });
});

describe("following the log", () => {
  it("follows while scrolled to the end, and stays put when scrolled up", () => {
    expect(atEnd({ scrollTop: 600, clientHeight: 400, scrollHeight: 1000 })).toBe(true);
    expect(atEnd({ scrollTop: 590, clientHeight: 400, scrollHeight: 1000 })).toBe(true);
    expect(atEnd({ scrollTop: 300, clientHeight: 400, scrollHeight: 1000 })).toBe(false);
    expect(atEnd({ scrollTop: 0, clientHeight: 400, scrollHeight: 300 })).toBe(true);
  });
  it("opens the step that's running, failed or was cancelled", () => {
    expect(opensByItself({ status: "in_progress" })).toBe(true);
    expect(opensByItself({ status: "completed", conclusion: "cancelled" })).toBe(true);
    expect(opensByItself({ status: "completed", conclusion: "success" })).toBe(false);
  });
});

describe("matrix jobs", () => {
  const job = (id: string, status: Job["status"], conclusion?: Job["conclusion"], extra: Partial<Job> = {}): Job => ({ id, name: id, status, conclusion, steps: [], key: id, ...extra });
  const leg = (v: string, status: Job["status"], conclusion?: Job["conclusion"]) => job(`test (${v})`, status, conclusion, { key: "test", matrix: { node: v } });

  it("puts a row for each matrix above its jobs", () => {
    const rows = jobRows([job("lint", "completed", "success"), leg("18", "completed", "success"), leg("20", "in_progress"), job("build", "queued", undefined, { needs: ["test"] })]);
    expect(rows.map((r) => (r.kind === "matrix" ? `[${r.key} ${r.count} ${r.status}]` : `${r.leg ? "  " : ""}${r.job.id}`))).toEqual([
      "lint",
      "[test 2 in_progress]",
      "  test (18)",
      "  test (20)",
      "build",
    ]);
  });
  it("sums up a matrix's jobs", () => {
    expect(groupStatus([leg("18", "queued"), leg("20", "queued")])).toEqual({ status: "queued" });
    expect(groupStatus([leg("18", "completed", "success"), leg("20", "queued")])).toEqual({ status: "in_progress" });
    expect(groupStatus([leg("18", "completed", "success"), leg("20", "completed", "failure"), leg("22", "completed", "cancelled")])).toEqual({ status: "completed", conclusion: "failure" });
    expect(groupStatus([leg("18", "completed", "success"), leg("20", "completed", "cancelled")])).toEqual({ status: "completed", conclusion: "cancelled" });
    expect(groupStatus([leg("18", "completed", "skipped")])).toEqual({ status: "completed", conclusion: "skipped" });
    expect(groupStatus([leg("18", "completed", "success"), leg("20", "completed", "skipped")])).toEqual({ status: "completed", conclusion: "success" });
  });
  it("waits on a matrix until all its jobs have finished", () => {
    const build = job("build", "queued", undefined, { needs: ["test", "lint"] });
    const run = { jobs: [job("lint", "completed", "success", { name: "Lint" }), leg("18", "completed", "success"), leg("20", "in_progress"), build] } as Run;
    expect(neededJobs(run, build)).toEqual({ all: ["test", "Lint"], pending: ["test"] });
    run.jobs[2] = leg("20", "completed", "success");
    expect(neededJobs(run, build).pending).toEqual([]);
  });
});
