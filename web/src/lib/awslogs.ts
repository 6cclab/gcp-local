// CloudWatch Logs events as the console shows them, and the query that reads
// them (GET api/v1/accounts/A/regions/R/logs).

import type { Line } from "./logs";
import type { Scope } from "./routes";

export interface AwsLogEntry {
  group: string;
  stream: string;
  timestamp: number; // milliseconds since the epoch
  message: string;
  id: string;
}

/** The filter pattern that finds errors in the overview: any of these words. */
export const errorPattern = "?ERROR ?Error ?Exception ?FATAL";

/** The logs query for a scope: the events matching a filter pattern since a
 *  time (epoch milliseconds), newest first, up to a limit; one group, or
 *  every group when none is named. */
export function logsPath(scope: Scope, q: { filter?: string; since?: number; limit?: number; group?: string }): string {
  const p = new URLSearchParams();
  if (q.filter) p.set("filter", q.filter);
  if (q.since) p.set("since", String(Math.round(q.since)));
  if (q.limit) p.set("limit", String(q.limit));
  if (q.group) p.set("group", q.group);
  const s = p.toString();
  const base = scope.cloud === "aws" ? `accounts/${encodeURIComponent(scope.account)}/regions/${encodeURIComponent(scope.region)}` : "";
  return `${base}/logs${s ? "?" + s : ""}`.replace(/^\//, "");
}

export function awsLine(e: AwsLogEntry): Line {
  return { id: e.id, at: new Date(e.timestamp).toISOString(), source: e.group, text: e.message.replace(/\s+$/, "") };
}

/** "14:33:10", in the browser's time zone. */
export function awsClock(ms: number): string {
  return new Date(ms).toLocaleTimeString("en-GB", { hour12: false });
}
