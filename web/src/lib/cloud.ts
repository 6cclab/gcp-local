// Which cloud's console the page is: the first part of its URL says. The app
// is one build served by both binaries (gcp-local and aws-local), so it reads
// its prefix from the address instead of assuming one.

export type Cloud = "gcp" | "aws";

export const prefixes: Record<Cloud, string> = { gcp: "/_gcp-local", aws: "/_aws-local" };

/** The cloud a path belongs to. Anything outside /_aws-local is GCP's, which
 *  is where the console started. */
export function cloudOf(pathname: string): Cloud {
  const p = prefixes.aws;
  return pathname === p || pathname.startsWith(p + "/") ? "aws" : "gcp";
}

/** The cloud of the page the app is running in. */
export function currentCloud(): Cloud {
  return typeof location === "undefined" ? "gcp" : cloudOf(location.pathname);
}

export const cloudNames: Record<Cloud, { title: string; binary: string }> = {
  gcp: { title: "GCP", binary: "gcp-local" },
  aws: { title: "AWS", binary: "aws-local" },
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
  scopes?: GcpScopes | AwsScopes;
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

/** A card on the picker page: a GCP project, or an AWS account in its
 *  console's default region, linking to its overview. */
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
 *  its console's root. */
export function cloudHome(c: CloudInfo): string | undefined {
  return scopeCards(c).find((x) => x.isDefault)?.href ?? c.url;
}

/** Whether a card matches what's typed in the picker's search. */
export function cardMatches(card: ScopeCard, q: string): boolean {
  const t = q.trim().toLowerCase();
  return !t || card.name.toLowerCase().includes(t) || card.sub.toLowerCase().includes(t);
}
