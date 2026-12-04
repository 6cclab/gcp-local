// The overview's numbers: sparklines, windows, counts per service.

import type { Scope } from "./routes";

export interface Sample {
  at: string;
  containers: number;
  memoryMB: number;
  stateBytes: number;
}

export type Window = "15m" | "1h" | "start";

export const windowMinutes: Record<Window, number> = { "15m": 15, "1h": 60, start: Infinity };

/** The samples in a window ending at `now`. */
export function inWindow(samples: Sample[], w: Window, now: Date): Sample[] {
  const from = now.getTime() - windowMinutes[w] * 60_000;
  return samples.filter((s) => new Date(s.at).getTime() >= from);
}

/** A sparkline's points, as steps (one flat segment per value), in a box
 *  of w×h; the area polygon closes it to the bottom. Same shape as the
 *  design's. */
export function spark(vals: number[], w = 132, h = 44): { line: string; area: string } {
  if (vals.length === 0) return { line: "", area: "" };
  const min = Math.min(...vals);
  const range = Math.max(...vals) - min || 1;
  const step = w / vals.length;
  const pts: string[] = [];
  vals.forEach((v, i) => {
    const y = (h - 3 - ((v - min) / range) * (h - 10)).toFixed(1);
    pts.push(`${(i * step).toFixed(1)},${y}`, `${((i + 1) * step).toFixed(1)},${y}`);
  });
  return { line: pts.join(" "), area: `0,${h} ${pts.join(" ")} ${w},${h}` };
}

/** Counts of timestamps per minute over the last `minutes` minutes, oldest
 *  first: the errors card's sparkline. */
export function perMinute(times: string[], minutes: number, now: Date): number[] {
  const out = new Array(Math.max(1, minutes)).fill(0);
  const end = now.getTime();
  for (const t of times) {
    const age = Math.floor((end - new Date(t).getTime()) / 60_000);
    if (age >= 0 && age < out.length) out[out.length - 1 - age]++;
  }
  return out;
}

/** "412 MB", "1.2 GB", "18 KB": sizes as the cards show them, value and
 *  unit apart. */
export function size(bytes: number): { value: string; unit: string } {
  const units = ["B", "KB", "MB", "GB", "TB"];
  let v = bytes;
  let i = 0;
  while (Math.abs(v) >= 1000 && i < units.length - 1) {
    v /= 1000;
    i++;
  }
  return { value: Math.abs(v) >= 100 || i === 0 ? Math.round(v).toString() : v.toFixed(1), unit: units[i] };
}

export function sizeText(bytes: number): string {
  const s = size(bytes);
  return `${s.value} ${s.unit}`;
}

/** "2 h 14 min", "9 min", "40 s". */
export function uptime(since: Date, now: Date): string {
  const s = Math.max(0, Math.floor((now.getTime() - since.getTime()) / 1000));
  if (s < 60) return `${s} s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m} min`;
  return `${Math.floor(m / 60)} h ${m % 60} min`;
}

/** The 10-segment meter of a value against the largest: at least one
 *  segment for anything above zero. */
export function meter(v: number, max: number): boolean[] {
  const on = max > 0 ? Math.max(v > 0 ? 1 : 0, Math.round((v / max) * 10)) : 0;
  return Array.from({ length: 10 }, (_, i) => i < on);
}

/** How many resources each service holds, from the summary the console API
 *  returns (one section per kind of resource). */
const sections: Record<string, string[]> = {
    storage: ["Buckets"],
    pubsub: ["Topics", "Subs"],
    secretmanager: ["Secrets"],
    iam: ["Accounts"],
    functions: ["Functions"],
    run: ["Services", "RunJobs"],
    firestore: ["Firestore"],
    bigtable: ["Bigtable"],
    compute: ["LBs"],
    tasks: ["Queues"],
    scheduler: ["Jobs"],
    kms: ["Keys"],
    artifactregistry: ["Repos"],
    eventarc: ["Triggers"],
    logging: ["Logs"],
    monitoring: ["Metrics"],
    dns: ["Zones"],
    redis: ["Instances"],
    sql: ["SQL"],
    spanner: ["Spanner"],
    bigquery: ["BigQuery"],
    workflows: ["Workflows"],
    alloydb: ["AlloyDB"],
};

function rows(summary: Record<string, unknown>, svc: string): Record<string, unknown>[] {
  return (sections[svc] ?? []).flatMap((k) => ((summary[k] as { Rows?: Record<string, unknown>[] } | undefined)?.Rows ?? []));
}

export function resourceCounts(summary: Record<string, unknown>): Record<string, number> {
  const out: Record<string, number> = {};
  for (const svc of Object.keys(sections)) out[svc] = rows(summary, svc).length;
  const kinds = (summary.Datastore as { Kinds?: unknown[] } | undefined)?.Kinds;
  out.datastore = kinds?.length ?? 0;
  return out;
}

/** Where a scope's summary is in the console API. */
export function summaryPath(scope: Scope): string {
  return scope.cloud === "gcp" ? `projects/${scope.project}/summary` : `accounts/${scope.account}/regions/${scope.region}/summary`;
}

/** How many resources each service holds, from either cloud's summary: GCP's
 *  has a section per kind of resource, AWS's the counts themselves. */
export function countsOf(scope: Scope, summary: Record<string, unknown>): Record<string, number> {
  return scope.cloud === "gcp" ? resourceCounts(summary) : ((summary.counts as Record<string, number> | undefined) ?? {});
}

export interface ContainerStat {
  name: string;
  kind: string;
  labels?: Record<string, string>;
  memoryMB: number;
}

/** What a container runs, by its labels: the function, service, job or
 *  instance's id, else its name without gcp-local's prefix and state key. */
export function containerLabel(c: ContainerStat): string {
  const l = c.labels ?? {};
  for (const k of ["gcp-local.function", "gcp-local.service", "gcp-local.execution"]) {
    if (l[k]) return l[k].split("/").pop()!;
  }
  return c.name.replace(/^(gcp|aws)-local-[a-z]+-[0-9a-f]{8}-?/, "") || c.kind || c.name;
}

/** How many of each service's resources (as counted above) Terraform
 *  manages: rows whose name or id is a Terraform resource's id, name or
 *  email in the same service. */
export function managedCounts(summary: Record<string, unknown>, tf: { type: string; attributes: Record<string, unknown> }[], serviceOf: (t: string) => string): Record<string, number> {
  const out: Record<string, number> = {};
  for (const svc of Object.keys(sections)) {
    const mine = tf.filter((r) => serviceOf(r.type) === svc);
    out[svc] = rows(summary, svc).filter((row) => {
      const id = String(row.Name ?? row.name ?? row.ID ?? row.Email ?? "");
      if (!id) return false;
      return mine.some((r) => {
        const a = r.attributes;
        if (a.id === id || a.name === id || a.email === id) return true;
        return !id.includes("/") && typeof a.id === "string" && a.id.endsWith("/" + id);
      });
    }).length;
  }
  return out;
}
