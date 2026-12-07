// design-studio: local-stack / Console {"screen":"invoke"}
// Calls a function or a Cloud Run service: an event as Eventarc delivers
// it, or an HTTP request; then the result, the call's log entries and the
// recent calls.

import { ChevronDownIcon, PlayIcon } from "lucide-react";
import { useEffect, useState } from "react";
import { gcp, proxyURL } from "../api";
import { JsonField } from "@/components/code-editor";
import { useApp } from "../App";
import { duration, eventCall, httpPath, triggerKind, type Call } from "../lib/invoke";
import { clock, message, resourceFilter, source, withSince, type LogEntry } from "../lib/logs";
import type { Obj } from "../lib/edit";

interface Result {
  at: string;
  ok: boolean;
  status: number;
  ms: number;
  label: string; // "messageId 15", "GET /path"
  body?: string;
}

const statusHeader = "X-Local-Stack-Function-Status";

function loadCalls(key: string): Result[] {
  try {
    return JSON.parse(localStorage.getItem(key) ?? "[]");
  } catch {
    return [];
  }
}

function saveCalls(key: string, calls: Result[]) {
  try {
    localStorage.setItem(key, JSON.stringify(calls.slice(0, 10)));
  } catch {
    // storage unavailable: the list lasts for this page only
  }
}

export function Invoke({ service, item }: { service: string; item: Obj }) {
  const { project } = useApp();
  const name = String(item.name);
  const id = name.split("/").pop()!;
  const isFunction = service === "functions";
  const kind = isFunction ? triggerKind(item as { eventTrigger?: never }) : "http";
  const url = String((isFunction ? item.url ?? (item.serviceConfig as Obj | undefined)?.uri : item.uri) ?? "");
  const key = `gcp-local.calls.${name}`;
  const [data, setData] = useState(kind === "storage" ? "uploads/example.txt" : '{\n  "hello": "world"\n}');
  const [attrs, setAttrs] = useState("");
  const [method, setMethod] = useState("POST");
  const [path, setPath] = useState("/");
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<Result | null>(null);
  const [calls, setCalls] = useState<Result[]>(() => loadCalls(key));
  const [logs, setLogs] = useState<LogEntry[] | null>(null);
  const filter = resourceFilter(service, isFunction ? "functions" : "services", id);

  const fetchLogs = async (since: string) => {
    try {
      const res = await gcp<{ entries?: LogEntry[] }>("logging", "/v2/entries:list", "POST", { resourceNames: [`projects/${project}`], filter: withSince(filter, new Date(since)), orderBy: "timestamp desc", pageSize: 20 });
      setLogs(res.entries ?? []);
    } catch {
      setLogs([]);
    }
  };
  useEffect(() => {
    if (result) fetchLogs(result.at);
  }, [result]); // eslint-disable-line react-hooks/exhaustive-deps

  const invoke = async () => {
    setBusy(true);
    const started = new Date();
    const msgId = String(Date.now());
    let call: Call;
    if (kind === "pubsub" || kind === "storage") call = eventCall(name, item, data, attrs, msgId, started);
    else call = { path: httpPath(url, path), method, headers: { "Content-Type": "application/json" }, body: method === "GET" || method === "DELETE" ? "" : data };
    const t0 = performance.now();
    let r: Result;
    try {
      const res = await fetch(proxyURL(service, call.path), { method: call.method, headers: call.headers, body: call.body || undefined });
      const body = await res.text();
      const status = Number(res.headers.get(statusHeader) ?? res.status);
      r = { at: started.toISOString(), ok: status < 300, status, ms: performance.now() - t0, label: kind === "http" ? `${call.method} ${httpPath("", path)}` : `messageId ${msgId}`, body: kind === "http" || status >= 300 ? body : undefined };
    } catch (e) {
      r = { at: started.toISOString(), ok: false, status: 0, ms: performance.now() - t0, label: (e as Error).message };
    }
    setResult(r);
    const next = [r, ...calls].slice(0, 10);
    setCalls(next);
    saveCalls(key, next);
    setBusy(false);
  };

  if (kind === "firestore") {
    return (
      <section className="panel">
        <div className="empty">
          Firestore triggers call {id} when a matching document changes. Write a document to call it: the emulator sends the event.
        </div>
      </section>
    );
  }
  return (
    <div className="inv">
      <section className="panel">
        <div className="ph">
          <h2>{kind === "pubsub" ? "Send a message" : kind === "storage" ? "Send an object change" : "Send a request"}</h2>
          <span className="meta">{kind === "http" ? url : String((item.eventTrigger as Obj).eventType).split(".").slice(-2).join(".")}</span>
        </div>
        <div className="form scroll">
          {kind === "http" && (
            <div style={{ display: "flex", gap: 8 }}>
              <label className="field" style={{ width: 110 }}>
                <span className="label">method</span>
                <div className="input mono">
                  <select value={method} onChange={(e) => setMethod(e.target.value)}>
                    {["GET", "POST", "PUT", "PATCH", "DELETE"].map((m) => <option key={m}>{m}</option>)}
                  </select>
                  <ChevronDownIcon />
                </div>
              </label>
              <label className="field" style={{ flex: 1 }}>
                <span className="label">path</span>
                <div className="input mono">
                  <input value={path} onChange={(e) => setPath(e.target.value)} />
                </div>
              </label>
            </div>
          )}
          {kind === "storage" ? (
            <label className="field">
              <span className="label">object</span>
              <div className="input mono">
                <input value={data} onChange={(e) => setData(e.target.value)} />
              </div>
            </label>
          ) : (
            (kind !== "http" || (method !== "GET" && method !== "DELETE")) && (
              <label className="field">
                <span className="label">{kind === "http" ? "body" : "data"}</span>
                <JsonField label={kind === "http" ? "body" : "data"} value={data} onChange={setData} />
              </label>
            )
          )}
          {kind === "pubsub" && (
            <label className="field">
              <span className="label">attributes</span>
              <div className="input mono">
                <input value={attrs} onChange={(e) => setAttrs(e.target.value)} placeholder="region=eu" />
              </div>
            </label>
          )}
          <p className="note">
            {kind === "pubsub" && <>Sent straight to the function as a Pub/Sub CloudEvent, as Eventarc delivers it. Nothing is published to <span className="mono">{String((item.eventTrigger as Obj).pubsubTopic).split("/").pop()}</span>.</>}
            {kind === "storage" && <>Sent straight to the function as the Cloud Storage CloudEvent Eventarc delivers. The bucket isn't changed.</>}
            {kind === "http" && <>Sent to {url || "its URL"} through the console.</>}
          </p>
          <button className="btn primary block" disabled={busy} onClick={invoke}>
            {busy ? "Invoking…" : "Invoke"}
            <PlayIcon />
          </button>
        </div>
      </section>
      <section className="panel">
        <div className="ph">
          <h2>Result</h2>
          {result && <span className="meta">{clock(result.at)}</span>}
        </div>
        <div className="scroll">
          {!result && <div className="empty">Invoke to see the result here.</div>}
          {result && (
            <>
              <div className="result" data-testid="invoke-result">
                <span className={`chip ${result.ok ? "ok" : "bad"}`}>
                  <span className="dot"></span>
                  {result.ok ? "succeeded" : result.status ? `failed (${result.status})` : "failed"}
                </span>
                <span className="big num">{duration(result.ms)}</span>
                <span className="faint mono" style={{ fontSize: 11, marginLeft: "auto" }}>{result.label}</span>
              </div>
              {result.body && <div className="entry" style={{ maxHeight: 160, overflow: "auto", borderBottom: "1px solid var(--border)" }}>{result.body}</div>}
              <div className="sub" style={{ display: "flex" }}>
                logs from this call
                <button className="faint" style={{ marginLeft: "auto" }} onClick={() => fetchLogs(result.at)}>Refresh</button>
              </div>
              {logs?.map((e, i) => (
                <div key={e.insertId ?? i} className="log">
                  <span className="t">{clock(e.timestamp)}</span>
                  <span className="ell">
                    <b>{source(e)}</b> {message(e)}
                  </span>
                </div>
              ))}
              {logs?.length === 0 && <div className="empty">No entries yet. The function may still be starting: refresh in a moment.</div>}
            </>
          )}
          {calls.length > 0 && (
            <>
              <div className="sub" style={{ paddingTop: 16 }}>recent calls</div>
              <div className="table calls">
                {calls.map((c, i) => (
                  <div key={c.at + i} className="tr">
                    <span className="mono faint">{clock(c.at)}</span>
                    <span className="mono ell">{c.label}</span>
                    <span><span className={`chip ${c.ok ? "ok" : "bad"}`}>{c.ok ? "succeeded" : "failed"}</span></span>
                    <span className="mono num r muted">{duration(c.ms)}</span>
                  </div>
                ))}
              </div>
            </>
          )}
        </div>
      </section>
    </div>
  );
}
