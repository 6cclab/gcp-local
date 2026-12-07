// design-studio: local-stack / Console {"screen":"overview"}
// design-studio: local-stack / Console {"screen":"aws-overview"}
// The overview: errors, containers and state on disk over a window; the
// services; containers by memory; recent log entries.

import { ClockIcon, ContainerIcon, HardDriveIcon, TriangleAlertIcon } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { api, gcp, port, useFetch } from "../api";
import { Segmented } from "@/components/segmented";
import { useApp } from "../App";
import { awsLine, errorPattern, logsPath, type AwsLogEntry } from "../lib/awslogs";
import { clock, gcpLine, topOf, withSince, type Line, type LogEntry } from "../lib/logs";
import { containerLabel, countsOf, inWindow, managedCounts, meter, perMinute, size, sizeText, spark, summaryPath, uptime, windowMinutes, type ContainerStat, type Sample, type Window } from "../lib/overview";
import { scopeLabel, type Scope } from "../lib/routes";
import { meta } from "../lib/services";
import { managedByService, serviceOf } from "../lib/terraform";
import { Link, navigate } from "../ui";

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
    <main className="main">
      <div className="head" style={{ alignItems: "center" }}>
        <h1>Overview</h1>
        {samples.length > 0 && (
          <span className="chip plain">
            <ClockIcon />
            up {uptime(started, now)}
          </span>
        )}
        <div className="spacer"></div>
        <Segmented label="Time range" options={[["15m", "15 min"], ["1h", "1 h"], ["start", "Since start"]]} value={win} onChange={setWin} />
      </div>
      <div className="stats">
        {stats.map((st) => {
          const sp = spark(st.vals.length ? st.vals : [0]);
          return (
            <div key={st.id} className="stat" onClick={st.to ? () => navigate(st.to) : undefined} style={st.to ? { cursor: "pointer" } : undefined} data-testid={`stat-${st.id}`}>
              <div className="stat-top">
                <div>
                  <div className="big">
                    {st.value}
                    <span className="unit">{st.unit}</span>
                  </div>
                  <div className="slabel">{st.label}</div>
                </div>
                <st.icon />
              </div>
              <div className="stat-bot">
                <span className={`chip ${st.tone}`}>{st.delta}</span>
                <svg width="132" height="44" aria-hidden="true">
                  <polygon points={sp.area} fill="rgba(255,255,255,0.05)"></polygon>
                  <polyline points={sp.line} fill="none" stroke={st.stroke} strokeWidth="1.5"></polyline>
                </svg>
              </div>
            </div>
          );
        })}
      </div>
      <div className="ov">
        <section className="panel">
          <div className="ph">
            <h2>Services</h2>
            <span className="spacer"></span>
            <Segmented label="Services to show" options={[["all", "All"], ["resources", "With resources"], ["docker", "Need Docker"]]} value={filter} onChange={setFilter} />
          </div>
          <div className="table scroll">
            <div className="tr th">
              <span>service</span>
              <span>api</span>
              <span className="r">port</span>
              <span>status</span>
              <span className="r">resources</span>
              <span className="r">terraform</span>
            </div>
            {rows.map((s) => (
              <div key={s.name} className="tr click" onClick={() => s.name !== "gateway" && navigate({ page: "service", scope, service: s.name })}>
                <span className="svc">
                  <s.meta.icon />
                  <span className="ell">{s.meta.title}</span>
                </span>
                <span className="mono faint ell">{s.meta.api}</span>
                <span className="mono num r muted">{port(s.url)}</span>
                <span>
                  <span className={`chip ${s.status === "ok" ? "ok" : "bad"}`}>{s.status}</span>
                </span>
                <span className="mono num r">{s.count === null ? "—" : s.count}</span>
                <span className="mono num r faint">{s.tf === null ? "—" : s.tf}</span>
              </div>
            ))}
          </div>
        </section>
        <div className="side">
          <section className="panel">
            <div className="ph">
              <h2>Containers</h2>
              <span className="meta">{containers.length} running, by memory</span>
            </div>
            {metrics.data?.dockerError && <div className="empty err">{metrics.data.dockerError}</div>}
            {!metrics.data?.dockerError && containers.length === 0 && <div className="empty">No containers yet. Emulators and functions start with their first request.</div>}
            {containers.slice(0, 7).map((c) => (
              <div key={c.name} className="ctr" title={c.name}>
                <span className="ell">
                  <span className="mono">{containerLabel(c)}</span> <span className="k">{c.kind}</span>
                </span>
                <span className="meter">
                  {meter(c.memoryMB, containers[0].memoryMB).map((on, i) => (
                    <i key={i} className={on ? "on" : ""}></i>
                  ))}
                </span>
                <span className="mono num r muted">{Math.round(c.memoryMB)} MB</span>
              </div>
            ))}
          </section>
          <section className="panel" style={{ flex: 1 }}>
            <div className="ph">
              <h2>Recent logs</h2>
              <Link to={{ page: "logs", scope, filter: "" }} className="chip plain" style={{ marginLeft: "auto" }}>
                live
              </Link>
            </div>
            <div className="scroll">
              {(recent.data ?? []).map((e, i) => (
                <div key={e.id || i} className="log">
                  <span className="t">{clock(e.at)}</span>
                  <span className="ell">
                    <b>{e.source}</b> {e.text}
                  </span>
                </div>
              ))}
              {recent.data && recent.data.length === 0 && <div className="empty">No log entries in {scopeLabel(scope)} yet.</div>}
              {recent.error && <div className="empty err">{recent.error}</div>}
            </div>
          </section>
        </div>
      </div>
    </main>
  );
}
