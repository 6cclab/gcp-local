// github-local's console: its runs, a run's jobs with their steps' logs
// (followed live while it runs), and the dialog that starts a run.
// design-studio: local-stack / GitHub {"screen":"runs"}
// design-studio: local-stack / GitHub {"screen":"runs-empty"}
// design-studio: local-stack / GitHub {"screen":"repo-menu"}
// design-studio: local-stack / GitHub {"screen":"run"}
// design-studio: local-stack / GitHub {"screen":"run-failed"}
// design-studio: local-stack / GitHub {"screen":"run-waiting"}
// design-studio: local-stack / GitHub {"screen":"run-cancelling"}
// design-studio: local-stack / GitHub {"screen":"run-cancelled"}
// design-studio: local-stack / GitHub {"screen":"run-matrix"}
// design-studio: local-stack / GitHub {"screen":"run-matrix-failfast"}
// design-studio: local-stack / GitHub {"screen":"dispatch-push"}
// design-studio: local-stack / GitHub {"screen":"dispatch"}
// design-studio: local-stack / GitHub {"screen":"dispatch-not-repo"}
// design-studio: local-stack / GitHub {"screen":"dispatch-unsupported"}

import { ChevronRightIcon, ChevronsUpDownIcon, CircleCheckIcon, CircleDashedIcon, CircleSlashIcon, CircleStopIcon, CircleXIcon, LoaderCircleIcon, PlayIcon, RotateCwIcon, type LucideIcon } from "lucide-react";
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { api, apiBase, ApiError, errorMessage, useFetch } from "../api";
import {
  addLines,
  atEnd,
  blockedReason,
  problem,
  changesState,
  chosenJob,
  elapsed,
  initialInputs,
  isActive,
  jobRows,
  missingInputs,
  neededJobs,
  opensByItself,
  refName,
  runRequest,
  runTook,
  shortSHA,
  splitEvents,
  statusOf,
  workflowLabel,
  workflowsOn,
  type Conclusion,
  type Job,
  type JobLogs,
  type LogLine,
  type Repository,
  type Run,
  type Status,
  type WorkflowInput,
  type Workflows,
} from "../lib/github";
import { clock } from "../lib/logs";
import type { Route } from "../lib/routes";
import { useRun } from "../lib/run";
import { Link, navigate } from "../ui";
import { AppDialog } from "@/components/dialogs";
import { CopyCommand } from "@/components/copy-command";
import { EmptyState, StackArt } from "@/components/empty-state";
import { Page, PageHeader } from "@/components/page";
import { Segmented } from "@/components/segmented";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardHeader, CardTitle } from "@/components/ui/card";
import { DropdownMenu, DropdownMenuContent, DropdownMenuLabel, DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import { Empty } from "@/components/ui/empty";
import { Field, FieldDescription, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { cn } from "@/lib/utils";

export function GitHubPage({ route }: { route: Route }) {
  if (route.page === "runs") return <Runs repository={route.repository} />;
  if (route.page === "run") return <RunPage key={route.id} id={route.id} job={route.job} />;
  return (
    <Page>
      <Empty className="p-0 text-base">There's no page at this address.</Empty>
    </Page>
  );
}

/** Fetches again every 2 s while `active` is true: a run's state changes
 *  without the page being told. */
function useRefreshWhile(active: boolean, reload: () => void) {
  useEffect(() => {
    if (!active) return;
    const t = setInterval(reload, 2000);
    return () => clearInterval(t);
  }, [active, reload]);
}

function StatusBadge({ x }: { x: { status: Status; conclusion?: Conclusion } }) {
  const s = statusOf(x);
  return <Badge variant={s.tone}>{s.label}</Badge>;
}

const icons: Record<string, [LucideIcon, string]> = {
  queued: [CircleDashedIcon, "text-faint"],
  in_progress: [LoaderCircleIcon, "text-info animate-spin motion-reduce:animate-none"],
  success: [CircleCheckIcon, "text-ok"],
  failure: [CircleXIcon, "text-destructive"],
  cancelled: [CircleSlashIcon, "text-faint"],
  skipped: [CircleSlashIcon, "text-faint"],
};

/** A job's or a step's state as an icon, with its word for screen readers. */
function StatusIcon({ x }: { x: { status: Status; conclusion?: Conclusion } }) {
  const [Icon, color] = icons[x.status === "completed" ? (x.conclusion ?? "skipped") : x.status];
  return <Icon className={cn("size-[15px] flex-none", color)} aria-label={statusOf(x).label} role="img" />;
}

// design-studio: local-stack / GitHub {"screen":"runs"}
function Runs({ repository }: { repository: string }) {
  const runs = useFetch(() => api<{ workflow_runs: Run[] }>("runs"), []);
  const repos = useFetch(() => api<{ repositories: Repository[] }>("repositories"), [runs.data]);
  const [dialog, setDialog] = useState(false);
  const all = runs.data?.workflow_runs ?? [];
  const shown = all.filter((r) => !repository || r.repository === repository);
  useRefreshWhile(all.some(isActive), runs.reload);
  const names = [...new Set(all.map((r) => r.repository))];
  const description = !all.length
    ? "Nothing has run since github-local started."
    : repository
      ? `${shown.length} ${shown.length === 1 ? "run" : "runs"} of ${repository}`
      : `${all.length} ${all.length === 1 ? "run" : "runs"} from ${names.length} ${names.length === 1 ? "repository" : "repositories"}`;
  const dirs = repos.data?.repositories ?? [];
  const startDir = dirs.find((r) => r.name === repository)?.dir ?? dirs[0]?.dir ?? "";

  return (
    <Page>
      <PageHeader
        crumb="github-local / runs"
        title="Runs"
        description={description}
        actions={
          all.length > 0 && (
            <>
              <RepositoryMenu current={repository} names={names} />
              <Button variant="default" onClick={() => setDialog(true)}>
                <PlayIcon data-icon="inline-start" />
                Run workflow
              </Button>
            </>
          )
        }
      />
      <Card className="min-h-0 flex-1 gap-0 overflow-hidden p-0">
        {runs.error && <Empty tone="error">{problem(runs.error)}</Empty>}
        {runs.loading && !runs.data && <Empty>Loading…</Empty>}
        {runs.data && !all.length && (
          <EmptyState
            art={<StackArt icon={PlayIcon} />}
            title="No runs yet"
            actions={
              <>
                <CopyCommand text="stackyard github run" />
                <Button variant="default" onClick={() => setDialog(true)}>
                  <PlayIcon data-icon="inline-start" />
                  Run workflow
                </Button>
              </>
            }
          >
            Start one here, or run stackyard github run in a repository.
          </EmptyState>
        )}
        {shown.length > 0 && (
          <div className="min-h-0 overflow-auto">
            <Table aria-label="Runs">
              <colgroup>
                <col className="w-[112px]" />
                <col />
                <col className="w-[140px]" />
                <col className="w-[150px]" />
                <col className="w-[76px]" />
                <col className="w-[120px]" />
                <col className="w-[84px]" />
                <col className="w-[72px]" />
              </colgroup>
              <TableHeader>
                <TableRow>
                  {["status", "workflow", "event", "branch", "commit", "repository", "started"].map((h) => (
                    <TableHead key={h} className="sticky top-0 bg-card font-mono text-xs font-normal text-faint">{h}</TableHead>
                  ))}
                  <TableHead className="sticky top-0 bg-card text-right font-mono text-xs font-normal text-faint">took</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {shown.map((r) => (
                  // The workflow's name is a real link (keyboard, new tab), stretched over the row.
                  <TableRow key={r.id} className="relative h-12 hover:bg-accent">
                    <TableCell>
                      <StatusBadge x={r} />
                    </TableCell>
                    <TableCell>
                      <span className="flex min-w-0 items-baseline gap-2">
                        <Link to={{ page: "run", id: r.id, job: "" }} className="truncate font-medium after:absolute after:inset-0">
                          {r.name || r.path}
                        </Link>
                        <span className="flex-none font-mono text-xs text-faint">#{r.id}</span>
                      </span>
                    </TableCell>
                    <TableCell className="truncate font-mono text-muted-foreground">{r.event}</TableCell>
                    <TableCell className="truncate font-mono">{refName(r.ref)}</TableCell>
                    <TableCell className="font-mono text-faint">{shortSHA(r.head_sha)}</TableCell>
                    <TableCell className="truncate font-mono text-muted-foreground">{r.repository}</TableCell>
                    <TableCell className="font-mono text-faint tabular-nums">{clock(r.created_at)}</TableCell>
                    <TableCell className="text-right font-mono text-faint tabular-nums">{runTook(r)}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </div>
        )}
        {all.length > 0 && !shown.length && <Empty>No runs of {repository}.</Empty>}
      </Card>
      {dialog && <RunDialog dir={startDir} dirs={dirs} onClose={() => setDialog(false)} />}
    </Page>
  );
}

// design-studio: local-stack / GitHub {"screen":"repo-menu"}
function RepositoryMenu({ current, names }: { current: string; names: string[] }) {
  const all = "All repositories";
  const items = current && !names.includes(current) ? [...names, current] : names;
  return (
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger render={<Button aria-label="Repository" className="font-mono" />}>
        {current || all}
        <ChevronsUpDownIcon data-icon="inline-end" />
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <DropdownMenuLabel>Repository</DropdownMenuLabel>
        <DropdownMenuRadioGroup value={current || all} onValueChange={(v: string) => navigate({ page: "runs", repository: v === all ? "" : v })}>
          {[all, ...items].map((n) => (
            <DropdownMenuRadioItem key={n} value={n} className="font-mono">
              {n}
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

/** A run's log lines as they arrive: its events from the start, followed
 *  until it finishes. `onChange` hears of each change to the run's state. */
function useRunLogs(id: number, onChange: () => void): JobLogs {
  const [logs, setLogs] = useState<JobLogs>({});
  const changed = useRef(onChange);
  changed.current = onChange;
  useEffect(() => {
    const ctl = new AbortController();
    (async () => {
      const res = await fetch(`${apiBase}runs/${id}/events`, { signal: ctl.signal });
      if (!res.ok || !res.body) throw new ApiError(await errorMessage(res), res.status);
      const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
      let rest = "";
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        const got = splitEvents(rest + value);
        rest = got.rest;
        setLogs((l) => addLines(l, got.events));
        if (got.events.some(changesState)) changed.current();
      }
      changed.current();
    })().catch(() => {
      // The page's own fetch of the run shows why it can't be read; a
      // dropped stream leaves the lines so far.
    });
    return () => ctl.abort();
  }, [id]);
  return logs;
}

// design-studio: local-stack / GitHub {"screen":"run"}
function RunPage({ id, job: wanted }: { id: number; job: string }) {
  const run = useFetch(() => api<Run>(`runs/${id}`), [id]);
  const logs = useRunLogs(id, run.reload);
  const { run: act, busy } = useRun();
  const r = run.data;
  // The elapsed times count on while it runs.
  const [, tick] = useState(0);
  useEffect(() => {
    if (!r || !isActive(r)) return;
    const t = setInterval(() => tick((n) => n + 1), 1000);
    return () => clearInterval(t);
  }, [r]);

  if (run.error) {
    return (
      <Page>
        <Empty tone="error" className="p-0">{problem(run.error)}</Empty>
      </Page>
    );
  }
  if (!r) {
    return (
      <Page>
        <Empty className="p-0 text-base">Loading…</Empty>
      </Page>
    );
  }
  const job = chosenJob(r, wanted);
  const rerun = async () => {
    const out = await act(() => startRuns(r.request));
    if (out?.length) navigate({ page: "run", id: out[0].id, job: "" });
  };
  const cancel = async () => {
    if (await act(() => post(`runs/${r.id}/cancel`))) run.reload();
  };
  return (
    <Page>
      <PageHeader
        crumb={
          <>
            <Link to={{ page: "runs", repository: r.repository }} className="hover:text-foreground">{r.repository}</Link>
            {" / "}
            <Link to={{ page: "runs", repository: "" }} className="hover:text-foreground">runs</Link>
            {` / #${r.id}`}
          </>
        }
        title={r.name || r.path}
        description={<span className="font-mono text-sm">{[r.event, refName(r.ref), shortSHA(r.head_sha), r.path].join(" · ")}</span>}
        actions={
          <>
            <StatusBadge x={r} />
            {isActive(r) ? (
              <Button onClick={cancel} disabled={busy || r.cancelling}>
                {r.cancelling ? <LoaderCircleIcon data-icon="inline-start" className="animate-spin motion-reduce:animate-none" /> : <CircleStopIcon data-icon="inline-start" />}
                {r.cancelling ? "Cancelling…" : "Cancel run"}
              </Button>
            ) : (
              <Button onClick={rerun} disabled={busy}>
                <RotateCwIcon data-icon="inline-start" />
                Re-run
              </Button>
            )}
          </>
        }
      />
      <div className="grid min-h-0 flex-1 grid-cols-[280px_minmax(0,1fr)] gap-3">
        <Card className="min-h-0 gap-0 overflow-hidden p-0">
          <CardHeader className="flex h-12 flex-none items-center border-b px-4">
            <CardTitle>Jobs</CardTitle>
            <span className="ml-auto font-mono text-xs text-faint">{r.jobs.length}</span>
          </CardHeader>
          <nav aria-label="Jobs" className="min-h-0 overflow-auto">
            {jobRows(r.jobs).map((row) =>
              row.kind === "matrix" ? (
                <div key={`matrix:${row.key}`} className="flex h-11 items-center gap-2.5 border-b px-4 text-muted-foreground">
                  <StatusIcon x={row} />
                  <span className="truncate">{row.key}</span>
                  <span className="ml-auto flex-none font-mono text-xs text-faint tabular-nums">{row.count === 1 ? "1 job" : `${row.count} jobs`}</span>
                </div>
              ) : (
                <Link
                  key={row.job.id}
                  to={{ page: "run", id: r.id, job: row.job.id }}
                  className={cn("flex h-11 items-center gap-2.5 border-b px-4 hover:bg-accent", row.leg && "pl-[34px]", row.job.id === job?.id && "bg-primary/9 hover:bg-primary/9")}
                >
                  <StatusIcon x={row.job} />
                  <span className="truncate">{row.job.name || row.job.id}</span>
                  <span className="ml-auto flex-none font-mono text-xs text-faint tabular-nums">{elapsed(row.job.started_at, row.job.completed_at)}</span>
                </Link>
              ),
            )}
          </nav>
        </Card>
        {job ? <JobPanel key={job.id} run={r} job={job} logs={logs[job.id] ?? {}} /> : <Card className="p-0"><Empty>This run has no jobs.</Empty></Card>}
      </div>
    </Page>
  );
}

/** One job: its steps, each opening to its log. A step that failed or is
 *  running starts open; a click opens or closes any of them. */
function JobPanel({ run, job, logs }: { run: Run; job: Job; logs: Record<string, LogLine[]> }) {
  const [toggled, setToggled] = useState<Record<string, boolean>>({});
  // The panel follows new lines while it's scrolled to the end.
  const scroller = useRef<HTMLDivElement>(null);
  const following = useRef(true);
  useLayoutEffect(() => {
    const el = scroller.current;
    if (el && following.current) el.scrollTop = el.scrollHeight;
  });
  const own = logs[""];
  // Queued waits on the jobs it needs, then on its runner's container.
  const { all: needs, pending } = neededJobs(run, job);
  const took = elapsed(job.started_at, job.completed_at);
  const meta = [job.runner_name, took].filter(Boolean).join(" · ");
  const waiting = job.status === "queued";
  const skipped = job.status === "completed" && job.conclusion === "skipped";
  const settingUp = job.status === "in_progress" && job.steps.length === 0 && !own;
  return (
    <Card className="min-h-0 gap-0 overflow-hidden p-0">
      <CardHeader className="flex h-12 flex-none items-center gap-2.5 border-b px-4">
        <StatusIcon x={job} />
        <CardTitle>{job.name || job.id}</CardTitle>
        <span className="ml-auto truncate font-mono text-xs text-faint">{meta}</span>
      </CardHeader>
      <div ref={scroller} onScroll={(e) => (following.current = atEnd(e.currentTarget))} className="flex min-h-0 flex-1 flex-col overflow-auto">
        {waiting && pending.length > 0 && <JobNote title={`Waiting for ${listOf(pending)}`}>{`This job starts when ${listOf(pending)} ${pending.length === 1 ? "succeeds" : "succeed"}.`}</JobNote>}
        {waiting && !pending.length && <JobNote title="Starting">The runner is starting in Docker.</JobNote>}
        {skipped && <JobNote title="Skipped">{needs.length ? `${listOf(needs)} didn't succeed, or the job's if: was false, so it didn't run.` : "The job's if: was false, so it didn't run."}</JobNote>}
        {settingUp && <JobNote title="Setting up">The runner has picked up the job.</JobNote>}
        {job.steps.map((s) => {
          const lines = logs[s.id] ?? [];
          const open = toggled[s.id] ?? opensByItself(s);
          return (
            <div key={s.id} className="flex-none">
              <button
                className="flex h-10 w-full items-center gap-2.5 border-b border-border px-4 text-left hover:bg-accent"
                aria-expanded={open}
                onClick={() => setToggled((t) => ({ ...t, [s.id]: !open }))}
              >
                <ChevronRightIcon className={cn("size-3.5 flex-none text-faint transition-transform motion-reduce:transition-none", open && "rotate-90")} />
                <StatusIcon x={s} />
                <span className="truncate">{s.name}</span>
              </button>
              {open && <LogLines lines={lines} live={s.status === "in_progress"} />}
            </div>
          );
        })}
        {own && (
          <div className="flex-none">
            <div className="flex h-10 items-center gap-2.5 border-b px-4 font-mono text-xs text-faint">github-local</div>
            <LogLines lines={own} live={false} />
          </div>
        )}
      </div>
    </Card>
  );
}

/** "a", "a and b", "a, b and c". */
function listOf(names: string[]): string {
  return names.length < 2 ? (names[0] ?? "") : `${names.slice(0, -1).join(", ")} and ${names[names.length - 1]}`;
}

function JobNote({ title, children }: { title: string; children: string }) {
  return (
    <div className="flex flex-1 flex-col items-center justify-center gap-1.5 px-6 py-8 text-center">
      <h3 className="m-0 text-md/[normal] font-medium text-foreground">{title}</h3>
      <p className="m-0 max-w-[440px] text-pretty text-muted-foreground">{children}</p>
    </div>
  );
}

const lineColor: Record<LogLine["kind"], string> = {
  group: "font-medium text-foreground",
  error: "text-destructive",
  warning: "text-warn",
  command: "text-faint",
  text: "text-muted-foreground",
};

function LogLines({ lines, live }: { lines: LogLine[]; live: boolean }) {
  if (!lines.length) return <div className="mx-px border-b bg-background px-4 py-2.5 font-mono text-sm text-faint">{live ? "Waiting for output…" : "No output."}</div>;
  return (
    <div className="mx-px border-b bg-background py-2 font-mono text-sm/5" role="log">
      {lines.map((l, i) => (
        <div key={i} className="grid grid-cols-[56px_minmax(0,1fr)] pr-4">
          <span className="pr-3.5 text-right text-faint select-none">{i + 1}</span>
          <span className={cn("whitespace-pre-wrap [overflow-wrap:anywhere]", lineColor[l.kind])}>{l.text}</span>
        </div>
      ))}
    </div>
  );
}

/** A POST to github-local's API, with an error's message as the error. */
async function post<T>(path: string, body?: unknown): Promise<T> {
  const res = await fetch(apiBase + path, { method: "POST", headers: { "Content-Type": "application/json" }, body: body === undefined ? undefined : JSON.stringify(body) });
  if (!res.ok) throw new ApiError(problem(await errorMessage(res)), res.status);
  return (await res.json()) as T;
}

/** Starts the runs a request triggers. */
async function startRuns(body: unknown): Promise<Run[]> {
  return (await post<{ runs: Run[] }>("runs", body)).runs;
}

/** The workflows of the repository at dir, read again a moment after the
 *  folder stops changing. */
function useWorkflows(dir: string): { data?: Workflows; error?: string } {
  const [state, setState] = useState<{ data?: Workflows; error?: string; for?: string }>({});
  useEffect(() => {
    const d = dir.trim();
    if (!d) return;
    let stale = false;
    const t = setTimeout(() => {
      api<Workflows>(`workflows?dir=${encodeURIComponent(d)}`).then(
        (data) => !stale && setState({ data, for: d }),
        (e: Error) => !stale && setState({ error: e.message, for: d }),
      );
    }, 250);
    return () => {
      stale = true;
      clearTimeout(t);
    };
  }, [dir]);
  return state.for === dir.trim() ? state : {};
}

const events: [string, string][] = [
  ["push", "push"],
  ["workflow_dispatch", "workflow_dispatch"],
];

// design-studio: local-stack / GitHub {"screen":"dispatch"}
function RunDialog({ dir: startDir, dirs, onClose }: { dir: string; dirs: Repository[]; onClose: () => void }) {
  const [dir, setDir] = useState(startDir);
  const [event, setEvent] = useState("push");
  const [wf, setWf] = useState("");
  const [ref, setRef] = useState("");
  const [inputs, setInputs] = useState<Record<string, string>>({});
  const [failed, setFailed] = useState("");
  const [busy, setBusy] = useState(false);
  const found = useWorkflows(dir);
  const wfs = workflowsOn(found.data?.workflows ?? [], event);
  const chosen = wfs.find((w) => w.path === wf);
  const declared = chosen?.inputs ?? [];
  const blocked = found.data ? blockedReason(wfs, wf) : "";
  const missing = missingInputs(declared, inputs);
  const canRun = !!found.data && wfs.length > 0 && !blocked && !missing.length && (event !== "workflow_dispatch" || !!chosen) && !busy;

  // A dispatch runs one workflow: the first one it can, until one is picked.
  useEffect(() => {
    if (event !== "workflow_dispatch" || chosen || !wfs.length) return;
    const first = wfs.find((w) => !w.unsupported) ?? wfs[0];
    setWf(first.path);
    setInputs(initialInputs(first.inputs));
  }, [event, chosen, wfs]);

  const pick = (path: string) => {
    setWf(path);
    setInputs(initialInputs(wfs.find((w) => w.path === path)?.inputs));
  };
  const run = async () => {
    setBusy(true);
    setFailed("");
    try {
      const runs = await startRuns(runRequest({ dir, event, workflow: wf, ref, inputs }));
      onClose();
      if (runs.length === 1) navigate({ page: "run", id: runs[0].id, job: "" });
      else navigate({ page: "runs", repository: runs[0]?.repository ?? "" });
    } catch (e) {
      setFailed((e as Error).message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <AppDialog
      title="Run a workflow"
      onClose={onClose}
      className="sm:max-w-[560px]"
      actions={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button variant="default" disabled={!canRun} onClick={run}>
            <PlayIcon data-icon="inline-start" />
            Run
          </Button>
        </>
      }
    >
      <FieldGroup>
        <Field>
          <FieldLabel htmlFor="run-dir">repository folder</FieldLabel>
          <Input
            id="run-dir"
            className="font-mono"
            value={dir}
            onChange={(e) => {
              setDir(e.target.value);
              setWf("");
              setInputs({});
            }}
            list="run-dirs"
            spellCheck={false}
            placeholder="/path/to/repository"
            aria-invalid={!!found.error}
          />
          <datalist id="run-dirs">
            {dirs.map((d) => <option key={d.dir} value={d.dir}>{d.name}</option>)}
          </datalist>
          {found.data && (
            <span className="flex items-center gap-2 font-mono text-sm text-muted-foreground">
              <CircleCheckIcon className="size-3.5 text-ok" />
              {found.data.repository} · on {found.data.branch}
            </span>
          )}
          {found.error && <p role="alert" className="m-0 text-sm text-destructive">{problem(found.error)}</p>}
        </Field>
        {found.data && (
          <>
            <Field>
              <FieldLabel>event</FieldLabel>
              <Segmented label="Event" options={events} value={event} onChange={(v) => { setEvent(v); setWf(""); setInputs({}); }} full />
            </Field>
            <div className="grid grid-cols-2 gap-3">
              <Field>
                <FieldLabel htmlFor="run-workflow">workflow</FieldLabel>
                <Select value={wf} onValueChange={(v) => pick(v ?? "")} disabled={!wfs.length}>
                  <SelectTrigger id="run-workflow">
                    <SelectValue>{(v: string) => (v ? workflowLabel(wfs.find((w) => w.path === v) ?? { path: v, name: "", events: [] }) : "All that run on push")}</SelectValue>
                  </SelectTrigger>
                  <SelectContent>
                    {event === "push" && <SelectItem value="">All that run on push</SelectItem>}
                    {wfs.map((w) => <SelectItem key={w.path} value={w.path}>{workflowLabel(w)}</SelectItem>)}
                  </SelectContent>
                </Select>
              </Field>
              <Field>
                <FieldLabel htmlFor="run-ref">branch</FieldLabel>
                <Input id="run-ref" className="font-mono" value={ref} onChange={(e) => setRef(e.target.value)} placeholder={found.data.branch} spellCheck={false} />
              </Field>
            </div>
            {!wfs.length && <p className="m-0 text-sm text-muted-foreground">No workflow in {found.data.dir} runs on {event}.</p>}
            {blocked && <p role="alert" className="m-0 text-sm text-destructive">{blocked}</p>}
            {declared.length > 0 && (
              <div className="flex flex-col gap-3 border-t pt-3.5">
                {declared.map((i) => <InputField key={i.name} input={i} value={inputs[i.name] ?? ""} onChange={(v) => setInputs((x) => ({ ...x, [i.name]: v }))} />)}
              </div>
            )}
          </>
        )}
        {failed && <p role="alert" className="m-0 text-sm text-destructive [overflow-wrap:anywhere]">{problem(failed)}</p>}
      </FieldGroup>
    </AppDialog>
  );
}

/** One workflow_dispatch input: a list for a choice, true or false for a
 *  boolean, else a text box. */
function InputField({ input: i, value, onChange }: { input: WorkflowInput; value: string; onChange: (v: string) => void }) {
  const id = `run-input-${i.name}`;
  return (
    <Field>
      <FieldLabel htmlFor={id}>
        {i.name}
        {i.required && <span className="text-destructive" aria-label="required"> *</span>}
      </FieldLabel>
      {i.type === "choice" ? (
        <Select value={value} onValueChange={(v) => onChange(v ?? "")}>
          <SelectTrigger id={id} className="font-mono">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {(i.options ?? []).map((o) => <SelectItem key={o} value={o} className="font-mono">{o}</SelectItem>)}
          </SelectContent>
        </Select>
      ) : i.type === "boolean" ? (
        <div className="w-[200px]">
          <Segmented label={i.name} options={[["true", "true"], ["false", "false"]]} value={value === "true" ? "true" : "false"} onChange={onChange} full />
        </div>
      ) : (
        <Input id={id} className="font-mono" value={value} onChange={(e) => onChange(e.target.value)} placeholder={i.default ?? ""} spellCheck={false} />
      )}
      {i.description && <FieldDescription>{i.description}</FieldDescription>}
    </Field>
  );
}
