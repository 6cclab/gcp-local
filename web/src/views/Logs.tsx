// design-studio: local-stack / Console {"screen":"logs"}
// Cloud Logging: a filter, the entries it matches, and one entry's JSON.

import { useState } from "react";
import { gcp, useFetch } from "../api";
import { JsonViewer } from "@/components/code-editor";
import { Segmented } from "@/components/segmented";
import { useApp } from "../App";
import { clock, message, source, withSince, type LogEntry } from "../lib/logs";
import { navigate } from "../ui";

type Range = "15m" | "1h" | "24h";
const minutes: Record<Range, number> = { "15m": 15, "1h": 60, "24h": 1440 };
const rangeText: Record<Range, string> = { "15m": "last 15 minutes", "1h": "last hour", "24h": "last 24 hours" };

export function Logs({ filter }: { filter: string }) {
  const { project, scope } = useApp();
  const [range, setRange] = useState<Range>("1h");
  const [draft, setDraft] = useState(filter);
  const [sel, setSel] = useState(0);
  const [n, setN] = useState(0); // Run query re-runs the same filter
  const entries = useFetch(
    () => gcp<{ entries?: LogEntry[] }>("logging", "/v2/entries:list", "POST", {
      resourceNames: [`projects/${project}`], filter: withSince(filter, new Date(Date.now() - minutes[range] * 60_000)), orderBy: "timestamp desc", pageSize: 200,
    }),
    [project, filter, range, n],
  );
  const list = entries.data?.entries ?? [];
  const run = () => {
    setSel(0);
    if (draft === filter) setN((x) => x + 1);
    else navigate({ page: "logs", scope, filter: draft });
  };
  return (
    <main className="main">
      <div className="head">
        <div>
          <div className="crumb">{project} / Cloud Logging</div>
          <h1>Logs</h1>
          <p>{filter ? "Entries matching the filter" : "Every entry"}, {rangeText[range]}</p>
        </div>
        <div className="spacer"></div>
        <Segmented label="Time range" options={[["15m", "15 min"], ["1h", "1 h"], ["24h", "24 h"]]} value={range} onChange={setRange} />
      </div>
      <div className="qbar">
        <div className="input mono">
          <input
            aria-label="Logging filter"
            value={draft}
            placeholder='resource.type="cloud_run_revision" severity>=WARNING'
            onChange={(e) => setDraft(e.target.value)}
            onKeyDown={(e) => e.key === "Enter" && run()}
          />
        </div>
        <button className="btn primary" style={{ height: 36 }} onClick={run}>Run query</button>
      </div>
      <div className="lg">
        <section className="panel">
          <div className="table scroll">
            <div className="tr th">
              <span>time</span>
              <span>severity</span>
              <span>source</span>
              <span>message</span>
            </div>
            {list.map((e, i) => (
              <div key={e.insertId ?? i} className={"tr click" + (i === sel ? " sel" : "")} onClick={() => setSel(i)}>
                <span className="mono faint num">{clock(e.timestamp)}</span>
                <span className={`sev ${e.severity ?? "DEFAULT"}`}>{e.severity ?? "DEFAULT"}</span>
                <span className="mono muted ell">{source(e)}</span>
                <span className="mono ell">{message(e)}</span>
              </div>
            ))}
            {entries.error && <div className="empty err">{entries.error}</div>}
            {entries.data && list.length === 0 && <div className="empty">No entries match in the {rangeText[range]}.</div>}
          </div>
        </section>
        <section className="panel">
          <div className="ph">
            <h2>Entry</h2>
            <span className="meta">LogEntry</span>
          </div>
          {list[sel] && <JsonViewer value={list[sel]} label="Log entry" />}
        </section>
      </div>
    </main>
  );
}
