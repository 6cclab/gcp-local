// design-studio: local-stack / Console {"screen":"resources"}
// design-studio: local-stack / Console {"screen":"aws-resources"}
// A service's resources: the side list of services, a type's resources
// from its list call, and creating one (a form for buckets, the editor for
// the rest). For AWS the calls are service operations (lib/aws.ts) in place
// of HTTP calls.

import { BillingSpend } from "./BillingSpend";
import { useEffect, useMemo, useState } from "react";
import { api, awsCall, gcp, useFetch } from "../api";
import { useApp } from "../App";
import { createCall, createStart, deleteCall, itemName, listCall, listed, scheduledDeletion, shown } from "../lib/aws";
import { cloudNames } from "../lib/cloud";
import {
  type Params, type Type, cellText, columns, countOf, createNeeds, createURL, displayName, fillPath, findType, http, idParam, isAws, isProjectParam, itemParams, referenceStart, resolve,
  listNeeds, listURL, singular, typeTitle,
} from "../lib/catalog";
import { countsOf, summaryPath } from "../lib/overview";
import { type Cursor, firstCursors, nextCursors } from "../lib/paging";
import { scopeLabel, type Scope } from "../lib/routes";
import { groups, meta, serviceMeta } from "../lib/services";
import { managedBy, managedByAws } from "../lib/terraform";
import { Dialog, Icon, Link, Loading, navigate, Seg, useToast } from "../ui";
import { Editor } from "./Editor";
import { Objects } from "./Storage";
import { Realtime } from "./Realtime";

/** The side list: every service by group, with its resource count. */
export function SvcList({ active }: { active: string }) {
  const { scope, catalog, services } = useApp();
  const summary = useFetch(() => api<Record<string, unknown>>(summaryPath(scope)), [JSON.stringify(scope)]);
  const counts = summary.data ? countsOf(scope, summary.data) : {};
  return (
    <section className="panel svclist scroll">
      {groups.map((g) => (
        <div key={g}>
          <div className="grp">{g}</div>
          {serviceMeta
            .filter((s) => s.group === g && (catalog.services.some((c) => c.name === s.name) || s.name === "datastore" || (s.name === "database" && services.some((h) => h.name === "database"))))
            .map((s) => (
              <Link key={s.name} to={{ page: "service", scope, service: s.name }} className={"si" + (s.name === active ? " on" : "")}>
                <Icon name={s.icon} />
                <span className="ell">{s.title}</span>
                <span className="n num">{summary.data ? counts[s.name] ?? "" : ""}</span>
              </Link>
            ))}
        </div>
      ))}
    </section>
  );
}

export function Work({ service, children: body }: { service: string; children: React.ReactNode }) {
  return (
    <main className="main">
      <div className="work">
        <SvcList active={service} />
        <div className="col">{body}</div>
      </div>
    </main>
  );
}

/** A service's page: its first resource type's list (Datastore, which has
 *  no admin resources, lists its kinds). */
export function ServicePage({ service }: { service: string }) {
  const { catalog } = useApp();
  const svc = catalog.services.find((s) => s.name === service);
  if (service === "datastore") return <Datastore />;
  if (service === "database") return <Realtime instance="" path="" keyName="" />;
  if (!svc) {
    return (
      <Work service={service}>
        <p className="muted">The console doesn't manage {meta(service).title} resources.</p>
      </Work>
    );
  }
  const first = svc.types.find((t) => !t.parent)!;
  return <ResourceList service={service} typeKey={first.key} params={{}} />;
}

function Datastore() {
  const { project } = useApp();
  const summary = useFetch(() => api<{ Datastore?: { Kinds?: string[]; State?: string; Error?: string } }>(`projects/${project}/summary`), [project]);
  const kinds = summary.data?.Datastore?.Kinds ?? [];
  return (
    <Work service="datastore">
      <div className="head">
        <div>
          <div className="crumb">{project} / Datastore</div>
          <h1>Kinds</h1>
          <p>{kinds.length} kinds with entities. Read and write entities with the Datastore client libraries.</p>
        </div>
      </div>
      <section className="panel">
        <Loading {...summary} />
        {summary.data?.Datastore?.Error && <div className="empty err">{summary.data.Datastore.Error}</div>}
        {kinds.map((k) => (
          <div key={k} className="tr" style={{ gridTemplateColumns: "1fr" }}>
            <span className="mono">{k}</span>
          </div>
        ))}
        {summary.data && kinds.length === 0 && <div className="empty">No entities in {project} yet. The emulator starts with the first request.</div>}
      </section>
    </Work>
  );
}

export type Item = Record<string, unknown>;

export type Row = { item: Item; params: Params };
export type Listed = { items: Row[]; errors: string[]; more: Cursor[] };

/** The first page of a type's resources: in each known location when the list
 *  call takes one and none is given. `more` has what to read next. */
export async function listFirst(service: string, t: Type, params: Params, scope: Scope): Promise<Listed> {
  if (scope.cloud === "aws") return listPages(service, t, scope, firstCursors([params]));
  const project = scope.project;
  const needs = listNeeds(t);
  const missing = needs.params.filter((p) => params[p] === undefined);
  let sets: Params[] = [params];
  if (missing.length > 0) {
    if (!missing.every((p) => needs.locations.includes(p))) throw new Error(`Listing ${t.name} needs ${missing.join(", ")}.`);
    const locations = await api<string[]>(`projects/${project}/locations`);
    sets = locations.map((l) => ({ ...params, ...Object.fromEntries(missing.map((p) => [p, l])) }));
  }
  return listPages(service, t, scope, firstCursors(sets));
}

/** Reads one page for each cursor. */
export async function listPages(service: string, t: Type, scope: Scope, cursors: Cursor[]): Promise<Listed> {
  const items: Row[] = [];
  const errors: string[] = [];
  const tokens = await Promise.all(
    cursors.map(async (c) => {
      try {
        if (scope.cloud === "aws") {
          const call = listCall(t, c.params, c.token);
          const page = listed(t, await awsCall<Record<string, unknown>>(scope, service, call.op, call.body));
          for (const it of page.items) items.push({ item: it, params: itemParams(t, it, c.params) });
          return page.next;
        }
        const project = scope.cloud === "gcp" ? scope.project : "";
        const res = await gcp<Record<string, unknown>>(service, listURL(t, c.params, project, c.token ? { pageToken: c.token } : {}));
        for (const it of ((res?.[t.items] as Item[]) ?? [])) items.push({ item: it, params: itemParams(t, it, c.params) });
        return (res?.nextPageToken as string) ?? "";
      } catch (e) {
        errors.push((e as Error).message);
        return undefined;
      }
    }),
  );
  return { items, errors, more: nextCursors(cursors, tokens) };
}

/** A resource's name in a list: its id, shortened for AWS (a queue's URL is its name). */
export const nameOf = (t: Type, item: Item) => (isAws(t) ? itemName(t, item) : displayName(item));

/** The type a route names. */
export function useType(service: string, typeKey: string) {
  const { catalog } = useApp();
  return findType(catalog, service, typeKey);
}

/** A resource's own page route, from its params. */
export function resourceRoute(scope: Scope, service: string, t: Type, ps: Params) {
  const id = idParam(t);
  const params: Params = {};
  for (const [k, v] of Object.entries(ps)) if (k !== id && !isProjectParam(k)) params[k] = v;
  return { page: "resource" as const, scope, service, type: t.key, id: ps[id] ?? "", params, tab: "" };
}

export function capital(s: string) {
  return s.charAt(0).toUpperCase() + s.slice(1);
}

export function ResourceList({ service, typeKey, params }: { service: string; typeKey: string; params: Params }) {
  const { scope, cloud, terraform, catalog } = useApp();
  const found = useType(service, typeKey);
  const toast = useToast();
  const [sel, setSel] = useState<Set<string>>(new Set());
  const [confirm, setConfirm] = useState(false);
  const list = useFetch(() => (found ? listFirst(service, found.type, params, scope) : Promise.resolve({ items: [], errors: [], more: [] } as Listed)), [service, typeKey, JSON.stringify(params), JSON.stringify(scope)]);
  // The pages after the first, read on request; a reload starts over.
  const [later, setLater] = useState<{ items: Row[]; errors: string[]; cursors?: Cursor[] }>({ items: [], errors: [] });
  const [loadingMore, setLoadingMore] = useState(false);
  useEffect(() => setLater({ items: [], errors: [] }), [list.data]);
  const cursors = later.cursors ?? list.data?.more ?? [];
  const loadMore = async () => {
    if (!found) return;
    setLoadingMore(true);
    const res = await listPages(service, found.type, scope, cursors);
    setLater((l) => ({ items: [...l.items, ...res.items], errors: [...l.errors, ...res.errors], cursors: res.more }));
    setLoadingMore(false);
  };
  if (!found) return <Work service={service}><p className="muted">{meta(service).title} has no resource type {typeKey}.</p></Work>;
  const { svc, type: t } = found;
  if (service === "storage" && t.key === "objects" && params.bucket) return <Objects bucket={params.bucket} prefix={params.prefix ?? ""} />;

  const items = [...(list.data?.items ?? []), ...later.items].sort((a, b) => nameOf(t, a.item).localeCompare(nameOf(t, b.item)));
  const aws = isAws(t);
  const cols = columns(items.map((i) => i.item), 4, aws ? [t.itemId ?? t.id!] : []);
  const itemProps = catalog.schemas[service]?.[t.schema]?.properties ?? {};
  const tops = svc.types.filter((x) => !x.parent);
  const parentType = t.parent ? svc.types.find((x) => x.key === t.parent) : undefined;
  const parentId = parentType ? params[idParam(parentType)] : "";
  const get = http(t.methods.get ?? t.methods.delete);
  const rows = items.map(({ item, params: ps }) => {
    if (aws) {
      const id = ps[t.id!];
      return { item, ps, key: Object.values(ps).join("/"), tf: managedByAws(terraform, service, t.key, id, item) };
    }
    let path = "";
    try {
      path = get ? fillPath(get.path, ps, scope.cloud === "gcp" ? scope.project : "") : "";
    } catch {
      path = "";
    }
    const key = path || displayName(item);
    return { item, ps, key, tf: path ? managedBy(terraform, service, t.name, path, item) : undefined };
  });
  const selected = rows.filter((r) => sel.has(r.key));
  const toggle = (k: string) => setSel((s) => {
    const n = new Set(s);
    if (n.has(k)) n.delete(k);
    else n.add(k);
    return n;
  });
  const sched = aws ? scheduledDeletion(t) : undefined;
  const del = async () => {
    setConfirm(false);
    const errs: string[] = [];
    for (const r of selected) {
      try {
        if (scope.cloud === "aws") {
          const call = deleteCall(t, r.ps);
          await awsCall(scope, service, call.op, call.body);
        } else {
          const m = http(t.methods.delete)!;
          await gcp(service, fillPath(m.path, r.ps, scope.cloud === "gcp" ? scope.project : ""), m.http);
        }
      } catch (e) {
        errs.push(`${nameOf(t, r.item)}: ${(e as Error).message}`);
      }
    }
    setSel(new Set());
    list.reload();
    if (errs.length) toast(errs.join("\n"), true);
    else if (sched) toast(selected.length === 1 ? `Scheduled ${nameOf(t, selected[0].item)} for deletion.` : `Scheduled ${selected.length} ${typeTitle(t)} for deletion.`);
    else toast(selected.length === 1 ? `Deleted ${nameOf(t, selected[0].item)}.` : `Deleted ${selected.length} ${typeTitle(t)}.`);
  };
  const canCreate = !!createNeeds(t, params);
  const curatedCreate = service === "storage" && t.key === "buckets";
  const grid = `14px minmax(0,2fr) ${cols.map(() => "minmax(0,1fr)").join(" ")} 34px`;

  return (
    <Work service={service}>
      <div className="head">
        <div>
          <div className="crumb">
            {scopeLabel(scope)} / {meta(service).title}
            {parentType && (
              <>
                {" / "}
                <Link to={resourceRoute(scope, service, parentType, params)}>{parentId}</Link>
              </>
            )}
          </div>
          <h1>{capital(typeTitle(t))}</h1>
          <p>
            {list.loading && !list.data ? "Loading…" : countOf(items.length, t)}
            {cursors.length > 0 && ", more to load"}
            {rows.some((r) => r.tf) && `, ${rows.filter((r) => r.tf).length} from Terraform`}
          </p>
        </div>
        <div className="spacer"></div>
        {!t.parent && tops.length > 1 && (
          <Seg options={tops.map((x) => [x.key, typeTitle(x)] as [string, string])} value={t.key} onChange={(k) => navigate({ page: "list", scope, service, type: k, params: {} })} />
        )}
        {service === "firestore" && (
          <Link to={{ page: "documents", scope, database: "(default)", path: "" }} className="btn">
            Documents
            <Icon name="arrow-up-right" />
          </Link>
        )}
      </div>
      {service === "billing" && t.key === "billingAccounts" && <BillingSpend />}
      <div className={curatedCreate ? "split" : "col"} style={{ flex: 1, minHeight: 0 }}>
        <section className="panel bk" style={{ flex: 1 }}>
          <div className="ph">
            <h2>{capital(typeTitle(t))}</h2>
            {selected.length > 0 && <span className="faint mono" style={{ fontSize: 11 }}>{selected.length} selected</span>}
            <span className="spacer"></span>
            {t.methods.delete && (
              <button className="btn danger" disabled={selected.length === 0} onClick={() => setConfirm(true)}>
                Delete
                <Icon name="trash-2" />
              </button>
            )}
            {selected.length === 1 && (
              <Link to={resourceRoute(scope, service, t, selected[0].ps)} className="btn">
                Open
                <Icon name="arrow-up-right" />
              </Link>
            )}
            <button className="btn" onClick={list.reload} title="Refresh">
              <Icon name="refresh-cw" />
            </button>
            {canCreate && !curatedCreate && (
              <Link to={{ page: "new", scope, service, type: t.key, params }} className="btn primary">
                Create
                <Icon name="plus" />
              </Link>
            )}
          </div>
          <div className="table scroll">
            <div className="tr th" style={{ gridTemplateColumns: grid }}>
              <span></span>
              <span>name</span>
              {cols.map((c) => (
                <span key={c} className="ell">{c}</span>
              ))}
              <span></span>
            </div>
            {rows.map((r) => (
              <div key={r.key} className={"tr click" + (sel.has(r.key) ? " sel" : "")} style={{ gridTemplateColumns: grid }} onClick={() => navigate(resourceRoute(scope, service, t, r.ps))}>
                <span className={"box" + (sel.has(r.key) ? " on" : "")} role="checkbox" aria-checked={sel.has(r.key)} onClick={(e) => { e.stopPropagation(); toggle(r.key); }}>
                  {sel.has(r.key) && <Icon name="check" size={11} />}
                </span>
                <span className="mono ell">{nameOf(t, r.item)}</span>
                {cols.map((c) => (
                  <span key={c} className="mono muted ell">{cellText(aws ? shown(resolve(catalog, service, itemProps[c]), r.item[c]) : r.item[c])}</span>
                ))}
                <span className="r">{r.tf && <span className="tf" title={r.tf.address}>tf</span>}</span>
              </div>
            ))}
            {list.data && items.length === 0 && <div className="empty">No {typeTitle(t)} in {scopeLabel(scope)}{parentId ? ` under ${parentId}` : ""}.</div>}
            {[...(list.data?.errors ?? []), ...later.errors].map((e, i) => <div key={i + e} className="empty err">{e}</div>)}
            {cursors.length > 0 && (
              <div className="empty">
                <button className="btn" onClick={loadMore} disabled={loadingMore}>
                  {loadingMore ? "Loading…" : "Load more"}
                </button>
              </div>
            )}
            {list.error && <div className="empty err">{list.error}</div>}
          </div>
        </section>
        {curatedCreate && <CreateBucket onCreated={list.reload} />}
      </div>
      {confirm && (
        <Dialog title={`${sched ? "Schedule" : "Delete"} ${selected.length === 1 ? nameOf(t, selected[0].item) : `${selected.length} ${typeTitle(t)}`}${sched ? " for deletion" : ""}?`} onClose={() => setConfirm(false)}>
          <p>
            {sched
              ? `This schedules ${selected.map((r) => nameOf(t, r.item)).join(", ")} for deletion in ${sched.days} days. ${cloudNames[cloud].binary} disables ${selected.length === 1 ? "the key" : "the keys"} now and lists ${selected.length === 1 ? "it" : "them"} as pending deletion until then.`
              : `This deletes ${selected.map((r) => nameOf(t, r.item)).join(", ")} from ${cloudNames[cloud].binary}. It can't be undone.`}
            {selected.some((r) => r.tf) && " Terraform still has it in its state: the next apply creates it again."}
          </p>
          <div className="acts">
            <button className="btn" onClick={() => setConfirm(false)}>Cancel</button>
            <button className="btn danger" onClick={del}>{sched ? "Schedule deletion" : "Delete"}</button>
          </div>
        </Dialog>
      )}
    </Work>
  );
}

/** The bucket form from the design. */
function CreateBucket({ onCreated }: { onCreated: () => void }) {
  const { project, scope } = useApp();
  const toast = useToast();
  const locations = useFetch(() => api<string[]>(`projects/${project}/locations`), [project]);
  const [name, setName] = useState("");
  const [location, setLocation] = useState("");
  const [cls, setCls] = useState("STANDARD");
  const [versioning, setVersioning] = useState("off");
  const [labels, setLabels] = useState("");
  const [busy, setBusy] = useState(false);
  const options = useMemo(() => [...new Set([...(locations.data ?? []), "us-central1", "europe-west1", "EU", "US"])], [locations.data]);
  const loc = location || options[0] || "US";
  const create = async () => {
    const lab: Record<string, string> = {};
    for (const pair of labels.split(/[,\s]+/).filter(Boolean)) {
      const [k, v = ""] = pair.split("=");
      lab[k] = v;
    }
    setBusy(true);
    try {
      await gcp("storage", `/storage/v1/b?project=${encodeURIComponent(project)}`, "POST", {
        name, location: loc.toUpperCase(), storageClass: cls, versioning: { enabled: versioning === "on" }, labels: lab,
      });
      toast(`Created ${name}.`);
      setName("");
      onCreated();
    } catch (e) {
      toast((e as Error).message, true);
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="panel">
      <div className="ph">
        <h2>Create bucket</h2>
        <span className="meta">storage/v1</span>
      </div>
      <div className="form scroll">
        <label className="field">
          <span className="label">name</span>
          <div className="input mono">
            <input value={name} onChange={(e) => setName(e.target.value)} placeholder={`${project}-exports`} />
          </div>
        </label>
        <label className="field">
          <span className="label">location</span>
          <div className="input mono">
            <select value={loc} onChange={(e) => setLocation(e.target.value)}>
              {options.map((o) => <option key={o}>{o}</option>)}
            </select>
            <Icon name="chevron-down" />
          </div>
        </label>
        <div className="field">
          <span className="label">storage class</span>
          <Seg full options={[["STANDARD", "Standard"], ["NEARLINE", "Nearline"], ["COLDLINE", "Coldline"], ["ARCHIVE", "Archive"]]} value={cls} onChange={setCls} />
        </div>
        <div className="field">
          <span className="label">versioning</span>
          <Seg full options={[["off", "Off"], ["on", "On"]]} value={versioning} onChange={setVersioning} />
        </div>
        <label className="field">
          <span className="label">labels</span>
          <div className="input mono">
            <input value={labels} onChange={(e) => setLabels(e.target.value)} placeholder="team=data" />
          </div>
        </label>
        <p className="note">Terraform won't manage buckets created here.</p>
        <button className="btn primary block" disabled={!name || busy} onClick={create}>Create bucket</button>
        <Link to={{ page: "new", scope, service: "storage", type: "buckets", params: {} }} className="link">Edit as JSON</Link>
      </div>
    </section>
  );
}

/** Creating any resource: its ids, then the body in the editor. */
export function NewResource({ service, typeKey, params }: { service: string; typeKey: string; params: Params }) {
  const { scope, catalog } = useApp();
  const project = scope.cloud === "gcp" ? scope.project : "";
  const found = useType(service, typeKey);
  const toast = useToast();
  const needs = found ? createNeeds(found.type, params) : null;
  const [ids, setIds] = useState<Params>({});
  if (!found || !needs) return <Work service={service}><p className="muted">{meta(service).title} {typeKey} can't be created here.</p></Work>;
  const { type: t } = found;
  const props = catalog.schemas[service]?.[t.methods[needs.method].body ?? t.schema]?.properties ?? {};
  const aws = isAws(t);
  const start = aws ? createStart(catalog, service, t) : referenceStart(t, props, params, project) ?? (needs.nameInBody && "name" in props ? { name: "" } : {});
  const save = async (body: Record<string, unknown>) => {
    if (scope.cloud === "aws") {
      const call = createCall(t, { ...params, ...body });
      await awsCall(scope, service, call.op, call.body);
      toast("Created.");
      navigate({ page: "list", scope, service, type: t.key, params });
      return;
    }
    const all = { ...params, ...ids };
    const url = createURL(t, needs.method, all, project, ids);
    const res = await gcp<Record<string, unknown>>(service, url, http(t.methods[needs.method])!.http, body);
    toast(res && typeof res.done === "boolean" && !res.done ? "Creating. It shows in the list when it's ready." : "Created.");
    navigate({ page: "list", scope, service, type: t.key, params });
  };
  const missing = [...needs.ids, ...needs.queryIds].filter((p) => !ids[p]);
  const inputs = [...needs.ids, ...needs.queryIds, ...needs.optionalIds];
  return (
    <Work service={service}>
      <div className="head">
        <div>
          <div className="crumb">{scopeLabel(scope)} / {meta(service).title} / {typeTitle(t)}</div>
          <h1>New {singular(typeTitle(t))}</h1>
          <p>{aws ? `Runs ${(t.methods[needs.method] as { op: string }).op}, as an AWS SDK call does.` : `Created through the ${meta(service).api} API, as a client library would.`}</p>
        </div>
      </div>
      {inputs.length > 0 && (
        <div style={{ display: "flex", gap: 12 }}>
          {inputs.map((p) => (
            <label key={p} className="field" style={{ width: 280 }}>
              <span className="label">{p}{needs.optionalIds.includes(p) ? " (optional)" : ""}</span>
              <div className="input mono">
                <input value={ids[p] ?? ""} onChange={(e) => setIds({ ...ids, [p]: e.target.value })} />
              </div>
            </label>
          ))}
        </div>
      )}
      <Editor
        service={service}
        type={t}
        schemaName={t.methods[needs.method].body ?? t.schema}
        original={start}
        title={capital(singular(typeTitle(t)))}
        saveLabel="Create"
        blocked={missing.length ? `Fill in ${missing.join(", ")} first.` : ""}
        onSave={save}
      />
    </Work>
  );
}
