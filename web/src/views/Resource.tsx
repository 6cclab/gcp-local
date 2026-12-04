// design-studio: local-stack / Console {"screen":"resource"}
// One resource: its fields edited in place, its JSON in the editor, its
// activity, and the actions its type has (pull messages, add a secret
// version, run a job, invoke a function).

import { useState } from "react";
import { api, gcp, useFetch } from "../api";
import { useApp } from "../App";
import { type Params, type Type, children, fillPath, idParam, isOutputOnly, resolve, singular, typeTitle } from "../lib/catalog";
import { changedFields, saveRequest, type Obj } from "../lib/edit";
import { clock, message, resourceFilter, source, type LogEntry } from "../lib/logs";
import type { Route } from "../lib/routes";
import { meta } from "../lib/services";
import { drift, managedBy, type TFResource } from "../lib/terraform";
import { Dialog, Icon, Link, Loading, navigate, Seg, useToast } from "../ui";
import { DriftDialog, Editor } from "./Editor";
import { Invoke } from "./Invoke";
import { capital, resourceRoute, useType, Work } from "./Resources";
import type { Field } from "../lib/bigquery";
import { Incidents, JobRuns, Messages, Publish, Query, TableRows, TaskLog, Versions } from "./Curated";

type ResourceRoute = Extract<Route, { page: "resource" }>;

export function ResourcePage({ route }: { route: ResourceRoute }) {
  const { project, terraform, catalog } = useApp();
  const { service } = route;
  const found = useType(service, route.type);
  const toast = useToast();
  const [pending, setPending] = useState<Obj | null>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const t = found?.type;
  const params: Params = t ? { ...route.params, [idParam(t)]: route.id } : {};
  const get = t?.methods.get;
  let getPath = "";
  try {
    getPath = get ? fillPath(get.path, params, project) : "";
  } catch {
    getPath = "";
  }
  const res = useFetch(() => (getPath ? gcp<Obj>(service, getPath) : Promise.reject(new Error("This resource type can't be read on its own."))), [getPath]);
  if (!found || !t) return <Work service={service}><p className="muted">{meta(service).title} has no resource type {route.type}.</p></Work>;
  const { svc } = found;
  const item = res.data;
  const tf = item ? managedBy(terraform, service, t.name, getPath, item) : undefined;
  const invokable = (service === "functions" && t.key === "projects.locations.functions") || (service === "run" && t.key === "projects.locations.services");
  const tabs: [string, string][] = [["fields", "Fields"], ["json", "JSON"], ...(invokable ? [["invoke", "Invoke"] as [string, string]] : []), ["activity", "Activity"]];
  const tab = tabs.some(([k]) => k === route.tab) ? route.tab : "fields";
  const setTab = (k: string) => navigate({ ...route, tab: k === "fields" ? "" : k }, true);

  const doSave = async (after: Obj) => {
    setPending(null);
    const req = saveRequest(catalog, service, t, item!, after);
    if (!req) return;
    const m = t.methods.patch ?? t.methods.update;
    const q = new URLSearchParams(req.query).toString();
    try {
      const out = await gcp<Obj>(service, fillPath(m.path, params, project) + (q ? "?" + q : ""), req.method, req.body);
      toast(out && out.done === false ? "Saving. The changes show when the operation finishes." : "Saved.");
      res.reload();
    } catch (e) {
      toast((e as Error).message, true);
    }
  };
  const requestSave = async (after: Obj) => {
    if (tf) {
      const d = drift(tf, changedFields(item!, after), after, item!);
      if (d.drift.length + d.unknown.length > 0) {
        setPending(after);
        return;
      }
    }
    await doSave(after);
  };
  const del = async () => {
    setConfirmDelete(false);
    try {
      await gcp(service, fillPath(t.methods.delete.path, params, project), t.methods.delete.http);
      toast(`Deleted ${route.id}.`);
      navigate({ page: "list", project, service, type: t.key, params: route.params });
    } catch (e) {
      toast((e as Error).message, true);
    }
  };
  const parentType = t.parent ? svc.types.find((x) => x.key === t.parent) : undefined;

  return (
    <Work service={service}>
      <div className="head">
        <div style={{ minWidth: 0 }}>
          <div className="crumb">
            {project} / {meta(service).title}
            {parentType && (
              <>
                {" / "}
                <Link to={resourceRoute(project, service, parentType, route.params)}>{route.params[idParam(parentType)]}</Link>
              </>
            )}
            {" / "}
            <Link to={{ page: "list", project, service, type: t.key, params: route.params }}>{typeTitle(t)}</Link>
          </div>
          <h1 className="id ell">{route.id}</h1>
          <p className="ell">{item ? describe(service, t, item) : res.error ? "" : "Loading…"}</p>
        </div>
        <div className="spacer"></div>
        {t.methods.delete && (
          <button className="btn danger" onClick={() => setConfirmDelete(true)}>
            Delete
            <Icon name="trash-2" />
          </button>
        )}
        <Seg options={tabs} value={tab} onChange={setTab} />
      </div>
      {tf && <TFBanner tf={tf} />}
      {res.error && <p className="err">{res.error}</p>}
      {item && tab === "fields" && (
        <div className="detail" style={curated.includes(`${service}/${t.key}`) || children(svc, t.key).length > 0 ? undefined : { gridTemplateColumns: "minmax(0,1fr)" }}>
          <Fields key={JSON.stringify(item)} service={service} type={t} item={item} onSave={requestSave} />
          <Side service={service} type={t} params={params} item={item} getPath={getPath} />
        </div>
      )}
      {item && tab === "json" && (
        <Editor key={JSON.stringify(item)} service={service} type={t} schemaName={t.schema} original={item} title={capital(singular(typeTitle(t)))} onSave={requestSave} />
      )}
      {item && tab === "invoke" && <Invoke service={service} item={item} />}
      {item && tab === "activity" && <Activity service={service} type={t} id={route.id} item={item} />}
      {pending && tf && <DriftDialog tf={tf} name={route.id} changed={changedFields(item!, pending)} before={item!} after={pending} onCancel={() => setPending(null)} onSave={() => doSave(pending)} />}
      {confirmDelete && (
        <Dialog title={`Delete ${route.id}?`} onClose={() => setConfirmDelete(false)}>
          <p>
            This deletes <span className="mono">{route.id}</span> from gcp-local. It can't be undone.
            {tf && " Terraform still has it in its state: the next apply creates it again."}
          </p>
          <div className="acts">
            <button className="btn" onClick={() => setConfirmDelete(false)}>Cancel</button>
            <button className="btn danger" onClick={del}>Delete</button>
          </div>
        </Dialog>
      )}
    </Work>
  );
}

export function TFBanner({ tf }: { tf: TFResource }) {
  return (
    <div className="banner">
      <Icon name="file-code-2" />
      <span>
        Managed by Terraform: <span className="mono">{tf.address}</span> in <span className="mono">{tf.dir}</span>.
      </span>
      <span>terraform apply will revert changes made here.</span>
    </div>
  );
}

const last = (v: unknown) => String(v ?? "").split("/").pop();

/** A line about a resource under its id, for the types people open most. */
export function describe(service: string, t: Type, item: Obj): string {
  const r = item as Record<string, any>; // eslint-disable-line @typescript-eslint/no-explicit-any
  switch (`${service}/${t.name}`) {
    case "pubsub/subscriptions":
      return `${r.pushConfig?.pushEndpoint ? "Push" : "Pull"} subscription on ${last(r.topic)}`;
    case "functions/functions": {
      const trig = r.eventTrigger ? `${r.eventTrigger.pubsubTopic ? "Pub/Sub trigger on " + last(r.eventTrigger.pubsubTopic) : "Event trigger " + r.eventTrigger.eventType}` : "HTTP function";
      return [trig, r.buildConfig?.runtime, r.buildConfig?.entryPoint && `entry point ${r.buildConfig.entryPoint}`].filter(Boolean).join(", ");
    }
    case "scheduler/jobs":
      return [r.pubsubTarget ? `Publishes to ${last(r.pubsubTarget.topicName)}` : r.httpTarget ? `Calls ${r.httpTarget.uri}` : "", r.schedule && `${r.schedule} ${r.timeZone ?? "UTC"}`, r.state?.toLowerCase()].filter(Boolean).join(" · ");
    case "storage/buckets":
      return [r.location, r.storageClass, r.versioning?.enabled ? "versioned" : ""].filter(Boolean).join(" · ");
    case "run/services":
    case "run/jobs":
      return [r.template?.containers?.[0]?.image ?? r.template?.template?.containers?.[0]?.image, r.uri].filter(Boolean).join(" · ");
    default:
      return typeof r.name === "string" && r.name.includes("/") ? r.name : [r.state ?? r.status, r.location ?? r.region].filter(Boolean).join(" · ");
  }
}

/** The types with an action panel beside their fields. */
const curated = ["pubsub/projects.subscriptions", "pubsub/projects.topics", "secretmanager/projects.secrets", "run/projects.locations.jobs", "bigquery/tables", "monitoring/projects.alertPolicies"];

function Side({ service, type: t, params, item, getPath }: { service: string; type: Type; params: Params; item: Obj; getPath: string }) {
  const { project, catalog } = useApp();
  switch (`${service}/${t.key}`) {
    case "pubsub/projects.subscriptions":
      return <Messages subscription={getPath} />;
    case "pubsub/projects.topics":
      return <Publish topic={getPath} />;
    case "secretmanager/projects.secrets":
      return <Versions secret={String(item.name)} />;
    case "run/projects.locations.jobs":
      return <JobRuns job={String(item.name)} params={params} />;
    case "monitoring/projects.alertPolicies":
      return <Incidents policy={String(item.name)} />;
    case "bigquery/tables":
      return <TableRows project={project} dataset={params.datasetsId} table={params.tablesId} fields={((item.schema as { fields?: Field[] } | undefined)?.fields) ?? []} />;
  }
  const kids = children(catalog.services.find((s) => s.name === service)!, t.key);
  if (kids.length === 0) return null;
  const query = service === "bigquery" && t.key === "datasets" ? <Query project={project} dataset={params.datasetsId} /> : null;
  return (
    <div className="stack">
      {query}
      <InThis service={service} type={t} kids={kids} params={params} />
    </div>
  );
}

function InThis({ service, type: t, kids, params }: { service: string; type: Type; kids: Type[]; params: Params }) {
  const { project } = useApp();
  return (
    <section className="panel">
      <div className="ph">
        <h2>In this {singular(typeTitle(t))}</h2>
      </div>
      {kids.map((k) => (
        <Link key={k.key} to={{ page: "list", project, service, type: k.key, params }} className="tr click" style={{ gridTemplateColumns: "1fr 20px" }}>
          <span>{capital(typeTitle(k))}</span>
          <Icon name="chevron-right" />
        </Link>
      ))}
    </section>
  );
}

/** The fields, with the short writable ones edited in place. */
function Fields({ service, type: t, item, onSave }: { service: string; type: Type; item: Obj; onSave: (after: Obj) => Promise<void> }) {
  const { catalog } = useApp();
  const [draft, setDraft] = useState<Obj>(item);
  const [editing, setEditing] = useState("");
  const [busy, setBusy] = useState(false);
  const props = catalog.schemas[service]?.[t.schema]?.properties ?? {};
  const changed = changedFields(item, draft);
  const canSave = !!(t.methods.patch || t.methods.update);
  const editable = (k: string) => {
    const s = resolve(catalog, service, props[k]);
    const v = item[k];
    return canSave && !!s && !isOutputOnly(props[k]) && !isOutputOnly(s) && k !== "name" && ["string", "integer", "number", "boolean"].includes(s.type ?? "") && (v === undefined || typeof v !== "object");
  };
  const set = (k: string, raw: string) => {
    const s = resolve(catalog, service, props[k]);
    const v = s?.type === "integer" || s?.type === "number" ? (raw === "" ? undefined : Number(raw)) : s?.type === "boolean" ? raw === "true" : raw;
    setDraft({ ...draft, [k]: v });
  };
  const keys = Object.keys(item);
  return (
    <section className="panel kv">
      <div className="ph">
        <h2>Fields</h2>
        <span className="meta">{t.schema}</span>
      </div>
      <div className="table scroll">
        {keys.map((k) => (
          <div key={k} className="tr">
            <span className="mono faint ell" title={k}>{k}</span>
            {editing === k ? (
              <span style={{ display: "flex", alignItems: "center", gap: 8 }}>
                <span className="input mono" style={{ width: 240 }}>
                  {resolve(catalog, service, props[k])?.type === "boolean" ? (
                    <select autoFocus value={String(draft[k] ?? false)} onChange={(e) => set(k, e.target.value)} onBlur={() => setEditing("")}>
                      <option>true</option>
                      <option>false</option>
                    </select>
                  ) : (
                    <input autoFocus aria-label={k} value={String(draft[k] ?? "")} onChange={(e) => set(k, e.target.value)} onBlur={() => setEditing("")} onKeyDown={(e) => e.key === "Enter" && setEditing("")} />
                  )}
                </span>
                {draft[k] !== item[k] && <span className="faint mono" style={{ fontSize: 11 }}>was {String(item[k] ?? "unset")}</span>}
              </span>
            ) : (
              <span className="mono ell" title={fmt(draft[k])}>
                {fmt(draft[k])}
                {draft[k] !== item[k] && <span className="faint" style={{ fontSize: 11 }}> (was {String(item[k] ?? "unset")})</span>}
              </span>
            )}
            <span>
              {editable(k) && (
                <button title={`Edit ${k}`} aria-label={`Edit ${k}`} onClick={() => setEditing(k)}>
                  <Icon name="pencil" />
                </button>
              )}
            </span>
          </div>
        ))}
      </div>
      {changed.length > 0 && (
        <div className="foot">
          <span className="faint mono" style={{ fontSize: 11 }}>{changed.length === 1 ? "1 change" : `${changed.length} changes`}</span>
          <span className="spacer"></span>
          <button className="btn" onClick={() => setDraft(item)}>Revert</button>
          <button
            className="btn primary"
            disabled={busy}
            onClick={async () => {
              setBusy(true);
              await onSave(draft);
              setBusy(false);
            }}
          >
            Save
          </button>
        </div>
      )}
    </section>
  );
}

function fmt(v: unknown): string {
  if (v === undefined) return "";
  if (typeof v === "object") return JSON.stringify(v);
  return String(v);
}

/** Log entries about the resource, and its build or task log. */
function Activity({ service, type: t, id, item }: { service: string; type: Type; id: string; item: Obj }) {
  const { project } = useApp();
  const filter = resourceFilter(service, t.name, id);
  const entries = useFetch(
    () => (filter ? gcp<{ entries?: LogEntry[] }>("logging", "/v2/entries:list", "POST", { resourceNames: [`projects/${project}`], filter, orderBy: "timestamp desc", pageSize: 50 }) : Promise.resolve({ entries: [] })),
    [filter, project],
  );
  const isFunction = service === "functions" && t.name === "functions";
  const build = useFetch(() => (isFunction ? api<string>(`build-log?function=${encodeURIComponent(String(item.name))}`) : Promise.resolve("")), [isFunction, item.name]);
  const isTask = service === "run" && t.name === "tasks";
  return (
    <div className="detail" style={{ gridTemplateColumns: isFunction || isTask ? "minmax(0,1fr) minmax(0,1fr)" : "minmax(0,1fr)" }}>
      <section className="panel">
        <div className="ph">
          <h2>Log entries</h2>
          {filter && <Link to={{ page: "logs", project, filter }} className="meta">Open in Logs</Link>}
        </div>
        <div className="scroll">
          {!filter && <div className="empty">gcp-local doesn't write log entries for {typeTitle(t)}.</div>}
          <Loading {...entries} />
          {(entries.data?.entries ?? []).map((e, i) => (
            <div key={e.insertId ?? i} className="log">
              <span className="t">{clock(e.timestamp)}</span>
              <span className="ell">
                <b>{source(e)}</b> {message(e)}
              </span>
            </div>
          ))}
          {filter && entries.data && !entries.data.entries?.length && <div className="empty">No entries about {id} yet.</div>}
        </div>
      </section>
      {isFunction && (
        <section className="panel">
          <div className="ph"><h2>Build log</h2></div>
          <div className="entry scroll">{build.data || (build.error ?? (build.loading ? "Loading…" : ""))}</div>
        </section>
      )}
      {isTask && <TaskLog task={String(item.name)} />}
    </div>
  );
}
