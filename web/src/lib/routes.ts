// The console's routes. A new resource's page is ".../TYPE/:new" (no GCP id
// has a colon). Every page is under /_local-stack/projects/P/, so
// a link names its project; "/" goes to the default project's overview.

export const base = "/_local-stack";

export type Route =
  | { page: "home" }
  | { page: "overview"; project: string }
  | { page: "logs"; project: string; filter: string }
  | { page: "terraform"; project: string }
  | { page: "service"; project: string; service: string }
  | { page: "list"; project: string; service: string; type: string; params: Record<string, string> }
  | { page: "new"; project: string; service: string; type: string; params: Record<string, string> }
  | { page: "resource"; project: string; service: string; type: string; id: string; params: Record<string, string>; tab: string }
  | { page: "documents"; project: string; database: string; path: string }
  | { page: "notfound" };

const reserved = new Set(["tab", "filter"]);

export function parse(pathname: string, search: string): Route {
  const rest = pathname.startsWith(base) ? pathname.slice(base.length) : pathname;
  const parts = rest.split("/").filter(Boolean).map(decodeURIComponent);
  const q = new URLSearchParams(search);
  const params: Record<string, string> = {};
  q.forEach((v, k) => {
    if (!reserved.has(k)) params[k] = v;
  });
  if (parts.length === 0) return { page: "home" };
  if (parts[0] !== "projects" || parts.length < 2) return { page: "notfound" };
  const project = parts[1];
  if (parts.length === 2) return { page: "overview", project };
  if (parts.length === 3 && parts[2] === "logs") return { page: "logs", project, filter: q.get("filter") ?? "" };
  if (parts.length === 3 && parts[2] === "terraform") return { page: "terraform", project };
  if (parts.length === 4 && parts[2] === "firestore" && parts[3] === "documents") {
    return { page: "documents", project, database: q.get("database") ?? "(default)", path: q.get("path") ?? "" };
  }
  const service = parts[2];
  if (parts.length === 3) return { page: "service", project, service };
  const type = parts[3];
  if (parts.length === 4) return { page: "list", project, service, type, params };
  if (parts.length === 5 && parts[4] === ":new") return { page: "new", project, service, type, params };
  if (parts.length === 5) return { page: "resource", project, service, type, id: parts[4], params, tab: q.get("tab") ?? "" };
  return { page: "notfound" };
}

/** A route's URL. Params go in the query, sorted, so a URL is stable. */
export function href(r: Route): string {
  const enc = encodeURIComponent;
  const qs = (o: Record<string, string>) => {
    const keys = Object.keys(o).filter((k) => o[k] !== "" && o[k] !== undefined).sort();
    return keys.length ? "?" + keys.map((k) => `${enc(k)}=${enc(o[k])}`).join("&") : "";
  };
  switch (r.page) {
    case "home":
      return base + "/";
    case "overview":
      return `${base}/projects/${enc(r.project)}`;
    case "logs":
      return `${base}/projects/${enc(r.project)}/logs${qs({ filter: r.filter })}`;
    case "terraform":
      return `${base}/projects/${enc(r.project)}/terraform`;
    case "service":
      return `${base}/projects/${enc(r.project)}/${enc(r.service)}`;
    case "list":
      return `${base}/projects/${enc(r.project)}/${enc(r.service)}/${enc(r.type)}${qs(r.params)}`;
    case "new":
      return `${base}/projects/${enc(r.project)}/${enc(r.service)}/${enc(r.type)}/:new${qs(r.params)}`;
    case "resource":
      return `${base}/projects/${enc(r.project)}/${enc(r.service)}/${enc(r.type)}/${enc(r.id)}${qs({ ...r.params, tab: r.tab })}`;
    case "documents":
      return `${base}/projects/${enc(r.project)}/firestore/documents${qs({ database: r.database === "(default)" ? "" : r.database, path: r.path })}`;
    case "notfound":
      return base + "/";
  }
}
