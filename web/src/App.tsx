// design-studio: local-stack / Console {"screen":"overview"}
// The shell every screen shares: the logo, the search, the stack's state,
// the cloud picker, the scope picker (a project for GCP, an account and a
// region for AWS) and the rail; and the router.

import { ArrowUpRightIcon, BoxesIcon, CheckIcon, ChevronsUpDownIcon, CloudIcon, FileCode2Icon, FlameIcon, LayersIcon, LayoutGridIcon, ListTreeIcon, ScrollTextIcon, SearchIcon, type LucideIcon } from "lucide-react";
import { createContext, useContext, useEffect, useMemo, useState } from "react";
import { api, catalog, useFetch, type ServiceHealth } from "./api";
import type { Catalog } from "./lib/catalog";
import { cloudHome, cloudNames, cloudOf, cloudWhere, type Cloud, type CloudInfo } from "./lib/cloud";
import { regionOptions } from "./lib/regions";
import { awsScope, gcpScope, href, parse, type Route, type Scope } from "./lib/routes";
import { meta, serviceMeta } from "./lib/services";
import type { TFResource } from "./lib/terraform";
import { Command, Link, navigate, useLocation } from "./ui";
import { Overview } from "./views/Overview";
import { ServicePage, ResourceList, NewResource } from "./views/Resources";
import { ResourcePage } from "./views/Resource";
import { Logs } from "./views/Logs";
import { AwsLogs } from "./views/AwsLogs";
import { Terraform } from "./views/Terraform";
import { Documents } from "./views/Firestore";
import { Realtime } from "./views/Realtime";
import { Picker } from "./views/Picker";

export interface Ctx {
  cloud: Cloud;
  scope: Scope;
  /** The GCP project; "" in an AWS scope. */
  project: string;
  catalog: Catalog;
  services: ServiceHealth[];
  terraform: TFResource[];
  reloadTerraform: () => void;
}

const AppContext = createContext<Ctx | null>(null);

export function useApp(): Ctx {
  return useContext(AppContext)!;
}

interface Projects {
  projects: string[];
  default: string;
}

interface Accounts {
  accounts: string[];
  defaultAccount: string;
  defaultRegion: string;
}

/** The scope a console opens in, from what its API says is the default. */
function defaultScope(cloud: Cloud, projects?: Projects, accounts?: Accounts): Scope | undefined {
  if (cloud === "gcp") return projects && gcpScope(projects.default);
  return accounts && awsScope(accounts.defaultAccount, accounts.defaultRegion);
}

export function App() {
  const loc = useLocation();
  const route = parse(loc.pathname, loc.search);
  const cloud = cloudOf(loc.pathname);
  const projects = useFetch(() => (cloud === "gcp" ? api<Projects>("projects") : Promise.resolve(undefined)), [cloud]);
  const accounts = useFetch(() => (cloud === "aws" ? api<Accounts>("accounts") : Promise.resolve(undefined)), [cloud]);
  const cat = useFetch(catalog, []);
  const services = useFetch(() => api<ServiceHealth[]>("services"), []);
  const tf = useFetch(() => api<{ resources: TFResource[] }>("terraform"), []);
  const [palette, setPalette] = useState(false);
  const fallback = defaultScope(cloud, projects.data, accounts.data);

  useEffect(() => {
    const on = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setPalette((p) => !p);
      }
    };
    window.addEventListener("keydown", on);
    return () => window.removeEventListener("keydown", on);
  }, []);

  const scope = "scope" in route ? route.scope : fallback;
  const project = scope?.cloud === "gcp" ? scope.project : "";
  const ctx = useMemo<Ctx | null>(
    () => (cat.data && scope ? { cloud, scope, project, catalog: cat.data, services: services.data ?? [], terraform: tf.data?.resources ?? [], reloadTerraform: tf.reload } : null),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [cloud, scope && JSON.stringify(scope), cat.data, services.data, tf.data, tf.reload],
  );
  const failed = cat.error || projects.error || accounts.error;
  const pid = services.data?.find((s) => s.pid)?.pid;
  const isHome = route.page === "home";
  const area = route.page === "overview" ? "overview" : route.page === "logs" ? "logs" : route.page === "terraform" ? "terraform" : "resources";
  const first = serviceMeta.find((s) => s.group)?.name ?? "";

  return (
    <div className="app">
      <div className="logo">
        <Link to={{ page: "home", cloud }} title="All projects and accounts">
          <span>
            <LayersIcon size={17} />
          </span>
        </Link>
      </div>
      {isHome ? (
        <header className="top">
          <span className="hcrumb">Projects and accounts</span>
        </header>
      ) : (
      <header className="top">
        <button className="search" onClick={() => setPalette(true)} aria-label="Search services and resource types">
          <SearchIcon />
          <span className="grow" style={{ textAlign: "left" }}>
            Search services and resources
          </span>
          <span className="kbd">⌘K</span>
        </button>
        <div className="spacer"></div>
        {services.data &&
          (pid ? (
            <span className="chip ok">
              <span className="dot"></span>running · pid {pid}
            </span>
          ) : (
            <span className="chip bad">
              <span className="dot"></span>not responding
            </span>
          ))}
        <CloudPicker cloud={cloud} />
        {scope?.cloud === "gcp" && projects.data && <ProjectPicker project={scope.project} projects={projects.data.projects} route={route} />}
        {scope?.cloud === "aws" && accounts.data && <AwsScopePicker scope={scope} accounts={accounts.data.accounts} route={route} />}
      </header>
      )}
      {!isHome && (
      <nav className="rail">
        {scope &&
          (
            [
              ["overview", LayoutGridIcon, "Overview", { page: "overview", scope }],
              ["resources", BoxesIcon, "Resources", { page: "service", scope, service: first }],
              ["logs", ScrollTextIcon, "Logs", { page: "logs", scope, filter: "" }],
              ["terraform", FileCode2Icon, "Terraform", { page: "terraform", scope }],
            ] as [string, LucideIcon, string, Route][]
          ).map(([id, RailIcon, label, to]) => (
            <Link key={id} to={to} className={id === area ? "on" : ""} title={label}>
              <RailIcon size={17} />
            </Link>
          ))}
      </nav>
      )}
      {isHome ? (
        <Picker />
      ) : failed ? (
        <main className="main">
          <p className="err">The console couldn't reach {cloudNames[cloud].binary}: {failed}</p>
        </main>
      ) : ctx ? (
        <AppContext.Provider value={ctx}>
          <Page route={route} />
          {palette && <Palette onClose={() => setPalette(false)} />}
        </AppContext.Provider>
      ) : (
        <main className="main">
          <p className="muted">Loading…</p>
        </main>
      )}
    </div>
  );
}

function Page({ route }: { route: Route }) {
  const { cloud } = useApp();
  switch (route.page) {
    case "overview":
      return <Overview />;
    case "logs":
      return cloud === "aws" ? <AwsLogs filter={route.filter} /> : <Logs filter={route.filter} />;
    case "terraform":
      return <Terraform />;
    case "service":
      return <ServicePage service={route.service} />;
    case "list":
      return <ResourceList service={route.service} typeKey={route.type} params={route.params} />;
    case "new":
      return <NewResource service={route.service} typeKey={route.type} params={route.params} />;
    case "resource":
      return <ResourcePage key={href(route)} route={route} />;
    case "documents":
      return <Documents database={route.database} path={route.path} />;
    case "realtime":
      return <Realtime instance={route.instance} path={route.path} keyName={route.key} />;
    case "home":
      return null;
    default:
      return (
        <main className="main">
          <p className="muted">There's no page at this address.</p>
        </main>
      );
  }
}

/** The same kind of page in another scope. A resource doesn't exist in the
 *  other project, account or region, so its list is as close as it gets. */
function inScope(route: Route, scope: Scope): Route {
  switch (route.page) {
    case "logs":
      return { page: "logs", scope, filter: route.filter };
    case "terraform":
      return { page: "terraform", scope };
    case "realtime":
      return { page: "realtime", scope, instance: "", path: "", key: "" };
    case "list":
    case "resource":
    case "new":
    case "service":
      return { page: "service", scope, service: route.service };
    default:
      return { page: "overview", scope };
  }
}

/** A drop-down list: a button with the current value, and its menu. */
function Menu({ label, items, current, onPick }: { label: string; items: string[]; current: string; onPick: (v: string) => void }) {
  const [open, setOpen] = useState(false);
  return (
    <div className="pick">
      <button className="btn mono" onClick={() => setOpen(!open)} aria-haspopup="menu" aria-expanded={open} aria-label={label}>
        {current}
        <ChevronsUpDownIcon />
      </button>
      {open && (
        <div className="menu" role="menu">
          {items.map((p) => (
            <a
              key={p}
              role="menuitem"
              className={p === current ? "on" : ""}
              onClick={() => {
                setOpen(false);
                onPick(p);
              }}
            >
              {p}
            </a>
          ))}
        </div>
      )}
    </div>
  );
}

function ProjectPicker({ project, projects, route }: { project: string; projects: string[]; route: Route }) {
  const list = projects.includes(project) ? projects : [...projects, project].sort();
  return <Menu label="Project" items={list} current={project} onPick={(p) => navigate(inScope(route, gcpScope(p)))} />;
}

/** AWS's account and region, where GCP has its project. */
function AwsScopePicker({ scope, accounts, route }: { scope: Extract<Scope, { cloud: "aws" }>; accounts: string[]; route: Route }) {
  const list = accounts.includes(scope.account) ? accounts : [...accounts, scope.account].sort();
  return (
    <>
      <Menu label="Account" items={list} current={scope.account} onPick={(a) => navigate(inScope(route, awsScope(a, scope.region)))} />
      <Menu label="Region" items={regionOptions(scope.region)} current={scope.region} onPick={(r) => navigate(inScope(route, awsScope(scope.account, r)))} />
    </>
  );
}

// design-studio: local-stack / Console {"screen":"clouds"}
// design-studio: local-stack / Console {"screen":"clouds-on"}
/** The other cloud's console, one click away. When its binary isn't running
 *  the menu says so and shows what starts it. The list is read each time the
 *  menu opens, so a cloud started meanwhile shows up. */
function CloudPicker({ cloud }: { cloud: Cloud }) {
  const [open, setOpen] = useState(false);
  const clouds = useFetch(() => api<CloudInfo[]>("clouds"), [open]);
  return (
    <div className="pick">
      <button className="btn cloudbtn" onClick={() => setOpen(!open)} aria-haspopup="menu" aria-expanded={open} aria-label="Cloud">
        <span className={`ct ${cloud}`}>
          <CloudIcon />
        </span>
        {cloudNames[cloud].title}
        <ChevronsUpDownIcon />
      </button>
      {open && (
        <div className="menu clouds" role="menu">
          <div className="mh">Clouds</div>
          {(clouds.data ?? []).map((c) => (
            <CloudRow key={c.name} c={c} />
          ))}
          {clouds.loading && !clouds.data && <div className="faint">Loading…</div>}
          {clouds.error && <div className="err">{clouds.error}</div>}
          <div className="msep"></div>
          <Link to={{ page: "home", cloud }} className="mfoot">
            <LayoutGridIcon size={14} />
            All projects and accounts
          </Link>
        </div>
      )}
    </div>
  );
}

function CloudRow({ c }: { c: CloudInfo }) {
  const tile = (
    <span className={`ct ${c.name}${c.running ? "" : " dim"}`}>
      <CloudIcon />
    </span>
  );
  if (c.running) {
    return (
      <a role="menuitem" className={"cl" + (c.current ? " on" : "")} href={c.current ? undefined : cloudHome(c)} aria-current={c.current || undefined}>
        {tile}
        <span className="cx">
          <span className="cn">{c.title}</span>
          <span className="cs">{cloudWhere(c)}</span>
        </span>
        <span className="end">
          {c.current ? <CheckIcon size={15} /> : <ArrowUpRightIcon size={15} />}
        </span>
      </a>
    );
  }
  return (
    <div role="menuitem" aria-disabled="true" className="cl">
      {tile}
      <span className="cx">
        <span className="cn">
          {c.title}
          <span className="chip plain">not running</span>
        </span>
        <span className="hint">Start it in a terminal, then pick it here.</span>
        <Command text={c.command} />
      </span>
    </div>
  );
}

/** ⌘K: jump to a service or a resource type by name. */
function Palette({ onClose }: { onClose: () => void }) {
  const { catalog, scope, cloud } = useApp();
  const [q, setQ] = useState("");
  const [sel, setSel] = useState(0);
  const items = useMemo(() => {
    const out: { label: string; hint: string; icon: LucideIcon; to: Route }[] = [];
    for (const s of catalog.services) {
      const m = meta(s.name);
      out.push({ label: m.title, hint: m.api, icon: m.icon, to: { page: "service", scope, service: s.name } });
      for (const t of s.types) {
        if (t.parent) continue;
        out.push({ label: `${m.title}: ${t.name}`, hint: t.key, icon: m.icon, to: { page: "list", scope, service: s.name, type: t.key, params: {} } });
      }
    }
    if (cloud === "gcp") out.push({ label: "Firestore: documents", hint: "documents", icon: FlameIcon, to: { page: "documents", scope, database: "(default)", path: "" } });
    if (cloud === "gcp") out.push({ label: "Realtime Database: data", hint: "database", icon: ListTreeIcon, to: { page: "realtime", scope, instance: "", path: "", key: "" } });
    out.push({ label: "Logs", hint: cloud === "gcp" ? "logging" : "logs", icon: ScrollTextIcon, to: { page: "logs", scope, filter: "" } });
    const words = q.toLowerCase().split(/\s+/).filter(Boolean);
    return out.filter((i) => words.every((w) => (i.label + " " + i.hint).toLowerCase().includes(w))).slice(0, 12);
  }, [catalog, scope, cloud, q]);
  const go = (i: number) => {
    if (!items[i]) return;
    onClose();
    navigate(items[i].to);
  };
  return (
    <div className="palette" onClick={(e) => e.target === e.currentTarget && onClose()}>
      <div className="box2" role="dialog" aria-label="Search">
        <div className="input">
          <input
            autoFocus
            value={q}
            placeholder="Service or resource type"
            onChange={(e) => {
              setQ(e.target.value);
              setSel(0);
            }}
            onKeyDown={(e) => {
              if (e.key === "Escape") onClose();
              if (e.key === "ArrowDown") setSel((s) => Math.min(s + 1, items.length - 1));
              if (e.key === "ArrowUp") setSel((s) => Math.max(s - 1, 0));
              if (e.key === "Enter") go(sel);
            }}
          />
        </div>
        <div className="scroll" style={{ padding: "0 6px 6px" }}>
          {items.map((i, n) => (
            <div key={i.label} className={"si" + (n === sel ? " on" : "")} onClick={() => go(n)} onMouseEnter={() => setSel(n)}>
              <i.icon />
              <span className="ell">{i.label}</span>
              <span className="n">{i.hint}</span>
            </div>
          ))}
          {items.length === 0 && <div className="empty">Nothing matches "{q}".</div>}
        </div>
      </div>
    </div>
  );
}
