// design-studio: local-stack / Console {"screen":"resource"}
// design-studio: local-stack / Console {"screen":"aws-resource"}
// One resource: its fields edited in place, its JSON in the editor, its
// activity, and the actions its type has (pull messages, add a secret
// version, run a job, invoke a function). For AWS the reads and writes are
// service operations (lib/aws.ts).

import { ChevronRightIcon, FileCode2Icon, PencilIcon, Trash2Icon } from "lucide-react";
import { useState } from "react";
import { api, awsCall, gcp, useFetch } from "../api";
import { ConfirmDialog } from "@/components/dialogs";
import { HclDiff } from "@/components/hcl-diff";
import { LogLine } from "@/components/log-line";
import { PageHeader } from "@/components/page";
import { SegmentTabs } from "@/components/segmented";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardFooter, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableRow } from "@/components/ui/table";
import { useRun } from "@/lib/run";
import { cn } from "@/lib/utils";
import { useApp } from "../App";
import { canChange, deleteCall, describe as describeAws, getCall, resourceOf, saveCalls, scheduledDeletion, shortId, shown } from "../lib/aws";
import { type AwsLogEntry, logsPath } from "../lib/awslogs";
import { cloudNames } from "../lib/cloud";
import { type Params, type Type, children, fillPath, http, idParam, isAws, isOutputOnly, resolve, singular, typeTitle } from "../lib/catalog";
import { changedFields, saveRequest, type Obj } from "../lib/edit";
import { clock, message, resourceFilter, source, type LogEntry } from "../lib/logs";
import { scopeLabel, type Route, type Scope } from "../lib/routes";
import { meta } from "../lib/services";
import { drift, flattenAttributes, hclDiff, liveDrift, managedBy, managedByAws, type TFResource } from "../lib/terraform";
import { Link, navigate, notify } from "../ui";
import { Actions, awsLogGroup, hasActions } from "./Actions";
import { DriftDialog, Editor } from "./Editor";
import { Invoke } from "./Invoke";
import { firstCursors } from "../lib/paging";
import { capital, listPages, resourceRoute, useType, Work } from "./Resources";
import type { Field } from "../lib/bigquery";
import { Incidents, JobRuns, Messages, Publish, Query, TableRows, TaskLog, Versions } from "./Curated";

type ResourceRoute = Extract<Route, { page: "resource" }>;

/** The grid under a resource's header: panels side by side. */
const detail = "grid min-h-0 flex-1 gap-3";
/** Panels stacked in one column of it. */
const stack = "flex min-w-0 flex-col gap-4";

/** Reads an AWS resource: its get operation, or, for a type that has none, its
 *  item in the list. */
async function readAws(scope: Extract<Scope, { cloud: "aws" }>, service: string, t: Type, params: Params): Promise<Obj> {
  const call = getCall(t, params);
  if (call) return resourceOf(t, await awsCall<Obj>(scope, service, call.op, call.body));
  const id = t.id!;
  const parent = Object.fromEntries(Object.entries(params).filter(([k]) => k !== id));
  let cursors = firstCursors([parent]);
  while (cursors.length > 0) {
    const page = await listPages(service, t, scope, cursors);
    if (page.errors.length) throw new Error(page.errors[0]);
    const hit = page.items.find((r) => r.params[id] === params[id]);
    if (hit) return hit.item;
    cursors = page.more;
  }
  throw new Error(`Couldn't find ${params[id]}.`);
}

export function ResourcePage({ route }: { route: ResourceRoute }) {
  const { scope, cloud, project, terraform, catalog } = useApp();
  const { service } = route;
  const found = useType(service, route.type);
  const [pending, setPending] = useState<Obj | null>(null);
  const [confirmDelete, setConfirmDelete] = useState(false);
  const t = found?.type;
  const params: Params = t ? { ...route.params, [idParam(t)]: route.id } : {};
  const aws = !!t && isAws(t);
  const get = http(t?.methods.get);
  let getPath = "";
  try {
    getPath = get ? fillPath(get.path, params, project) : "";
  } catch {
    getPath = "";
  }
  const res = useFetch(
    () => {
      if (aws && scope.cloud === "aws") return readAws(scope, service, t!, params);
      return getPath ? gcp<Obj>(service, getPath) : Promise.reject(new Error("This resource type can't be read on its own."));
    },
    [aws ? JSON.stringify([scope, params, route.type]) : getPath],
  );
  if (!found || !t) return <Work service={service}><p className="text-muted-foreground">{meta(service).title} has no resource type {route.type}.</p></Work>;
  const { svc } = found;
  const item = res.data;
  const tf = item ? (aws ? managedByAws(terraform, service, t.key, route.id, item) : managedBy(terraform, service, t.name, getPath, item)) : undefined;
  const invokable = (service === "functions" && t.key === "projects.locations.functions") || (service === "run" && t.key === "projects.locations.services");
  const hasActivity = !aws || awsLogGroup(service, t, params) !== "";
  const tabs: [string, string][] = [["fields", "Fields"], ["json", "JSON"], ...(invokable ? [["invoke", "Invoke"] as [string, string]] : []), ...(hasActivity ? [["activity", "Activity"] as [string, string]] : [])];
  // What the next terraform apply compares: a queue's attributes beside its other fields.
  const view = (o: Obj) => (aws ? flattenAttributes(o) : o);
  const tab = tabs.some(([k]) => k === route.tab) ? route.tab : "fields";
  const setTab = (k: string) => navigate({ ...route, tab: k === "fields" ? "" : k }, true);

  const doSave = async (after: Obj) => {
    setPending(null);
    try {
      if (scope.cloud === "aws") {
        for (const call of saveCalls(catalog, service, t, item!, after, params)) await awsCall(scope, service, call.op, call.body);
        notify("Saved.");
        res.reload();
        return;
      }
      const req = saveRequest(catalog, service, t, item!, after);
      if (!req) return;
      const m = http(t.methods.patch ?? t.methods.update)!;
      const q = new URLSearchParams(req.query).toString();
      const out = await gcp<Obj>(service, fillPath(m.path, params, project) + (q ? "?" + q : ""), req.method, req.body);
      notify(out && out.done === false ? "Saving. The changes show when the operation finishes." : "Saved.");
      res.reload();
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  const requestSave = async (after: Obj) => {
    if (tf) {
      const d = drift(tf, changedFields(view(item!), view(after)), view(after), view(item!));
      if (d.drift.length > 0) {
        setPending(after);
        return;
      }
    }
    await doSave(after);
  };
  const sched = aws ? scheduledDeletion(t) : undefined;
  const del = async () => {
    setConfirmDelete(false);
    try {
      if (scope.cloud === "aws") {
        const call = deleteCall(t, params);
        await awsCall(scope, service, call.op, call.body);
      } else {
        const m = http(t.methods.delete)!;
        await gcp(service, fillPath(m.path, params, project), m.http);
      }
      notify(sched ? `Scheduled ${route.id} for deletion.` : `Deleted ${route.id}.`);
      navigate({ page: "list", scope, service, type: t.key, params: route.params });
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  const parentType = t.parent ? svc.types.find((x) => x.key === t.parent) : undefined;

  return (
    <Work service={service}>
      <PageHeader
        mono
        crumb={
          <>
            {scopeLabel(scope)} / {meta(service).title}
            {parentType && (
              <>
                {" / "}
                <Link to={resourceRoute(scope, service, parentType, route.params)}>{route.params[idParam(parentType)]}</Link>
              </>
            )}
            {" / "}
            <Link to={{ page: "list", scope, service, type: t.key, params: route.params }}>{typeTitle(t)}</Link>
          </>
        }
        title={<span className="block truncate" title={route.id}>{aws ? shortId(route.id) : route.id}</span>}
        description={<span className="block truncate">{item ? (aws ? describeAws(item) : describe(service, t, item)) : res.error ? "" : "Loading…"}</span>}
        actions={
          <>
            {t.methods.delete && (
              <Button variant="destructive" onClick={() => setConfirmDelete(true)}>
                Delete
                <Trash2Icon data-icon="inline-end" />
              </Button>
            )}
            <SegmentTabs label="Resource views" options={tabs} value={tab} onChange={setTab} />
          </>
        }
      />
      {tf && <TFBanner tf={tf} />}
      {tf && item && <TerraformDrift tf={tf} item={view(item)} />}
      {res.error && <Empty tone="error">{res.error}</Empty>}
      {item && tab === "fields" && (
        <div className={cn(detail, curated.includes(`${service}/${t.key}`) || children(svc, t.key).length > 0 || (aws && hasActions(service, t.key)) ? "grid-cols-[minmax(0,1fr)_500px]" : "grid-cols-[minmax(0,1fr)]")}>
          <Fields key={JSON.stringify(item)} service={service} type={t} item={item} onSave={requestSave} />
          <Side service={service} type={t} params={params} item={item} getPath={getPath} />
        </div>
      )}
      {item && tab === "json" && (
        <Editor key={JSON.stringify(item)} service={service} type={t} schemaName={t.schema} original={item} title={capital(singular(typeTitle(t)))} onSave={requestSave} />
      )}
      {item && tab === "invoke" && <Invoke service={service} item={item} />}
      {item && tab === "activity" && (aws ? <AwsActivity group={awsLogGroup(service, t, params)} /> : <Activity service={service} type={t} id={route.id} item={item} />)}
      {pending && tf && <DriftDialog tf={tf} name={route.id} changed={changedFields(view(item!), view(pending))} before={view(item!)} after={view(pending)} onCancel={() => setPending(null)} onSave={() => doSave(pending)} />}
      {confirmDelete && (
        <ConfirmDialog title={sched ? `Schedule ${route.id} for deletion?` : `Delete ${route.id}?`} confirmLabel={sched ? "Schedule deletion" : "Delete"} onConfirm={del} onClose={() => setConfirmDelete(false)}>
          {sched ? (
            <>
              This schedules <span className="font-mono">{route.id}</span> for deletion in {sched.days} days. {cloudNames[cloud].binary} disables the key now and lists it as pending deletion until then.
            </>
          ) : (
            <>
              This deletes <span className="font-mono">{route.id}</span> from {cloudNames[cloud].binary}. It can't be undone.
            </>
          )}
          {tf && " Terraform still has it in its state: the next apply creates it again."}
        </ConfirmDialog>
      )}
    </Work>
  );
}

function TerraformDrift({ tf, item }: { tf: TFResource; item: Obj }) {
  const changes = liveDrift(tf, item);
  if (!changes.length) return <p className="my-[1em] text-muted-foreground">No Terraform drift detected.</p>;
  return (
    <Alert variant="info">
      <details className="w-full">
        <summary>Terraform drift in {changes.length === 1 ? "1 attribute" : `${changes.length} attributes`}</summary>
        <HclDiff lines={hclDiff(changes).lines} />
      </details>
    </Alert>
  );
}

export function TFBanner({ tf }: { tf: TFResource }) {
  return (
    <Alert variant="info">
      <FileCode2Icon />
      <AlertTitle>
        Managed by Terraform: <span className="font-mono">{tf.address}</span> in <span className="font-mono">{tf.dir}</span>.
      </AlertTitle>
      <AlertDescription>terraform apply will revert changes made here.</AlertDescription>
    </Alert>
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
  const { project, catalog, cloud } = useApp();
  if (cloud === "aws" && hasActions(service, t.key)) {
    return (
      <div className={stack}>
        <Actions service={service} type={t} params={params} item={item} />
        <Kids service={service} type={t} params={params} />
      </div>
    );
  }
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
    <div className={stack}>
      {query}
      <InThis service={service} type={t} kids={kids} params={params} />
    </div>
  );
}

/** The types under this one, when it has any. */
function Kids({ service, type: t, params }: { service: string; type: Type; params: Params }) {
  const { catalog } = useApp();
  const kids = children(catalog.services.find((s) => s.name === service)!, t.key);
  return kids.length ? <InThis service={service} type={t} kids={kids} params={params} /> : null;
}

function InThis({ service, type: t, kids, params }: { service: string; type: Type; kids: Type[]; params: Params }) {
  const { scope } = useApp();
  return (
    <Card className="flex-none">
      <CardHeader>
        <CardTitle>In this {singular(typeTitle(t))}</CardTitle>
      </CardHeader>
      <Table aria-label={`In this ${singular(typeTitle(t))}`}>
        <TableBody>
          {kids.map((k) => (
            <TableRow key={k.key} className="hover:bg-accent">
              <TableCell className="p-0 first:pl-0 last:pr-0">
                <Link to={{ page: "list", scope, service, type: k.key, params }} className="flex h-10 items-center justify-between px-4">
                  <span>{capital(typeTitle(k))}</span>
                  <ChevronRightIcon />
                </Link>
              </TableCell>
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </Card>
  );
}

/** The fields, with the short writable ones edited in place. */
function Fields({ service, type: t, item, onSave }: { service: string; type: Type; item: Obj; onSave: (after: Obj) => Promise<void> }) {
  const { catalog } = useApp();
  const [draft, setDraft] = useState<Obj>(item);
  const [editing, setEditing] = useState("");
  const { run, busy } = useRun();
  const props = catalog.schemas[service]?.[t.schema]?.properties ?? {};
  const changed = changedFields(item, draft);
  const aws = isAws(t);
  const canSave = !!(t.methods.patch || t.methods.update);
  const editable = (k: string) => {
    const s = resolve(catalog, service, props[k]);
    const v = item[k];
    return canSave && !!s && !isOutputOnly(props[k]) && !isOutputOnly(s) && k !== "name" && ["string", "integer", "number", "boolean"].includes(s.type ?? "") && (v === undefined || typeof v !== "object") && (!aws || canChange(catalog, service, t, k));
  };
  const set = (k: string, raw: string) => {
    const s = resolve(catalog, service, props[k]);
    const v = s?.type === "integer" || s?.type === "number" ? (raw === "" ? undefined : Number(raw)) : s?.type === "boolean" ? raw === "true" : raw;
    setDraft({ ...draft, [k]: v });
  };
  // An AWS resource doesn't carry a field it has no value for (a bucket that
  // was never versioned has no Status), so the ones that can be set show too.
  // A queue's or a topic's settings are a map: each is a row of its own, to read (JSON edits them).
  const attrs = aws && typeof item.Attributes === "object" && item.Attributes !== null && !Array.isArray(item.Attributes) ? (item.Attributes as Obj) : undefined;
  const keys = (aws ? [...new Set([...Object.keys(item), ...Object.keys(props).filter(editable)])] : Object.keys(item)).filter((k) => !(attrs && k === "Attributes"));
  return (
    <Card>
      <CardHeader>
        <CardTitle>Fields</CardTitle>
        <CardDescription className="ml-auto">{t.schema}</CardDescription>
      </CardHeader>
      <CardContent>
        <Table aria-label="Fields">
          <colgroup>
            <col className="w-[172px]" />
            <col />
            <col className="w-[42px]" />
          </colgroup>
          <TableBody>
            {keys.map((k) => (
              <TableRow key={k} className="h-11">
                <TableCell className="font-mono text-faint" title={k}>{k}</TableCell>
                {editing === k ? (
                  <TableCell>
                    <span className="flex items-center gap-2">
                      {resolve(catalog, service, props[k])?.type === "boolean" ? (
                        <Select
                          defaultOpen
                          value={String(draft[k] ?? false)}
                          onValueChange={(v) => {
                            if (v) set(k, v);
                            setEditing("");
                          }}
                          onOpenChange={(open) => {
                            if (!open) setEditing("");
                          }}
                        >
                          <SelectTrigger aria-label={k} autoFocus className="h-[30px] w-60 font-mono">
                            <SelectValue />
                          </SelectTrigger>
                          <SelectContent>
                            <SelectItem value="true">true</SelectItem>
                            <SelectItem value="false">false</SelectItem>
                          </SelectContent>
                        </Select>
                      ) : (
                        <Input autoFocus aria-label={k} className="h-[30px] w-60 font-mono" value={String(draft[k] ?? "")} onChange={(e) => set(k, e.target.value)} onBlur={() => setEditing("")} onKeyDown={(e) => e.key === "Enter" && setEditing("")} />
                      )}
                      {draft[k] !== item[k] && <span className="font-mono text-xs text-faint">was {String(item[k] ?? "unset")}</span>}
                    </span>
                  </TableCell>
                ) : (
                  <TableCell className="font-mono" title={fmt(draft[k])}>
                    {fmt(aws ? shown(resolve(catalog, service, props[k]), draft[k]) : draft[k])}
                    {draft[k] !== item[k] && <span className="text-xs text-faint"> (was {String(item[k] ?? "unset")})</span>}
                  </TableCell>
                )}
                <TableCell>
                  {editable(k) && (
                    <button type="button" className="flex text-faint" title={`Edit ${k}`} aria-label={`Edit ${k}`} onClick={() => setEditing(k)}>
                      <PencilIcon className="size-[13px]" />
                    </button>
                  )}
                </TableCell>
              </TableRow>
            ))}
            {attrs && Object.entries(attrs).map(([k, v]) => (
              <TableRow key={`attribute ${k}`} className="h-11">
                <TableCell className="font-mono text-faint" title={k}>{k}</TableCell>
                <TableCell className="font-mono" title={fmt(v)}>{fmt(v)}</TableCell>
                <TableCell />
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </CardContent>
      {changed.length > 0 && (
        <CardFooter>
          <span className="font-mono text-xs text-faint">{changed.length === 1 ? "1 change" : `${changed.length} changes`}</span>
          <Button className="ml-auto" onClick={() => setDraft(item)}>Revert</Button>
          <Button variant="default" disabled={busy} onClick={() => run(() => onSave(draft))}>
            Save
          </Button>
        </CardFooter>
      )}
    </Card>
  );
}

function fmt(v: unknown): string {
  if (v === undefined) return "";
  if (typeof v === "object") return JSON.stringify(v);
  return String(v);
}

/** Log entries about the resource, and its build or task log. */
function Activity({ service, type: t, id, item }: { service: string; type: Type; id: string; item: Obj }) {
  const { project, scope } = useApp();
  const filter = resourceFilter(service, t.name, id);
  const entries = useFetch(
    () => (filter ? gcp<{ entries?: LogEntry[] }>("logging", "/v2/entries:list", "POST", { resourceNames: [`projects/${project}`], filter, orderBy: "timestamp desc", pageSize: 50 }) : Promise.resolve({ entries: [] })),
    [filter, project],
  );
  const isFunction = service === "functions" && t.name === "functions";
  const build = useFetch(() => (isFunction ? api<string>(`build-log?function=${encodeURIComponent(String(item.name))}`) : Promise.resolve("")), [isFunction, item.name]);
  const isTask = service === "run" && t.name === "tasks";
  return (
    <div className={cn(detail, isFunction || isTask ? "grid-cols-[minmax(0,1fr)_minmax(0,1fr)]" : "grid-cols-[minmax(0,1fr)]")}>
      <Card>
        <CardHeader>
          <CardTitle>Log entries</CardTitle>
          {filter && <Link to={{ page: "logs", scope, filter }} className="ml-auto font-mono text-xs text-faint">Open in Logs</Link>}
        </CardHeader>
        <CardContent>
          {!filter && <Empty>gcp-local doesn't write log entries for {typeTitle(t)}.</Empty>}
          {entries.loading && !entries.error && <Empty>Loading…</Empty>}
          {entries.error && <Empty tone="error">{entries.error}</Empty>}
          {(entries.data?.entries ?? []).map((e, i) => (
            <LogLine key={e.insertId ?? i} time={clock(e.timestamp)} source={source(e)}>{message(e)}</LogLine>
          ))}
          {filter && entries.data && !entries.data.entries?.length && <Empty>No entries about {id} yet.</Empty>}
        </CardContent>
      </Card>
      {isFunction && (
        <Card>
          <CardHeader><CardTitle>Build log</CardTitle></CardHeader>
          <CardContent className="block px-4 py-3 font-mono text-sm leading-5 whitespace-pre-wrap text-muted-foreground [overflow-wrap:anywhere]">{build.data || (build.error ?? (build.loading ? "Loading…" : ""))}</CardContent>
        </Card>
      )}
      {isTask && <TaskLog task={String(item.name)} />}
    </div>
  );
}

/** A log group's latest events, for the resources that write to one. */
function AwsActivity({ group }: { group: string }) {
  const { scope } = useApp();
  const entries = useFetch(
    () => api<{ entries: AwsLogEntry[] }>(logsPath(scope, { group, limit: 50 })),
    [group, JSON.stringify(scope)],
  );
  return (
    <div className={cn(detail, "grid-cols-[minmax(0,1fr)]")}>
      <Card>
        <CardHeader>
          <CardTitle>Log events</CardTitle>
          <Link to={{ page: "logs", scope, filter: "" }} className="ml-auto font-mono text-xs text-faint">Open in Logs</Link>
        </CardHeader>
        <CardContent>
          {entries.loading && !entries.error && <Empty>Loading…</Empty>}
          {entries.error && <Empty tone="error">{entries.error}</Empty>}
          {(entries.data?.entries ?? []).map((e) => (
            <LogLine key={e.id} time={clock(new Date(e.timestamp).toISOString())} source={e.stream}>{e.message.replace(/\s+$/, "")}</LogLine>
          ))}
          {entries.data && entries.data.entries.length === 0 && <Empty>No events in {group} yet.</Empty>}
        </CardContent>
      </Card>
    </div>
  );
}
