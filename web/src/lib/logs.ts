// Cloud Logging entries as the console shows them, and the filters it
// builds.

export interface LogEntry {
  logName?: string;
  severity?: string;
  timestamp?: string;
  receiveTimestamp?: string;
  insertId?: string;
  textPayload?: string;
  jsonPayload?: Record<string, unknown>;
  protoPayload?: Record<string, unknown>;
  resource?: { type?: string; labels?: Record<string, string> };
  labels?: Record<string, string>;
  httpRequest?: { requestMethod?: string; requestUrl?: string; status?: number; latency?: string };
}

/** A log entry as the overview lists it, from either cloud's logs. */
export interface Line {
  id: string;
  at: string; // ISO time
  source: string;
  text: string;
}

export function gcpLine(e: LogEntry): Line {
  return { id: e.insertId ?? "", at: e.timestamp ?? "", source: source(e), text: message(e) };
}

/** The source with the most lines, for the errors card. */
export function topOf(lines: Line[]): string {
  const n = new Map<string, number>();
  for (const l of lines) n.set(l.source, (n.get(l.source) ?? 0) + 1);
  let best = "";
  for (const [k, v] of n) if (!best || v > n.get(best)!) best = k;
  return best;
}

/** What wrote an entry: the function, service, job or log it came from. */
export function source(e: LogEntry): string {
  const l = e.resource?.labels ?? {};
  return l.function_name || l.service_name || l.job_name || l.queue_id || l.bucket_name || l.instance_id || l.database_id ||
    decodeURIComponent((e.logName ?? "").split("/logs/").pop() ?? "");
}

/** An entry's message on one line: its text, or its JSON payload's message
 *  followed by the payload's other fields, or the request it records. */
export function message(e: LogEntry): string {
  if (e.textPayload !== undefined) return e.textPayload.replace(/\s+$/, "");
  const p = e.jsonPayload ?? e.protoPayload;
  if (!p) {
    const r = e.httpRequest;
    if (!r) return "";
    const path = (r.requestUrl ?? "").replace(/^[a-z]+:\/\/[^/]+/, "");
    return [r.requestMethod, r.status, path, r.latency].filter((x) => x !== undefined && x !== "").join(" ");
  }
  const { message: msg, ...rest } = p as { message?: unknown };
  const tail = Object.keys(rest).length ? JSON.stringify(rest) : "";
  return [typeof msg === "string" ? msg : msg === undefined ? "" : JSON.stringify(msg), tail].filter(Boolean).join(" ");
}

/** "14:33:10", in the browser's time zone. */
export function clock(ts?: string): string {
  if (!ts) return "";
  const d = new Date(ts);
  if (isNaN(d.getTime())) return "";
  return d.toLocaleTimeString("en-GB", { hour12: false });
}

/** When an incident opened or closed: date and time, as incidents can be
 *  days old. Go's zero time (an open incident's Closed) shows nothing. */
export function when(ts: string): string {
  const d = new Date(ts);
  if (isNaN(d.getTime()) || d.getUTCFullYear() < 2) return "";
  return d.toLocaleString("en-GB", { hour12: false, day: "numeric", month: "short", hour: "2-digit", minute: "2-digit", second: "2-digit" });
}

/** A Logging filter with a time bound, as the console's range buttons set
 *  it: the user's own filter, and entries since `since`. */
export function withSince(filter: string, since: Date): string {
  const bound = `timestamp>="${since.toISOString()}"`;
  const f = filter.trim();
  return f ? `(${f}) AND ${bound}` : bound;
}

/** The filter for a resource's own entries (its activity tab and an
 *  invoke's logs), by the labels gcp-local writes them with. */
export function resourceFilter(service: string, typeName: string, id: string): string {
  const q = JSON.stringify(id);
  switch (`${service}/${typeName}`) {
    case "functions/functions": // functions log as the Cloud Run service they run as
    case "run/services":
      return `resource.labels.service_name=${q}`;
    case "run/jobs":
      return `resource.labels.job_name=${q}`;
    default:
      return "";
  }
}

/** The source with the most entries, for the errors card. */
export function topSource(es: LogEntry[]): string {
  const n = new Map<string, number>();
  for (const e of es) n.set(source(e), (n.get(source(e)) ?? 0) + 1);
  let best = "";
  for (const [k, v] of n) if (!best || v > n.get(best)!) best = k;
  return best;
}
