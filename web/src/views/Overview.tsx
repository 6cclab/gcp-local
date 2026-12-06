// design-studio: local-stack / Console {"screen":"overview"}
// design-studio: local-stack / Console {"screen":"aws-overview"}
// The overview: errors, containers and state on disk over a window; the
// services; containers by memory; recent log entries.

import { ClockIcon, ContainerIcon, HardDriveIcon, TriangleAlertIcon } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { api, gcp, port, useFetch } from "../api";
import { LogLine } from "@/components/log-line";
import { Page, PageHeader } from "@/components/page";
import { Badge } from "@/components/ui/badge";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { cn } from "@/lib/utils";
import { Segmented } from "@/components/segmented";
import { useApp } from "../App";
import { awsLine, errorPattern, logsPath, type AwsLogEntry } from "../lib/awslogs";
import { clock, gcpLine, topOf, withSince, type Line, type LogEntry } from "../lib/logs";
import { containerLabel, countsOf, inWindow, managedCounts, meter, perMinute, size, sizeText, spark, summaryPath, uptime, windowMinutes, type ContainerStat, type Sample, type Window } from "../lib/overview";
import { href, scopeLabel, type Scope } from "../lib/routes";
import { meta } from "../lib/services";
import { managedByService, serviceOf } from "../lib/terraform";
import { navigate, routeClick } from "../ui";

interface MetricsReport {
  samples: Sample[];
  containers: ContainerStat[];
  dockerError?: string;
}

const needDocker = new Set(["functions", "run", "firestore", "datastore", "bigtable", "spanner", "bigquery", "alloydb", "redis", "sql", "dynamodb", "lambda"]);

/** Log lines from the scope's cloud: its error entries since a time, or its latest. */
async function readLines(scope: Scope, what: { errorsSince: Date; limit: number } | { limit: number }): Promise<Line[]> {
  if (scope.cloud === "aws") {
    const q = "errorsSince" in what ? { filter: errorPattern, since: what.errorsSince.getTime(), limit: what.limit } : { limit: what.limit };
    const res = await api<{ entries: AwsLogEntry[] }>(logsPath(scope, q));
    return res.entries.map(awsLine);
  }
  const filter = "errorsSince" in what ? withSince("severity>=ERROR", what.errorsSince) : undefined;
  const res = await gcp<{ entries?: LogEntry[] }>("logging", "/v2/entries:list", "POST", { resourceNames: [`projects/${scope.project}`], ...(filter ? { filter } : {}), orderBy: "timestamp desc", pageSize: what.limit });
  return (res.entries ?? []).map(gcpLine);
}
/** Re-renders every `ms`, for the numbers that move on their own. */
function useTick(ms: number) {
  const [n, setN] = useState(0);
  useEffect(() => {
    const t = setInterval(() => setN((x) => x + 1), ms);
    return () => clearInterval(t);
  }, [ms]);
  return n;
}

export function Overview() {
  const { scope, services, terraform } = useApp();
  const [win, setWin] = useState<Window>("1h");
  const [filter, setFilter] = useState<"all" | "resources" | "docker">("all");
  const tick = useTick(10_000);
  const now = useMemo(() => new Date(), [tick, win]); // eslint-disable-line react-hooks/exhaustive-deps
  const metrics = useFetch(() => api<MetricsReport>("metrics"), [tick]);
  const summary = useFetch(() => api<Record<string, unknown>>(summaryPath(scope)), [JSON.stringify(scope)]);
  const samples = metrics.data?.samples ?? [];
  const started = samples.length ? new Date(samples[0].at) : now;
  const minutes = win === "start" ? Math.max(1, Math.ceil((now.getTime() - started.getTime()) / 60_000)) : windowMinutes[win];
  const since = new Date(now.getTime() - minutes * 60_000);
  const errors = useFetch(() => readLines(scope, { errorsSince: since, limit: 1000 }), [JSON.stringify(scope), tick, minutes]);
  const recent = useFetch(() => readLines(scope, { limit: 8 }), [JSON.stringify(scope), tick]);

  const logsUrl = href({ page: "logs", scope, filter: "" });
  const counts = summary.data ? countsOf(scope, summary.data) : {};
  const tf = scope.cloud === "aws" ? managedByService(terraform) : summary.data ? managedCounts(summary.data, terraform, serviceOf) : {};
  const rows = services
    .map((s) => ({ ...s, meta: meta(s.name), count: s.name === "gateway" ? null : counts[s.name] ?? 0, tf: s.name === "gateway" ? null : tf[s.name] ?? 0 }))
    .filter((s) => filter === "all" || (filter === "resources" ? (s.count ?? 0) > 0 : needDocker.has(s.name)))
    .sort((a, b) => Number(a.status === "ok") - Number(b.status === "ok"));

  const shown = inWindow(samples, win, now);
  const latest = samples[samples.length - 1];
  const errorEntries = errors.data ?? [];
  const containers = [...(metrics.data?.containers ?? [])].sort((a, b) => b.memoryMB - a.memoryMB);
  const memTotal = containers.reduce((n, c) => n + c.memoryMB, 0);
  const windowText = { "15m": "last 15 minutes", "1h": "last hour", start: "since start" }[win];
  const growth = shown.length ? (latest?.stateBytes ?? 0) - shown[0].stateBytes : 0;
  const state = size(latest?.stateBytes ?? 0);
  const top = topOf(errorEntries);

  const stats = [
    {
      value: String(errorEntries.length), unit: "", label: `Errors in logs, ${windowText}`, id: "triangle-alert", icon: TriangleAlertIcon,
      tone: errorEntries.length ? "bad" : "plain", delta: errorEntries.length ? `from ${top}` : "none",
      vals: perMinute(errorEntries.map((e) => e.at), Math.min(minutes, 120), now), stroke: "#f06a72",
      to: { page: "logs" as const, scope, filter: scope.cloud === "aws" ? errorPattern : "severity>=ERROR" },
    },
    {
      value: String(containers.length), unit: "", label: "Containers running", id: "container", icon: ContainerIcon, tone: "plain",
      delta: metrics.data?.dockerError ? "Docker isn't answering" : `${(memTotal / 1024).toFixed(1)} GB memory`,
      vals: shown.map((s) => s.containers), stroke: "#6b6b76",
    },
    {
      value: state.value, unit: state.unit, label: "State on disk", id: "hard-drive", icon: HardDriveIcon, tone: "plain",
      delta: `${growth >= 0 ? "+" : "−"}${sizeText(Math.abs(growth))} ${win === "start" || shown[0] === samples[0] ? "since start" : `in ${win === "1h" ? "1 h" : "15 min"}`}`,
      vals: shown.map((s) => s.stateBytes), stroke: "#6b6b76",
    },
  ];

  return (
    <Page>
      <div className="flex flex-none items-center gap-3">
        <PageHeader title="Overview" />
        {samples.length > 0 && (
          <Badge>
            <ClockIcon />
            up {uptime(started, now)}
          </Badge>
        )}
        <Segmented className="ml-auto" label="Time range" options={[["15m", "15 min"], ["1h", "1 h"], ["start", "Since start"]]} value={win} onChange={setWin} />
      </div>
      <div className="grid flex-none grid-cols-3 gap-3">
        {stats.map((st) => {
          const sp = spark(st.vals.length ? st.vals : [0]);
          return (
            <Card key={st.id} className={cn("gap-3.5 px-4 pt-4 pb-3.5", st.to && "cursor-pointer")} onClick={st.to ? () => navigate(st.to) : undefined} data-testid={`stat-${st.id}`}>
              <div className="flex items-start justify-between">
                <div>
                  <div className="font-display text-4xl font-medium tracking-[-0.01em] tabular-nums">
                    {st.value}
                    <span className="ml-1 text-[22px] text-muted-foreground">{st.unit}</span>
                  </div>
                  <div className="mt-1.5 text-muted-foreground">{st.label}</div>
                </div>
                <st.icon className="size-[17px] flex-none text-muted-foreground" />
              </div>
              <div className="flex h-11 items-end justify-between">
                <Badge variant={st.tone === "bad" ? "destructive" : "outline"}>{st.delta}</Badge>
                <svg width="132" height="44" aria-hidden="true">
                  <polygon points={sp.area} fill="rgba(255,255,255,0.05)"></polygon>
                  <polyline points={sp.line} fill="none" stroke={st.stroke} strokeWidth="1.5"></polyline>
                </svg>
              </div>
            </Card>
          );
        })}
      </div>
      <div className="grid min-h-0 flex-1 grid-cols-[1fr_360px] gap-3">
        <Card>
          <CardHeader>
            <CardTitle>Services</CardTitle>
            <CardAction>
              <Segmented label="Services to show" options={[["all", "All"], ["resources", "With resources"], ["docker", "Need Docker"]]} value={filter} onChange={setFilter} />
            </CardAction>
          </CardHeader>
          <CardContent>
            <Table aria-label="Services">
              <colgroup>
                <col />
                <col className="w-[152px]" />
                <col className="w-[76px]" />
                <col className="w-[108px]" />
                <col className="w-[96px]" />
                <col className="w-[94px]" />
              </colgroup>
              <TableHeader>
                <TableRow className="h-[30px]">
                  <TableHead className="h-[30px]">service</TableHead>
                  <TableHead className="h-[30px]">api</TableHead>
                  <TableHead className="h-[30px] text-right">port</TableHead>
                  <TableHead className="h-[30px]">status</TableHead>
                  <TableHead className="h-[30px] text-right">resources</TableHead>
                  <TableHead className="h-[30px] text-right">terraform</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {rows.map((s) => (
                  <TableRow key={s.name} className="h-[30px] cursor-pointer hover:bg-accent" onClick={() => s.name !== "gateway" && navigate({ page: "service", scope, service: s.name })}>
                    <TableCell>
                      <span className="flex min-w-0 items-center gap-2.5">
                        <s.meta.icon className="size-[15px] flex-none text-muted-foreground" />
                        <span className="truncate">{s.meta.title}</span>
                      </span>
                    </TableCell>
                    <TableCell className="font-mono text-faint">{s.meta.api}</TableCell>
                    <TableCell className="text-right font-mono text-muted-foreground tabular-nums">{port(s.url)}</TableCell>
                    <TableCell><Badge variant={s.status === "ok" ? "ok" : "destructive"} size="sm">{s.status}</Badge></TableCell>
                    <TableCell className="text-right font-mono tabular-nums">{s.count === null ? "—" : s.count}</TableCell>
                    <TableCell className="text-right font-mono text-faint tabular-nums">{s.tf === null ? "—" : s.tf}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </CardContent>
        </Card>
        <div className="flex min-h-0 flex-col gap-3">
          <Card>
            <CardHeader>
              <CardTitle>Containers</CardTitle>
              <CardDescription className="ml-auto">{containers.length} running, by memory</CardDescription>
            </CardHeader>
            {metrics.data?.dockerError && <Empty tone="error" role={undefined}>{metrics.data.dockerError}</Empty>}
            {!metrics.data?.dockerError && containers.length === 0 && <Empty>No containers yet. Emulators and functions start with their first request.</Empty>}
            {containers.slice(0, 7).map((c) => (
              <div key={c.name} className="grid h-[38px] grid-cols-[minmax(0,1fr)_52px_60px] items-center gap-3 border-b px-4 last:border-b-0" title={c.name}>
                <span className="truncate">
                  <span className="font-mono">{containerLabel(c)}</span> <span className="font-mono text-xs/[normal] text-faint">{c.kind}</span>
                </span>
                <span className="inline-flex items-center gap-0.5">
                  {meter(c.memoryMB, containers[0].memoryMB).map((on, i) => (
                    <i key={i} className={cn("h-3 w-[3px] rounded-[1px]", on ? "bg-[#a9a9b4]" : "bg-[#2a2a31]")} />
                  ))}
                </span>
                <span className="text-right font-mono text-muted-foreground tabular-nums">{Math.round(c.memoryMB)} MB</span>
              </div>
            ))}
          </Card>
          <Card className="flex-1">
            <CardHeader>
              <CardTitle>Recent logs</CardTitle>
              <CardAction>
                <Badge render={<a href={logsUrl} onClick={routeClick(logsUrl)} />}>live</Badge>
              </CardAction>
            </CardHeader>
            <CardContent>
              {(recent.data ?? []).map((e, i) => (
                <LogLine key={e.id || i} time={clock(e.at)} source={e.source}>{e.text}</LogLine>
              ))}
              {recent.data && recent.data.length === 0 && <Empty><span>No log entries in {scopeLabel(scope)} yet.</span></Empty>}
              {recent.error && <Empty tone="error" role={undefined}>{recent.error}</Empty>}
            </CardContent>
          </Card>
        </div>
      </div>
    </Page>
  );
}
