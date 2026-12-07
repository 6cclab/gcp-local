// The console's routes. A new resource's page is ".../TYPE/:new" (no GCP
// resource id has a colon, and no AWS id is ":new"). Every page is under a
// scope, so a link names where it is: GCP's is a project
// (/_gcp-local/projects/P/...), AWS's an account and a region
// (/_aws-local/accounts/A/regions/R/...). "/" goes to the default scope's
// overview. The prefix (/_gcp-local, /_aws-local or /_github-local) is read
// from the URL. GitHub's pages have no scope: its runs
// (/_github-local/runs, ?repository= for one repository's) and a run
// (/_github-local/runs/ID, ?job= for the job it shows).

import { cloudOf, prefixes, type Cloud } from "./cloud";

export type Scope = { cloud: "gcp"; project: string } | { cloud: "aws"; account: string; region: string };

export function gcpScope(project: string): Scope {
  return { cloud: "gcp", project };
}

export function awsScope(account: string, region: string): Scope {
  return { cloud: "aws", account, region };
}

export type Route =
  | { page: "home"; cloud: Cloud }
  | { page: "overview"; scope: Scope }
  | { page: "logs"; scope: Scope; filter: string }
  | { page: "terraform"; scope: Scope }
  | { page: "service"; scope: Scope; service: string }
  | { page: "list"; scope: Scope; service: string; type: string; params: Record<string, string> }
  | { page: "new"; scope: Scope; service: string; type: string; params: Record<string, string> }
  | { page: "resource"; scope: Scope; service: string; type: string; id: string; params: Record<string, string>; tab: string }
  | { page: "documents"; scope: Scope; database: string; path: string }
  // A Realtime Database node's children, and one child open in the editor.
  // instance "" is the project's default database.
  | { page: "realtime"; scope: Scope; instance: string; path: string; key: string }
  | { page: "runs"; repository: string }
  | { page: "run"; id: number; job: string }
  | { page: "notfound"; cloud: Cloud };

const reserved = new Set(["tab", "filter"]);

/** The part of a scope that's in the URL: "projects/P" or
 *  "accounts/A/regions/R", as segments. */
function scopeParts(parts: string[], cloud: Cloud): { scope: Scope; rest: string[] } | null {
  if (cloud === "gcp") {
    return parts[0] === "projects" && parts.length >= 2 ? { scope: gcpScope(parts[1]), rest: parts.slice(2) } : null;
  }
  if (parts[0] === "accounts" && parts[2] === "regions" && parts.length >= 4) return { scope: awsScope(parts[1], parts[3]), rest: parts.slice(4) };
  return null;
}

export function parse(pathname: string, search: string): Route {
  const cloud = cloudOf(pathname);
  const base = prefixes[cloud];
  const rest = pathname.startsWith(base) ? pathname.slice(base.length) : pathname;
  const all = rest.split("/").filter(Boolean).map(decodeURIComponent);
  const q = new URLSearchParams(search);
  const params: Record<string, string> = {};
  q.forEach((v, k) => {
    if (!reserved.has(k)) params[k] = v;
  });
  if (all.length === 0) return { page: "home", cloud };
  if (cloud === "github") {
    if (all.length === 1 && all[0] === "runs") return { page: "runs", repository: q.get("repository") ?? "" };
    if (all.length === 2 && all[0] === "runs" && /^[1-9]\d*$/.test(all[1])) return { page: "run", id: Number(all[1]), job: q.get("job") ?? "" };
    return { page: "notfound", cloud };
  }
  const s = scopeParts(all, cloud);
  if (!s) return { page: "notfound", cloud };
  const { scope, rest: parts } = s;
  if (parts.length === 0) return { page: "overview", scope };
  if (parts.length === 1 && parts[0] === "logs") return { page: "logs", scope, filter: q.get("filter") ?? "" };
  if (parts.length === 1 && parts[0] === "terraform") return { page: "terraform", scope };
  if (cloud === "gcp" && parts.length === 2 && parts[0] === "firestore" && parts[1] === "documents") {
    return { page: "documents", scope, database: q.get("database") ?? "(default)", path: q.get("path") ?? "" };
  }
  if (cloud === "gcp" && parts.length === 2 && parts[0] === "database" && parts[1] === "data") {
    return { page: "realtime", scope, instance: q.get("instance") ?? "", path: q.get("path") ?? "", key: q.get("key") ?? "" };
  }
  const service = parts[0];
  if (parts.length === 1) return { page: "service", scope, service };
  const type = parts[1];
  if (parts.length === 2) return { page: "list", scope, service, type, params };
  if (parts.length === 3 && parts[2] === ":new") return { page: "new", scope, service, type, params };
  if (parts.length === 3) return { page: "resource", scope, service, type, id: parts[2], params, tab: q.get("tab") ?? "" };
  return { page: "notfound", cloud };
}

/** The prefix and the scope's segments: "/_gcp-local/projects/P". */
export function scopeBase(scope: Scope): string {
  const enc = encodeURIComponent;
  if (scope.cloud === "gcp") return `${prefixes.gcp}/projects/${enc(scope.project)}`;
  return `${prefixes.aws}/accounts/${enc(scope.account)}/regions/${enc(scope.region)}`;
}

/** A scope's name as the top bar shows it: the project, or "account · region". */
export function scopeLabel(scope: Scope): string {
  return scope.cloud === "gcp" ? scope.project : `${scope.account} · ${scope.region}`;
}

/** A route's URL. Params go in the query, sorted, so a URL is stable. */
export function href(r: Route): string {
  const enc = encodeURIComponent;
  const qs = (o: Record<string, string>) => {
    const keys = Object.keys(o).filter((k) => o[k] !== "" && o[k] !== undefined).sort();
    return keys.length ? "?" + keys.map((k) => `${enc(k)}=${enc(o[k])}`).join("&") : "";
  };
  if (r.page === "home" || r.page === "notfound") return prefixes[r.cloud] + "/";
  if (r.page === "runs") return `${prefixes.github}/runs${qs({ repository: r.repository })}`;
  if (r.page === "run") return `${prefixes.github}/runs/${r.id}${qs({ job: r.job })}`;
  const base = scopeBase(r.scope);
  switch (r.page) {
    case "overview":
      return base;
    case "logs":
      return `${base}/logs${qs({ filter: r.filter })}`;
    case "terraform":
      return `${base}/terraform`;
    case "service":
      return `${base}/${enc(r.service)}`;
    case "list":
      return `${base}/${enc(r.service)}/${enc(r.type)}${qs(r.params)}`;
    case "new":
      return `${base}/${enc(r.service)}/${enc(r.type)}/:new${qs(r.params)}`;
    case "resource":
      return `${base}/${enc(r.service)}/${enc(r.type)}/${enc(r.id)}${qs({ ...r.params, tab: r.tab })}`;
    case "documents":
      return `${base}/firestore/documents${qs({ database: r.database === "(default)" ? "" : r.database, path: r.path })}`;
    case "realtime":
      return `${base}/database/data${qs({ instance: r.instance, path: r.path, key: r.key })}`;
  }
}
