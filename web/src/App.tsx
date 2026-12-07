// design-studio: local-stack / Console {"screen":"overview"}
// The shell every screen shares: the logo, the search, the stack's state,
// the cloud picker, the scope picker (a project for GCP, an account and a
// region for AWS) and the rail; and the router.

import { ArrowUpRightIcon, BoxesIcon, CheckIcon, ChevronsUpDownIcon, CloudIcon, FileCode2Icon, LayersIcon, LayoutGridIcon, ScrollTextIcon, SearchIcon, type LucideIcon } from "lucide-react";
import { createContext, lazy, Suspense, useContext, useEffect, useMemo, useState } from "react";
import { api, catalog, useFetch, type ServiceHealth } from "./api";
import type { Catalog } from "./lib/catalog";
import { cloudHome, cloudNames, cloudOf, cloudWhere, type Cloud, type CloudInfo } from "./lib/cloud";
import { regionOptions } from "./lib/regions";
import { awsScope, gcpScope, href, parse, type Route, type Scope } from "./lib/routes";
import { serviceMeta } from "./lib/services";
import type { TFResource } from "./lib/terraform";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuLabel, DropdownMenuLinkItem, DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import { cn } from "@/lib/utils";
import { Command, Link, navigate, routeClick, useLocation } from "./ui";
import { Overview } from "./views/Overview";
import { ServicePage, ResourceList, NewResource } from "./views/Resources";
import { ResourcePage } from "./views/Resource";
import { Logs } from "./views/Logs";
import { AwsLogs } from "./views/AwsLogs";
import { Terraform } from "./views/Terraform";
import { Documents } from "./views/Firestore";
import { Realtime } from "./views/Realtime";
import { Picker } from "./views/Picker";

const Palette = lazy(() => import("./views/Palette"));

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
          {palette && (
            <Suspense fallback={null}>
              <Palette onClose={() => setPalette(false)} />
            </Suspense>
          )}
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
  return (
    <DropdownMenu modal={false}>
      <DropdownMenuTrigger render={<Button aria-label={label} />}>
        {current}
        <ChevronsUpDownIcon data-icon="inline-end" />
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end">
        <DropdownMenuRadioGroup value={current} onValueChange={(v: string) => v !== current && onPick(v)}>
          {items.map((p) => (
            <DropdownMenuRadioItem key={p} value={p} className="font-mono">
              {p}
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </DropdownMenuContent>
    </DropdownMenu>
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
  const home = href({ page: "home", cloud });
  return (
    <DropdownMenu modal={false} open={open} onOpenChange={setOpen}>
      <DropdownMenuTrigger render={<Button className="cloudbtn pl-1.5" aria-label="Cloud" />}>
        <span className={`ct ${cloud}`}>
          <CloudIcon />
        </span>
        {cloudNames[cloud].title}
        <ChevronsUpDownIcon data-icon="inline-end" />
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-[330px] rounded-xl">
        <DropdownMenuGroup>
          <DropdownMenuLabel>Clouds</DropdownMenuLabel>
          {(clouds.data ?? []).map((c) => (
            <CloudRow key={c.name} c={c} />
          ))}
        </DropdownMenuGroup>
        {clouds.loading && !clouds.data && <p className="m-0 px-2.5 py-1.5 text-sm text-faint">Loading…</p>}
        {clouds.error && <p role="alert" className="m-0 px-2.5 py-1.5 text-sm text-destructive">{clouds.error}</p>}
        <DropdownMenuSeparator />
        <DropdownMenuLinkItem href={home} onClick={routeClick(home)} className="h-[34px] gap-2.5 rounded-lg text-muted-foreground focus:text-foreground">
          <LayoutGridIcon />
          All projects and accounts
        </DropdownMenuLinkItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

const cloudRow = "h-auto items-start gap-3 rounded-lg p-2.5 text-base [&+&]:mt-0.5";

function CloudRow({ c }: { c: CloudInfo }) {
  const tile = (
    <span className={`ct ${c.name}${c.running ? "" : " dim"}`}>
      <CloudIcon />
    </span>
  );
  const name = <span className="flex h-6 items-center gap-2 font-medium text-foreground">{c.title}{!c.running && <Badge>not running</Badge>}</span>;
  if (c.running && c.current) {
    return (
      <DropdownMenuItem aria-current className={cn(cloudRow, "bg-secondary ring-1 ring-border ring-inset")}>
        {tile}
        <span className="flex min-w-0 flex-1 flex-col gap-[3px]">
          {name}
          <span className="font-mono text-xs text-faint">{cloudWhere(c)}</span>
        </span>
        <CheckIcon className="mt-[5px] ml-auto text-ok" />
      </DropdownMenuItem>
    );
  }
  if (c.running) {
    return (
      <DropdownMenuLinkItem href={cloudHome(c)} className={cloudRow}>
        {tile}
        <span className="flex min-w-0 flex-1 flex-col gap-[3px]">
          {name}
          <span className="font-mono text-xs text-faint">{cloudWhere(c)}</span>
        </span>
        <ArrowUpRightIcon className="mt-[5px] ml-auto text-muted-foreground" />
      </DropdownMenuLinkItem>
    );
  }
  // Disabled, but the copy button inside it still takes a click.
  return (
    <DropdownMenuItem disabled className={cn(cloudRow, "data-disabled:pointer-events-auto data-disabled:opacity-100")}>
      {tile}
      <span className="flex min-w-0 flex-1 flex-col gap-[3px]">
        {name}
        <span className="mt-0.5 text-sm text-muted-foreground">Start it in a terminal, then pick it here.</span>
        <Command text={c.command} />
      </span>
    </DropdownMenuItem>
  );
}
