// Calls to the console API: through its proxy to each GCP service's own API
// (gcp-local), or to an AWS operation (aws-local).

import { useCallback, useEffect, useRef, useState } from "react";
import type { Catalog } from "./lib/catalog";
import { currentCloud, prefixes } from "./lib/cloud";
import type { Scope } from "./lib/routes";

/** The console API of the cloud whose address the app was opened at. */
export const apiBase = `${prefixes[currentCloud()]}/api/v1/`;

export class ApiError extends Error {
  constructor(message: string, readonly status: number) {
    super(message);
  }
}

/** The message of an error response: Google's {"error": {"message"}}
 *  shape, which the console API uses too, the Realtime Database's
 *  {"error": "text"}, else the body's text. */
export async function errorMessage(res: Response): Promise<string> {
  const text = await res.text();
  try {
    const j = JSON.parse(text);
    const m = typeof j?.error === "string" ? j.error : j?.error?.message ?? j?.message;
    if (typeof m === "string" && m) return m;
  } catch {
    // not JSON
  }
  return text.trim() || `${res.status} ${res.statusText}`;
}

async function call<T>(url: string, init?: RequestInit): Promise<T> {
  const res = await fetch(url, init);
  if (!res.ok) throw new ApiError(await errorMessage(res), res.status);
  const type = res.headers.get("Content-Type") ?? "";
  if (res.status === 204) return undefined as T;
  if (type.includes("json")) return (await res.json()) as T;
  return (await res.text()) as T;
}

/** GET from the console API. */
export function api<T>(path: string): Promise<T> {
  return call<T>(apiBase + path);
}

/** A call to a service's GCP API, through the console's proxy. A body
 *  that isn't a string or a Blob is sent as JSON. */
export function gcp<T>(service: string, path: string, method = "GET", body?: unknown, headers: Record<string, string> = {}): Promise<T> {
  const init: RequestInit = { method, headers: { ...headers } };
  if (body !== undefined) {
    if (typeof body === "string" || body instanceof Blob) init.body = body;
    else {
      init.body = JSON.stringify(body);
      (init.headers as Record<string, string>)["Content-Type"] = "application/json";
    }
  }
  return call<T>(proxyURL(service, path), init);
}

/** Runs an AWS operation as the scope's account and region: the service's own
 *  operation, with a JSON input, as an SDK call would. */
export function awsCall<T>(scope: Extract<Scope, { cloud: "aws" }>, service: string, op: string, body: unknown = {}): Promise<T> {
  const q = new URLSearchParams({ account: scope.account, region: scope.region });
  return call<T>(`${apiBase}call/${service}/${op}?${q}`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
}

export function proxyURL(service: string, path: string): string {
  return `${apiBase}proxy/${service}${path}`;
}

/** A fetch tied to a component: re-runs when deps change, and on reload(). */
export function useFetch<T>(fn: () => Promise<T>, deps: unknown[]): { data?: T; error?: string; loading: boolean; reload: () => void } {
  const [state, setState] = useState<{ data?: T; error?: string; loading: boolean }>({ loading: true });
  const [n, setN] = useState(0);
  const seq = useRef(0);
  useEffect(() => {
    const mine = ++seq.current;
    setState((s) => ({ ...s, loading: true }));
    fn().then(
      (data) => mine === seq.current && setState({ data, loading: false }),
      (e: Error) => mine === seq.current && setState({ error: e.message, loading: false }),
    );
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [...deps, n]);
  const reload = useCallback(() => setN((x) => x + 1), []);
  return { ...state, reload };
}

let catalogPromise: Promise<Catalog> | undefined;

/** The catalog, fetched once: it's fixed for a build. */
export function catalog(): Promise<Catalog> {
  catalogPromise ??= api<Catalog>("catalog");
  return catalogPromise;
}

export interface ServiceHealth {
  name: string;
  url: string;
  status: string;
  pid?: number;
}

/** The port in a service URL. */
export function port(url: string): string {
  return url.match(/:(\d+)$/)?.[1] ?? "";
}
