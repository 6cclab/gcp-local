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

/** A cloud as GET api/v1/clouds lists it. */
export interface CloudInfo {
  name: Cloud;
  title: string;
  current: boolean;
  running: boolean;
  url?: string;
  command: string;
}
