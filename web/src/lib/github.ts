// The GitHub console's logic: github-local's runs, jobs and steps as the
// API returns them, how each status reads, and a job's log lines grouped
// under its steps. Everything here is pure, for the views and the tests.

export type Status = "queued" | "in_progress" | "completed";
export type Conclusion = "success" | "failure" | "cancelled" | "skipped";

export interface Step {
  id: string;
  number: number;
  name: string;
  status: Status;
  conclusion?: Conclusion;
}

export interface Job {
  id: string;
  name: string;
  status: Status;
  conclusion?: Conclusion;
  started_at?: string;
  completed_at?: string;
  steps: Step[];
  outputs?: Record<string, string>;
  runner_name?: string;
  /** The jobs this one waits for, by their keys in the workflow. */
  needs?: string[];
  /** The job's key in the workflow, which a matrix's jobs share. */
  key?: string;
  /** A matrix job's values. */
  matrix?: Record<string, unknown>;
}

/** What starts a run: POST runs takes it, and each run keeps the one it
 *  started from, with the branch and commit filled in. */
export interface RunRequest {
  dir: string;
  event: string;
  workflow?: string;
  ref?: string;
  sha?: string;
  repository?: string;
  inputs?: Record<string, string>;
}

export interface Run {
  id: number;
  name: string;
  path: string;
  event: string;
  ref: string;
  head_sha: string;
  repository: string;
  status: Status;
  conclusion?: Conclusion;
  created_at: string;
  jobs: Job[];
  request: RunRequest;
  /** Set once the run is cancelled, until its jobs have stopped. */
  cancelling?: boolean;
}

/** One thing that happened in a run, from GET runs/ID/events. */
export interface RunEvent {
  type: "line" | "step" | "job" | "run";
  job?: string;
  step?: string;
  step_id?: string;
  text?: string;
  status?: Status;
  conclusion?: Conclusion;
}

export interface WorkflowInput {
  name: string;
  description?: string;
  required?: boolean;
  default?: string;
  type?: string;
  options?: string[];
}

export interface WorkflowSummary {
  path: string;
  name: string;
  events: string[];
  inputs?: WorkflowInput[];
  unsupported?: string;
}

export interface Workflows {
  repository: string;
  dir: string;
  branch: string;
  workflows: WorkflowSummary[];
}

export interface Repository {
  name: string;
  dir: string;
  runs: number;
}

export type Tone = "ok" | "destructive" | "info" | "outline";

/** How a run's, job's or step's state reads: a word and a badge colour. */
export function statusOf(x: { status: Status; conclusion?: Conclusion }): { label: string; tone: Tone } {
  if (x.status === "queued") return { label: "queued", tone: "outline" };
  if (x.status === "in_progress") return { label: "in progress", tone: "info" };
  switch (x.conclusion) {
    case "success":
      return { label: "succeeded", tone: "ok" };
    case "failure":
      return { label: "failed", tone: "destructive" };
    case "cancelled":
      return { label: "cancelled", tone: "outline" };
    case "skipped":
      return { label: "skipped", tone: "outline" };
  }
  return { label: "finished", tone: "outline" };
}

/** Whether a run is still going, so its page keeps following it. */
export function isActive(x: { status: Status }): boolean {
  return x.status !== "completed";
}

/** How long something took, or has been running: "7s", "1m 05s", "1h 02m". */
export function elapsed(start?: string, end?: string, now: number = Date.now()): string {
  if (!start) return "";
  const from = Date.parse(start);
  const to = end ? Date.parse(end) : now;
  if (isNaN(from) || isNaN(to)) return "";
  const s = Math.max(0, Math.round((to - from) / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${String(s % 60).padStart(2, "0")}s`;
  return `${Math.floor(m / 60)}h ${String(m % 60).padStart(2, "0")}m`;
}

/** A run's branch or tag, without refs/heads/ or refs/tags/. */
export function refName(ref: string): string {
  return ref.replace(/^refs\/(heads|tags)\//, "");
}

export function shortSHA(sha: string): string {
  return sha.slice(0, 7);
}

/** A log line as the run page shows it. The runner marks lines with
 *  ##[group], ##[endgroup], ##[error], ##[warning], [command] and colours
 *  them with ANSI codes; the codes are dropped and the marks become kinds. */
export interface LogLine {
  kind: "group" | "error" | "warning" | "command" | "text";
  text: string;
}

// eslint-disable-next-line no-control-regex
const ansi = /\x1b\[[0-9;]*[A-Za-z]/g;

/** One raw line, or null for a line that only closes a group. */
export function parseLine(raw: string): LogLine | null {
  const text = raw.replace(ansi, "");
  if (text.startsWith("##[endgroup]")) return null;
  for (const [mark, kind] of [["##[group]", "group"], ["##[error]", "error"], ["##[warning]", "warning"], ["[command]", "command"]] as const) {
    if (text.startsWith(mark)) return { kind, text: text.slice(mark.length) };
  }
  return { kind: "text", text };
}

/** A job's log lines so far, by step ID; lines github-local wrote itself
 *  (why a runner stopped, say) have no step and are under "". */
export type JobLogs = Record<string, Record<string, LogLine[]>>;

/** Adds events to the logs, by job and then step. It returns a new object
 *  when a line was added, so React sees the change. */
export function addLines(logs: JobLogs, events: RunEvent[]): JobLogs {
  let out = logs;
  for (const e of events) {
    if (e.type !== "line" || !e.job || e.text === undefined) continue;
    const line = parseLine(e.text);
    if (!line) continue;
    if (out === logs) out = { ...logs };
    const job = (out[e.job] = { ...(out[e.job] ?? {}) });
    const step = e.step_id ?? "";
    job[step] = [...(job[step] ?? []), line];
  }
  return out;
}

/** Whether an event changes a run's state, so its page fetches the run
 *  again (a line doesn't). */
export function changesState(e: RunEvent): boolean {
  return e.type !== "line";
}

/** The workflows that run on an event, the ones github-local can't run
 *  yet included (the dialog says why). */
export function workflowsOn(wfs: WorkflowSummary[], event: string): WorkflowSummary[] {
  return wfs.filter((w) => w.events.includes(event));
}

/** The values a workflow_dispatch form starts with: each input's default,
 *  or its first option. */
export function initialInputs(inputs: WorkflowInput[] = []): Record<string, string> {
  const out: Record<string, string> = {};
  for (const i of inputs) out[i.name] = i.default ?? (i.type === "choice" ? (i.options?.[0] ?? "") : i.type === "boolean" ? "false" : "");
  return out;
}

/** What's missing from a workflow_dispatch form, as the names of the
 *  required inputs left empty. */
export function missingInputs(inputs: WorkflowInput[] = [], values: Record<string, string>): string[] {
  return inputs.filter((i) => i.required && !(values[i.name] ?? "").trim()).map((i) => i.name);
}

/** The request the Run workflow dialog sends. A push runs every workflow
 *  the push triggers unless one is chosen; a dispatch runs the one chosen,
 *  with its inputs. */
export function runRequest(form: { dir: string; event: string; workflow: string; ref: string; inputs: Record<string, string> }): RunRequest {
  const req: RunRequest = { dir: form.dir.trim(), event: form.event };
  if (form.workflow) req.workflow = form.workflow;
  if (form.ref.trim()) req.ref = form.ref.trim();
  if (form.event === "workflow_dispatch" && Object.keys(form.inputs).length) req.inputs = form.inputs;
  return req;
}

/** The job a run page shows: the one in the address, else the first
 *  failed one, else the first that started, else the first. */
export function chosenJob(run: Run, wanted: string): Job | undefined {
  return (
    run.jobs.find((j) => j.id === wanted) ??
    run.jobs.find((j) => j.conclusion === "failure") ??
    run.jobs.find((j) => j.status === "in_progress") ??
    run.jobs[0]
  );
}

/** Splits what a streamed NDJSON response has sent so far into whole
 *  events, and the start of the next one, which waits for more. */
export function splitEvents(buffered: string): { events: RunEvent[]; rest: string } {
  const lines = buffered.split("\n");
  const rest = lines.pop() ?? "";
  const events: RunEvent[] = [];
  for (const l of lines) if (l.trim()) events.push(JSON.parse(l) as RunEvent);
  return { events, rest };
}

/** How long a run took, or has taken so far: from when it was created to
 *  when its last job finished. */
export function runTook(run: Run, now: number = Date.now()): string {
  if (isActive(run)) return elapsed(run.created_at, undefined, now);
  const ends = run.jobs.map((j) => j.completed_at).filter((t): t is string => !!t).sort();
  return elapsed(run.created_at, ends[ends.length - 1] ?? run.created_at, now);
}

/** Why the dialog can't run what's chosen, or "": the chosen workflow, or
 *  with none chosen, any that the event would run, uses something
 *  github-local can't run yet. Starting would fail with the same reason. */
export function blockedReason(wfs: WorkflowSummary[], chosen: string): string {
  const w = wfs.find((x) => x.path === chosen);
  if (w) return w.unsupported ? `${w.unsupported}.` : "";
  const blocked = wfs.find((x) => x.unsupported);
  return blocked ? `${blocked.name || blocked.path}: ${blocked.unsupported}. Pick a workflow to run the others.` : "";
}

/** A workflow as the dialog's list names it: "Deploy · deploy.yml". */
export function workflowLabel(w: WorkflowSummary): string {
  const file = w.path.replace(/^\.github\/workflows\//, "");
  return w.name && w.name !== w.path ? `${w.name} · ${file}` : file;
}

/** A failed fetch's message as the page shows it: the browser's own
 *  "Failed to fetch" means github-local didn't answer at all. */
export function problem(message: string): string {
  if (message === "Failed to fetch" || message.startsWith("NetworkError")) return "Couldn't reach github-local. Run stackyard github status to see whether it's running.";
  // Go's errors start in lower case; a name (github-local) or a path keeps its case.
  const text = /^[a-z][a-z']*\s/.test(message) && !message.startsWith("github-local") ? message.charAt(0).toUpperCase() + message.slice(1) : message;
  return text + (/[.!?]$/.test(text) ? "" : ".");
}

/** Whether a log panel is scrolled to its end, give or take a line, so it
 *  keeps following new lines; scrolled up, it stays where it is. */
export function atEnd(el: { scrollTop: number; clientHeight: number; scrollHeight: number }): boolean {
  return el.scrollHeight - el.scrollTop - el.clientHeight < 24;
}

/** Whether a step's log starts open: the step that's running, or the one
 *  that failed or was cancelled, which is where to look. */
export function opensByItself(s: { status: Status; conclusion?: Conclusion }): boolean {
  return s.status === "in_progress" || s.conclusion === "failure" || s.conclusion === "cancelled";
}

/** A row of the Jobs list: a job, or the row a matrix's jobs sit under. */
export type JobRow =
  | { kind: "job"; job: Job; leg: boolean }
  | { kind: "matrix"; key: string; count: number; status: Status; conclusion?: Conclusion };

/** The Jobs list: each job in run order, with a row for each matrix above
 *  its jobs. */
export function jobRows(jobs: Job[]): JobRow[] {
  const out: JobRow[] = [];
  jobs.forEach((j, i) => {
    const leg = !!j.matrix;
    const prev = jobs[i - 1];
    if (leg && !(prev?.matrix && prev.key === j.key)) {
      const legs = jobs.filter((x) => x.matrix && x.key === j.key);
      out.push({ kind: "matrix", key: j.key ?? j.id, count: legs.length, ...groupStatus(legs) });
    }
    out.push({ kind: "job", job: j, leg });
  });
  return out;
}

/** A matrix's state from its jobs': running while any job is, failed if
 *  any failed, then cancelled, skipped if all were, succeeded otherwise. */
export function groupStatus(jobs: Job[]): { status: Status; conclusion?: Conclusion } {
  if (jobs.some((j) => j.status === "in_progress")) return { status: "in_progress" };
  if (jobs.every((j) => j.status === "queued")) return { status: "queued" };
  if (jobs.some((j) => j.status !== "completed")) return { status: "in_progress" };
  const has = (c: Conclusion) => jobs.some((j) => j.conclusion === c);
  if (has("failure")) return { status: "completed", conclusion: "failure" };
  if (has("cancelled")) return { status: "completed", conclusion: "cancelled" };
  if (jobs.every((j) => j.conclusion === "skipped")) return { status: "completed", conclusion: "skipped" };
  return { status: "completed", conclusion: "success" };
}

/** The jobs a job needs, as the page names them, and those still to
 *  finish. A matrix is one need, named by its key. */
export function neededJobs(run: Run, job: Job): { all: string[]; pending: string[] } {
  const all: string[] = [];
  const pending: string[] = [];
  for (const key of job.needs ?? []) {
    const jobs = run.jobs.filter((j) => (j.key ?? j.id) === key);
    const name = jobs.length === 1 && !jobs[0].matrix ? jobs[0].name || key : key;
    all.push(name);
    if (!jobs.length || jobs.some((j) => j.status !== "completed")) pending.push(name);
  }
  return { all, pending };
}
