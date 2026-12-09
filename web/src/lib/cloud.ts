// Which cloud's console the page is: the first part of its URL says. The app
// is one build served by every binary (gcp-local, aws-local, github-local),
// so it reads its prefix from the address instead of assuming one.

export type Cloud = "gcp" | "aws" | "github";

export const prefixes: Record<Cloud, string> = { gcp: "/_gcp-local", aws: "/_aws-local", github: "/_github-local" };

/** The cloud a path belongs to. Anything outside /_aws-local and
 *  /_github-local is GCP's, which is where the console started. */
export function cloudOf(pathname: string): Cloud {
  for (const c of ["aws", "github"] as const) {
    const p = prefixes[c];
    if (pathname === p || pathname.startsWith(p + "/")) return c;
  }
  return "gcp";
}

/** Whether a link can open without reloading the page: on the same origin
 *  and in the same cloud. The API base is fixed when the page loads, so
 *  another cloud needs a fresh page even on one address (stackyard's
 *  console serves every cloud on one). */
export function opensInPlace(to: URL, here: { origin: string; pathname: string }): boolean {
  return to.origin === here.origin && cloudOf(to.pathname) === cloudOf(here.pathname);
}

/** The cloud of the page the app is running in. */
export function currentCloud(): Cloud {
  return typeof location === "undefined" ? "gcp" : cloudOf(location.pathname);
}

export const cloudNames: Record<Cloud, { title: string; binary: string }> = {
  gcp: { title: "GCP", binary: "gcp-local" },
  aws: { title: "AWS", binary: "aws-local" },
  github: { title: "GitHub", binary: "github-local" },
};

/** What runs a cloud and where, for the picker: "gcp-local · localhost:9000",
 *  or just the program while it isn't running. */
export function cloudWhere(c: Pick<CloudInfo, "name" | "url">): string {
  const binary = cloudNames[c.name].binary;
  if (!c.url) return binary;
  try {
    return `${binary} · ${new URL(c.url).host}`;
  } catch {
    return binary;
  }
}

/** A cloud as GET api/v1/clouds lists it. scopes is where its console can
 *  open, as that console's API lists them; absent while it isn't running. */
export interface CloudInfo {
  name: Cloud;
  title: string;
  current: boolean;
  running: boolean;
  url?: string;
  command: string;
  scopes?: GcpScopes | AwsScopes | GitHubScopes;
}

export interface GcpScopes {
  projects: string[];
  default: string;
}

export interface AwsScopes {
  accounts: string[];
  defaultAccount: string;
  defaultRegion: string;
}

/** The repositories github-local has run workflows from. */
export interface GitHubScopes {
  repositories: { name: string; dir: string; runs: number }[];
}

/** A card on the picker page: a GCP project, an AWS account in its
 *  console's default region, or a repository's runs, linking to its page. */
export interface ScopeCard {
  name: string;
  sub: string;
  isDefault: boolean;
  href: string;
}

/** A running cloud's projects or accounts, as picker cards. */
export function scopeCards(c: CloudInfo): ScopeCard[] {
  if (!c.running || !c.url || !c.scopes) return [];
  const base = c.url.replace(/\/+$/, "");
  const enc = encodeURIComponent;
  if ("repositories" in c.scopes) {
    return (c.scopes.repositories ?? []).map((r, i) => ({
      name: r.name,
      sub: `${r.runs} ${r.runs === 1 ? "run" : "runs"} · ${r.dir}`,
      isDefault: i === 0,
      href: `${base}/runs?repository=${enc(r.name)}`,
    }));
  }
  if ("projects" in c.scopes) {
    const s = c.scopes;
    return s.projects.map((p) => ({ name: p, sub: p === s.default ? "default project" : "project", isDefault: p === s.default, href: `${base}/projects/${enc(p)}` }));
  }
  const s = c.scopes;
  return s.accounts.map((a) => ({
    name: a,
    sub: a === s.defaultAccount ? `default account · ${s.defaultRegion}` : s.defaultRegion,
    isDefault: a === s.defaultAccount,
    href: `${base}/accounts/${enc(a)}/regions/${enc(s.defaultRegion)}`,
  }));
}

/** Where switching to a cloud lands: its default project or account, else
 *  its console's root. GitHub's lands on all its runs. */
export function cloudHome(c: CloudInfo): string | undefined {
  if (c.name === "github") return c.url && `${c.url.replace(/\/+$/, "")}/runs`;
  return scopeCards(c).find((x) => x.isDefault)?.href ?? c.url;
}

/** Whether a card matches what's typed in the picker's search. */
export function cardMatches(card: ScopeCard, q: string): boolean {
  const t = q.trim().toLowerCase();
  return !t || card.name.toLowerCase().includes(t) || card.sub.toLowerCase().includes(t);
}
