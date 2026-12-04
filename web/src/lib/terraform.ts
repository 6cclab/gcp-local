// What Terraform manages (GET /_local-stack/api/v1/terraform), matched to
// the resources the console shows, and what the next apply would undo.

import type { Obj } from "./edit";
import { apiRoot } from "./catalog";

export interface TFResource {
  address: string;
  dir: string;
  type: string;
  attributes: Record<string, string | number | boolean>;
}

/** Terraform resource types by the local-stack service that serves them. */
const prefixes: [string, string][] = [
  ["google_storage_", "storage"],
  ["google_pubsub_", "pubsub"],
  ["google_cloudfunctions2_", "functions"],
  ["google_cloudfunctions_", "functions"],
  ["google_service_account", "iam"],
  ["google_project_iam_custom_role", "iam"],
  ["google_secret_manager_", "secretmanager"],
  ["google_cloud_run_", "run"],
  ["google_firestore_", "firestore"],
  ["google_compute_", "compute"],
  ["google_cloud_tasks_", "tasks"],
  ["google_cloud_scheduler_", "scheduler"],
  ["google_kms_", "kms"],
  ["google_artifact_registry_", "artifactregistry"],
  ["google_eventarc_", "eventarc"],
  ["google_logging_", "logging"],
  ["google_monitoring_", "monitoring"],
  ["google_dns_", "dns"],
  ["google_redis_", "redis"],
  ["google_sql_", "sql"],
  ["google_spanner_", "spanner"],
  ["google_bigtable_", "bigtable"],
  ["google_datastore_", "datastore"],
  ["google_bigquery_", "bigquery"],
];

export function serviceOf(tfType: string): string {
  return prefixes.find(([p]) => tfType.startsWith(p))?.[1] ?? "";
}

const pathOf = (u: string) => u.replace(/^[a-z]+:\/\/[^/]+/, "");
const relOf = (p: string) => p.slice(apiRoot(p).length);

/** The Terraform resource that manages a resource, if any. getPath is the
 *  resource's own URL path ("/v1/projects/p/topics/t"); typeName is its
 *  catalog type's name ("topics"), to tell apart short ids that repeat
 *  across types (an instance and a database both named "orders"). */
export function managedBy(rs: TFResource[], service: string, typeName: string, getPath: string, item: Obj): TFResource | undefined {
  const rel = relOf(getPath); // "projects/p/topics/t", "b/my-bucket"
  const self = typeof item.selfLink === "string" ? relOf(pathOf(item.selfLink)) : "";
  const singular = typeName.toLowerCase().replace(/ies$/, "y").replace(/s$/, "");
  return rs.find((r) => {
    if (serviceOf(r.type) !== service) return false;
    const id = String(r.attributes.id ?? "");
    const tfSelf = typeof r.attributes.self_link === "string" ? relOf(pathOf(r.attributes.self_link)) : "";
    if (id.includes("/") && (id === rel || id === item.name)) return true;
    if (tfSelf && (tfSelf === rel || tfSelf === self)) return true;
    // A short id ("my-bucket"): the same last segment, on a resource type
    // whose name ends like the catalog type's.
    if (id && !id.includes("/") && rel.endsWith("/" + id)) {
      return r.type.replace(/_/g, "").endsWith(singular.toLowerCase());
    }
    return false;
  });
}

/** "ackDeadlineSeconds" → "ack_deadline_seconds". */
export function snake(s: string): string {
  return s.replace(/([a-z0-9])([A-Z])/g, "$1_$2").toLowerCase();
}

export interface Drift {
  field: string; // the API's name
  attribute: string; // Terraform's
  from: string | number | boolean; // what Terraform has
  to: unknown; // what the edit sets
}

/** The changed fields Terraform has a value for: the next apply sets each
 *  back, if the configuration sets it. */
export function drift(r: TFResource, changed: string[], after: Obj): { drift: Drift[]; unknown: string[] } {
  const out: Drift[] = [];
  const unknown: string[] = [];
  for (const f of changed) {
    const a = snake(f);
    if (a in r.attributes) out.push({ field: f, attribute: a, from: r.attributes[a], to: after[f] });
    else unknown.push(f);
  }
  return { drift: out, unknown };
}

/** One HCL value, as a configuration would write it. */
export function hclValue(v: unknown): string {
  if (typeof v === "string") return JSON.stringify(v);
  if (typeof v === "number" || typeof v === "boolean") return String(v);
  if (v === undefined || v === null) return "null";
  return JSON.stringify(v);
}

/** The lines of HCL that change: removed, then added, aligned on "=". */
export function hclDiff(ds: Drift[]): { removed: string[]; added: string[] } {
  const width = Math.max(0, ...ds.map((d) => d.attribute.length));
  const line = (d: Drift, v: unknown) => `  ${d.attribute.padEnd(width)} = ${hclValue(v)}`;
  return { removed: ds.map((d) => line(d, d.from)), added: ds.map((d) => line(d, d.to)) };
}
