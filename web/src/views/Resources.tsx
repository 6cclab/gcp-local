// design-studio: local-stack / Console {"screen":"resources"}
// design-studio: local-stack / Console {"screen":"aws-resources"}
// design-studio: local-stack / Console {"screen":"aws-resources-empty"}
// design-studio: local-stack / Console {"screen":"resources-empty"}
// design-studio: local-stack / Console {"screen":"aws-resources-error"}
// design-studio: local-stack / Console {"screen":"aws-unmanaged"}
// A service's resources: the side list of services, a type's resources
// from its list call, and creating one (a form for buckets, the editor for
// the rest). For AWS the calls are service operations (lib/aws.ts) in place
// of HTTP calls.

import { ArrowUpRightIcon, PlusIcon, RefreshCwIcon, Trash2Icon } from "lucide-react";
import { BillingSpend } from "./BillingSpend";
import { useEffect, useMemo, useState } from "react";
import { api, awsCall, gcp, useFetch } from "../api";
import { CopyCommand } from "@/components/copy-command";
import { ConfirmDialog } from "@/components/dialogs";
import { EmptyState, StackArt, UnpluggedArt } from "@/components/empty-state";
import { Segmented, SegmentTabs } from "@/components/segmented";
import { Page, PageHeader } from "@/components/page";
import { RowCheckbox } from "@/components/row-checkbox";
import { Badge } from "@/components/ui/badge";
import { Button, buttonVariants } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { useRun } from "@/lib/run";
import { useSelection } from "@/lib/selection";
import { cn } from "@/lib/utils";
import { useApp } from "../App";
import { createCall, createStart, deleteCall, itemName, listCall, listed, scheduledDeletion, shown } from "../lib/aws";
import { cloudNames } from "../lib/cloud";
import { emptyActions, unmanagedHelp } from "../lib/empty";
import {
  type Params, type Type, cellText, columns, countOf, createNeeds, createURL, displayName, fillPath, findType, http, idParam, isAws, isProjectParam, itemParams, referenceStart, resolve,
  listNeeds, listURL, singular, typeTitle,
} from "../lib/catalog";
import { countsOf, summaryPath } from "../lib/overview";
import { type Cursor, firstCursors, nextCursors } from "../lib/paging";
import { scopeLabel, type Scope } from "../lib/routes";
import { groups, meta, serviceMeta } from "../lib/services";
import { managedBy, managedByAws } from "../lib/terraform";
import { Link, navigate, notify } from "../ui";
import { Editor } from "./Editor";
import { Objects } from "./Storage";
import { Realtime } from "./Realtime";

/** The side list: every service by group, with its resource count. */
export function SvcList({ active }: { active: string }) {
  const { scope, catalog, services } = useApp();
  const summary = useFetch(() => api<Record<string, unknown>>(summaryPath(scope)), [JSON.stringify(scope)]);
  const counts = summary.data ? countsOf(scope, summary.data) : {};
  return (
    <Card className="flex-1 overflow-auto p-2">
      {groups.map((g) => (
        <div key={g}>
          <div className="px-2 pt-2.5 pb-1 font-mono text-xs text-faint">{g}</div>
          {serviceMeta
            .filter((s) => s.group === g && (catalog.services.some((c) => c.name === s.name) || s.name === "datastore" || (s.name === "database" && services.some((h) => h.name === "database"))))
            .map((s) => (
              <Link key={s.name} to={{ page: "service", scope, service: s.name }} className={cn("flex h-7 items-center gap-2.5 rounded-md px-2 text-muted-foreground hover:bg-accent", s.name === active && "bg-secondary text-foreground ring-1 ring-border ring-inset")}>
                <s.icon className="size-3.5 flex-none" />
                <span className="truncate">{s.title}</span>
                <span className="ml-auto font-mono text-xs text-faint tabular-nums">{summary.data ? counts[s.name] ?? "" : ""}</span>
              </Link>
            ))}
        </div>
      ))}
    </Card>
  );
}

export function Work({ service, children: body }: { service: string; children: React.ReactNode }) {
  return (
    <Page>
      <div className="grid min-h-0 flex-1 grid-cols-[232px_minmax(0,1fr)] gap-3">
        <SvcList active={service} />
        <div className="flex min-h-0 min-w-0 flex-col gap-4">{body}</div>
      </div>
    </Page>
  );
}

/** A service's page: its first resource type's list (Datastore, which has
 *  no admin resources, lists its kinds). */
export function ServicePage({ service }: { service: string }) {
  const { catalog, cloud, scope } = useApp();
  const svc = catalog.services.find((s) => s.name === service);
  if (service === "datastore") return <Datastore />;
  if (service === "database") return <Realtime instance="" path="" keyName="" />;
  if (!svc) {
    const { title } = meta(service);
    const help = unmanagedHelp(cloud, service, title);
    return (
      <Work service={service}>
        <PageHeader crumb={`${scopeLabel(scope)} / ${title}`} title={title} />
        <EmptyState art={<UnpluggedArt />} title={`The console has no pages for ${title}`} actions={help.command && <CopyCommand text={help.command} />}>
          {help.line}
        </EmptyState>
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
  const failed = summary.error || summary.data?.Datastore?.Error;
  return (
    <Work service="datastore">
      <PageHeader
        crumb={`${project} / Datastore`}
        title="Kinds"
        description={`${kinds.length} kinds with entities. Read and write entities with the Datastore client libraries.`}
      />
      <Card className={cn(kinds.length > 0 ? "flex-none" : "flex-1")}>
        {summary.loading && !summary.error && <Empty>Loading…</Empty>}
        {failed && (
          <EmptyState art={<StackArt icon={meta("datastore").icon} error />} title="Couldn't load kinds" mono actions={<Button onClick={summary.reload}>Try again<RefreshCwIcon data-icon="inline-end" /></Button>}>
            {failed}
          </EmptyState>
        )}
        {kinds.length > 0 && (
          <Table aria-label="Kinds">
            <TableBody>
              {kinds.map((k) => (
                <TableRow key={k}>
                  <TableCell className="font-mono">{k}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        {summary.data && !failed && kinds.length === 0 && (
          <EmptyState art={<StackArt icon={meta("datastore").icon} />} title={`No entities in ${project}`}>
            The emulator starts with the first request.
          </EmptyState>
        )}
      </Card>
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
  const { sel, toggle, clear } = useSelection<string>();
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
  if (!found) return <Work service={service}><p className="text-muted-foreground">{meta(service).title} has no resource type {typeKey}.</p></Work>;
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
  const tfCount = selected.filter((r) => r.tf).length;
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
    clear();
    list.reload();
    if (errs.length) notify(errs.join("\n"), true);
    else if (sched) notify(selected.length === 1 ? `Scheduled ${nameOf(t, selected[0].item)} for deletion.` : `Scheduled ${selected.length} ${typeTitle(t)} for deletion.`);
    else notify(selected.length === 1 ? `Deleted ${nameOf(t, selected[0].item)}.` : `Deleted ${selected.length} ${typeTitle(t)}.`);
  };
  const canCreate = !!createNeeds(t, params);
  const curatedCreate = service === "storage" && t.key === "buckets";
  // A list that read nothing and has an error failed; any other errors stay as lines under the rows.
  const readErrors = [...(list.data?.errors ?? []), ...later.errors];
  const failed = list.error || (items.length === 0 ? readErrors[0] : undefined);
  const otherErrors = list.error || items.length > 0 ? readErrors : readErrors.slice(1);
  const empty = !!list.data && items.length === 0 && !failed;
  const emptyHelp = emptyActions(cloud, service, t.key, canCreate || curatedCreate);
  // The panel beside the list is the bucket form; any other type's form is its Create page.
  const startCreate = () => (curatedCreate ? document.getElementById("bucket-name")?.focus() : navigate({ page: "new", scope, service, type: t.key, params }));
  // The name column takes twice a value column's share of what the fixed ones leave.
  const nameWidth = cols.length > 0 ? `calc((100% - 92px) * ${(2 / (2 + cols.length)).toFixed(4)})` : undefined;

  return (
    <Work service={service}>
      <PageHeader
        crumb={
          <>
            {scopeLabel(scope)} / {meta(service).title}
            {parentType && (
              <>
                {" / "}
                <Link to={resourceRoute(scope, service, parentType, params)}>{parentId}</Link>
              </>
            )}
          </>
        }
        title={capital(typeTitle(t))}
        description={
          <>
            {list.loading && !list.data ? "Loading…" : countOf(items.length, t)}
            {cursors.length > 0 && ", more to load"}
            {rows.some((r) => r.tf) && `, ${rows.filter((r) => r.tf).length} from Terraform`}
          </>
        }
        actions={
          <>
            {!t.parent && tops.length > 1 && (
              <SegmentTabs label="Resource types" options={tops.map((x) => [x.key, typeTitle(x)] as [string, string])} value={t.key} onChange={(k) => navigate({ page: "list", scope, service, type: k, params: {} })} />
            )}
            {service === "firestore" && (
              <Link to={{ page: "documents", scope, database: "(default)", path: "" }} className={buttonVariants()}>
                Documents
                <ArrowUpRightIcon data-icon="inline-end" />
              </Link>
            )}
          </>
        }
      />
      {service === "billing" && t.key === "billingAccounts" && <BillingSpend />}
      <div className={cn("min-h-0 flex-1", curatedCreate ? "grid grid-cols-[minmax(0,1fr)_320px] gap-3" : "flex min-w-0 flex-col gap-4")}>
        <Card className="flex-1">
          <CardHeader>
            <CardTitle>{capital(typeTitle(t))}</CardTitle>
            {selected.length > 0 && <span className="font-mono text-xs text-faint">{selected.length} selected</span>}
            <CardAction>
              {t.methods.delete && (
                <Button variant="destructive" disabled={selected.length === 0} onClick={() => setConfirm(true)}>
                  Delete
                  <Trash2Icon data-icon="inline-end" />
                </Button>
              )}
              {selected.length === 1 && (
                <Link to={resourceRoute(scope, service, t, selected[0].ps)} className={buttonVariants()}>
                  Open
                  <ArrowUpRightIcon data-icon="inline-end" />
                </Link>
              )}
              <Button onClick={list.reload} title="Refresh">
                <RefreshCwIcon />
              </Button>
              {canCreate && !curatedCreate && !failed && (
                // An empty list's own Create button is the one accent; this one steps back.
                <Link to={{ page: "new", scope, service, type: t.key, params }} className={buttonVariants({ variant: empty && emptyHelp.create ? "outline" : "default" })}>
                  Create
                  <PlusIcon data-icon="inline-end" />
                </Link>
              )}
            </CardAction>
          </CardHeader>
          <CardContent>
            {items.length > 0 && <Table aria-label={capital(typeTitle(t))}>
              <colgroup>
                <col className="w-[36px]" />
                <col style={nameWidth ? { width: nameWidth } : undefined} />
                {cols.map((c) => (
                  <col key={c} />
                ))}
                <col className="w-[56px]" />
              </colgroup>
              <TableHeader>
                <TableRow className="h-[34px]">
                  <TableHead />
                  <TableHead>name</TableHead>
                  {cols.map((c) => (
                    <TableHead key={c} className="truncate">{c}</TableHead>
                  ))}
                  <TableHead />
                </TableRow>
              </TableHeader>
              <TableBody>
                {rows.map((r) => (
                  <TableRow key={r.key} className="cursor-pointer hover:bg-accent" data-state={sel.has(r.key) ? "selected" : undefined} onClick={() => navigate(resourceRoute(scope, service, t, r.ps))}>
                    <TableCell className="overflow-visible">
                      <RowCheckbox checked={sel.has(r.key)} onToggle={() => toggle(r.key)} label={`Select ${nameOf(t, r.item)}`} />
                    </TableCell>
                    <TableCell className="font-mono">{nameOf(t, r.item)}</TableCell>
                    {cols.map((c) => (
                      <TableCell key={c} className="font-mono text-muted-foreground">{cellText(aws ? shown(resolve(catalog, service, itemProps[c]), r.item[c]) : r.item[c])}</TableCell>
                    ))}
                    <TableCell className="text-right">{r.tf && <Badge variant="outline" size="xs" title={r.tf.address}>tf</Badge>}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>}
            {empty && (
              <EmptyState
                art={<StackArt icon={meta(service).icon} />}
                title={`No ${typeTitle(t)} in ${scopeLabel(scope)}${parentId ? ` under ${parentId}` : ""}`}
                actions={
                  (emptyHelp.command || emptyHelp.create) && (
                    <>
                      {emptyHelp.command && <CopyCommand text={emptyHelp.command} />}
                      {emptyHelp.create && <Button variant="default" onClick={startCreate}>Create {singular(typeTitle(t))}</Button>}
                    </>
                  )
                }
              >
                {emptyHelp.line}
              </EmptyState>
            )}
            {failed && (
              <EmptyState art={<StackArt icon={meta(service).icon} error />} title={`Couldn't load ${typeTitle(t)}`} mono actions={<Button onClick={list.reload}>Try again<RefreshCwIcon data-icon="inline-end" /></Button>}>
                {failed}
              </EmptyState>
            )}
            {otherErrors.map((e, i) => <Empty key={i + e} tone="error">{e}</Empty>)}
            {cursors.length > 0 && (
              <Empty className="items-start">
                <Button onClick={loadMore} disabled={loadingMore}>
                  {loadingMore ? "Loading…" : "Load more"}
                </Button>
              </Empty>
            )}
          </CardContent>
        </Card>
        {curatedCreate && <CreateBucket onCreated={list.reload} />}
      </div>
      {confirm && (
        <ConfirmDialog
          title={`${sched ? "Schedule" : "Delete"} ${selected.length === 1 ? nameOf(t, selected[0].item) : `${selected.length} ${typeTitle(t)}`}${sched ? " for deletion" : ""}?`}
          confirmLabel={sched ? "Schedule deletion" : "Delete"}
          onConfirm={del}
          onClose={() => setConfirm(false)}
        >
          {sched
            ? `This schedules ${selected.map((r) => nameOf(t, r.item)).join(", ")} for deletion in ${sched.days} days. ${cloudNames[cloud].binary} disables ${selected.length === 1 ? "the key" : "the keys"} now and lists ${selected.length === 1 ? "it" : "them"} as pending deletion until then.`
            : `This deletes ${selected.map((r) => nameOf(t, r.item)).join(", ")} from ${cloudNames[cloud].binary}. It can't be undone.`}
          {tfCount > 0 && ` Terraform still has ${tfCount === 1 ? "it" : "them"} in its state: the next apply creates ${tfCount === 1 ? "it" : "them"} again.`}
        </ConfirmDialog>
      )}
    </Work>
  );
}

/** The bucket form from the design. */
function CreateBucket({ onCreated }: { onCreated: () => void }) {
  const { project, scope } = useApp();
  const locations = useFetch(() => api<string[]>(`projects/${project}/locations`), [project]);
  const [name, setName] = useState("");
  const [location, setLocation] = useState("");
  const [cls, setCls] = useState("STANDARD");
  const [versioning, setVersioning] = useState("off");
  const [labels, setLabels] = useState("");
  const { run, busy } = useRun();
  const options = useMemo(() => [...new Set([...(locations.data ?? []), "us-central1", "europe-west1", "EU", "US"])], [locations.data]);
  const loc = location || options[0] || "US";
  const create = () =>
    run(async () => {
      const lab: Record<string, string> = {};
      for (const pair of labels.split(/[,\s]+/).filter(Boolean)) {
        const [k, v = ""] = pair.split("=");
        lab[k] = v;
      }
      await gcp("storage", `/storage/v1/b?project=${encodeURIComponent(project)}`, "POST", {
        name, location: loc.toUpperCase(), storageClass: cls, versioning: { enabled: versioning === "on" }, labels: lab,
      });
      notify(`Created ${name}.`);
      setName("");
      onCreated();
    });
  return (
    <Card>
      <CardHeader>
        <CardTitle>Create bucket</CardTitle>
        <CardDescription className="ml-auto">storage/v1</CardDescription>
      </CardHeader>
      <CardContent className="p-4">
        <FieldGroup>
          <Field>
            <FieldLabel htmlFor="bucket-name" className="font-mono text-xs font-normal text-faint">name</FieldLabel>
            <Input id="bucket-name" className="font-mono" value={name} onChange={(e) => setName(e.target.value)} placeholder={`${project}-exports`} />
          </Field>
          <Field>
            <FieldLabel htmlFor="bucket-location" className="font-mono text-xs font-normal text-faint">location</FieldLabel>
            <Select value={loc} onValueChange={(v) => v && setLocation(v)}>
              <SelectTrigger id="bucket-location" className="font-mono">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {options.map((o) => <SelectItem key={o} value={o}>{o}</SelectItem>)}
              </SelectContent>
            </Select>
          </Field>
          <Field>
            <FieldLabel className="font-mono text-xs font-normal text-faint">storage class</FieldLabel>
            <Segmented label="Storage class" full options={[["STANDARD", "Standard"], ["NEARLINE", "Nearline"], ["COLDLINE", "Coldline"], ["ARCHIVE", "Archive"]]} value={cls} onChange={setCls} />
          </Field>
          <Field>
            <FieldLabel className="font-mono text-xs font-normal text-faint">versioning</FieldLabel>
            <Segmented label="Versioning" full options={[["off", "Off"], ["on", "On"]]} value={versioning} onChange={setVersioning} />
          </Field>
          <Field>
            <FieldLabel htmlFor="bucket-labels" className="font-mono text-xs font-normal text-faint">labels</FieldLabel>
            <Input id="bucket-labels" className="font-mono" value={labels} onChange={(e) => setLabels(e.target.value)} placeholder="team=data" />
          </Field>
          <p className="my-[1em] text-sm text-pretty text-muted-foreground">Terraform won't manage buckets created here.</p>
          <Button variant="default" size="block" disabled={!name || busy} onClick={create}>Create bucket</Button>
          <Link to={{ page: "new", scope, service: "storage", type: "buckets", params: {} }} className="text-center text-sm text-muted-foreground">Edit as JSON</Link>
        </FieldGroup>
      </CardContent>
    </Card>
  );
}

/** Creating any resource: its ids, then the body in the editor. */
export function NewResource({ service, typeKey, params }: { service: string; typeKey: string; params: Params }) {
  const { scope, catalog } = useApp();
  const project = scope.cloud === "gcp" ? scope.project : "";
  const found = useType(service, typeKey);
  const needs = found ? createNeeds(found.type, params) : null;
  const [ids, setIds] = useState<Params>({});
  if (!found || !needs) return <Work service={service}><p className="text-muted-foreground">{meta(service).title} {typeKey} can't be created here.</p></Work>;
  const { type: t } = found;
  const props = catalog.schemas[service]?.[t.methods[needs.method].body ?? t.schema]?.properties ?? {};
  const aws = isAws(t);
  const start = aws ? createStart(catalog, service, t) : referenceStart(t, props, params, project) ?? (needs.nameInBody && "name" in props ? { name: "" } : {});
  const save = async (body: Record<string, unknown>) => {
    if (scope.cloud === "aws") {
      const call = createCall(t, { ...params, ...body });
      await awsCall(scope, service, call.op, call.body);
      notify("Created.");
      navigate({ page: "list", scope, service, type: t.key, params });
      return;
    }
    const all = { ...params, ...ids };
    const url = createURL(t, needs.method, all, project, ids);
    const res = await gcp<Record<string, unknown>>(service, url, http(t.methods[needs.method])!.http, body);
    notify(res && typeof res.done === "boolean" && !res.done ? "Creating. It shows in the list when it's ready." : "Created.");
    navigate({ page: "list", scope, service, type: t.key, params });
  };
  const missing = [...needs.ids, ...needs.queryIds].filter((p) => !ids[p]);
  const inputs = [...needs.ids, ...needs.queryIds, ...needs.optionalIds];
  return (
    <Work service={service}>
      <PageHeader
        crumb={`${scopeLabel(scope)} / ${meta(service).title} / ${typeTitle(t)}`}
        title={`New ${singular(typeTitle(t))}`}
        description={aws ? `Runs ${(t.methods[needs.method] as { op: string }).op}, as an AWS SDK call does.` : `Created through the ${meta(service).api} API, as a client library would.`}
      />
      {inputs.length > 0 && (
        <div className="flex gap-3">
          {inputs.map((p) => (
            <Field key={p} className="w-[280px]">
              <FieldLabel htmlFor={`new-${p}`} className="font-mono text-xs font-normal text-faint">{p}{needs.optionalIds.includes(p) ? " (optional)" : ""}</FieldLabel>
              <Input id={`new-${p}`} className="font-mono" value={ids[p] ?? ""} onChange={(e) => setIds({ ...ids, [p]: e.target.value })} />
            </Field>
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
