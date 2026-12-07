// design-studio: local-stack / Console {"screen":"overview"}
// design-studio: local-stack / Console {"screen":"overview-wide"}
// The shell every screen shares: the logo, the search, the stack's state,
// the cloud picker, the scope picker (a project for GCP, an account and a
// region for AWS; GitHub has none) and the rail; and the router.

import { ArrowUpRightIcon, BoxesIcon, CheckIcon, ChevronsUpDownIcon, FileCode2Icon, LayersIcon, LayoutGridIcon, ListIcon, PanelLeftCloseIcon, PanelLeftOpenIcon, ScrollTextIcon, SearchIcon, type LucideIcon } from "lucide-react";
import { createContext, lazy, Suspense, useContext, useEffect, useMemo, useState } from "react";
import { api, catalog, useFetch, type ServiceHealth } from "./api";
import type { Catalog } from "./lib/catalog";
import { cloudHome, cloudNames, cloudOf, cloudWhere, type Cloud, type CloudInfo } from "./lib/cloud";
import { regionOptions } from "./lib/regions";
import { awsScope, gcpScope, href, parse, type Route, type Scope } from "./lib/routes";
import { serviceMeta } from "./lib/services";
import type { TFResource } from "./lib/terraform";
import { CloudTile } from "@/components/cloud-tile";
import { CopyCommand } from "@/components/copy-command";
import { Page } from "@/components/page";
import { Empty } from "@/components/ui/empty";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { DropdownMenu, DropdownMenuContent, DropdownMenuGroup, DropdownMenuItem, DropdownMenuLabel, DropdownMenuLinkItem, DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import { cn } from "@/lib/utils";
import { Link, navigate, routeClick, useLocation } from "./ui";
import { Overview } from "./views/Overview";
import { ServicePage, ResourceList, NewResource } from "./views/Resources";
import { ResourcePage } from "./views/Resource";
import { Logs } from "./views/Logs";
import { AwsLogs } from "./views/AwsLogs";
import { Terraform } from "./views/Terraform";
import { Documents } from "./views/Firestore";
import { Realtime } from "./views/Realtime";
import { Picker } from "./views/Picker";
import { GitHubPage } from "./views/GitHub";

// The palette is its own chunk (cmdk brings its own dialog code). It's
// fetched once the app has rendered, so the first ⌘K opens at once and the
// first keys typed into it aren't lost.
const loadPalette = () => import("./views/Palette");
const Palette = lazy(loadPalette);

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

/** Whether the rail shows its labels; remembered per browser. Storage can
 *  be blocked (a private window), so it falls back to narrow. */
function useWideRail(): [boolean, (v: boolean) => void] {
  const [wide, setWide] = useState(() => {
    try {
      return localStorage.getItem("console.rail") === "wide";
    } catch {
      return false;
    }
  });
  const set = (v: boolean) => {
    setWide(v);
    try {
      localStorage.setItem("console.rail", v ? "wide" : "narrow");
    } catch {
      // Not remembered; the rail still works for this visit.
    }
  };
  return [wide, set];
}

export function App() {
  const loc = useLocation();
  const route = parse(loc.pathname, loc.search);
  const cloud = cloudOf(loc.pathname);
  const projects = useFetch(() => (cloud === "gcp" ? api<Projects>("projects") : Promise.resolve(undefined)), [cloud]);
  const accounts = useFetch(() => (cloud === "aws" ? api<Accounts>("accounts") : Promise.resolve(undefined)), [cloud]);
  // github-local has no services catalog and no Terraform.
  const github = cloud === "github";
  const cat = useFetch(() => (github ? Promise.resolve(undefined) : catalog()), [github]);
  const services = useFetch(() => api<ServiceHealth[]>("services"), []);
  const tf = useFetch(() => (github ? Promise.resolve(undefined) : api<{ resources: TFResource[] }>("terraform")), [github]);
  const [palette, setPalette] = useState(false);
  const [wide, setWide] = useWideRail();
  const fallback = defaultScope(cloud, projects.data, accounts.data);

  useEffect(() => {
    void loadPalette();
  }, []);

  // The tab says which console it is: its binary's name, and the favicon's
  // dot in the cloud's colour.
  useEffect(() => {
    document.title = cloudNames[cloud].binary;
    document.querySelector<HTMLLinkElement>('link[rel="icon"]')?.setAttribute("href", `${import.meta.env.BASE_URL}favicon-${cloud}.svg`);
  }, [cloud]);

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
  // The projects page has no rail, so it stays narrow there.
  const open = wide && !isHome;
  const area = github ? "runs" : route.page === "overview" ? "overview" : route.page === "logs" ? "logs" : route.page === "terraform" ? "terraform" : "resources";
  const first = serviceMeta.find((s) => s.group)?.name ?? "";
  const rail: [string, LucideIcon, string, Route][] = github
    ? [["runs", ListIcon, "Runs", { page: "runs", repository: "" }]]
    : scope
      ? [
          ["overview", LayoutGridIcon, "Overview", { page: "overview", scope }],
          ["resources", BoxesIcon, "Resources", { page: "service", scope, service: first }],
          ["logs", ScrollTextIcon, "Logs", { page: "logs", scope, filter: "" }],
          ["terraform", FileCode2Icon, "Terraform", { page: "terraform", scope }],
        ]
      : [];

  return (
    <div
      className={cn(
        "relative grid h-screen w-screen grid-rows-[56px_1fr] overflow-hidden bg-background font-sans text-base text-foreground transition-[grid-template-columns] duration-150 ease-out motion-reduce:transition-none",
        open ? "grid-cols-[208px_1fr]" : "grid-cols-[56px_1fr]",
      )}
    >
      <div className={cn("flex items-center overflow-hidden border-r border-b", open ? "gap-2.5 pl-3" : "justify-center")}>
        <Link to={{ page: "home", cloud }} className="flex flex-none" title="All projects, accounts and repositories">
          <span className="flex size-8 items-center justify-center rounded-lg bg-primary text-primary-foreground">
            <LayersIcon size={17} />
          </span>
        </Link>
        {open && <span className="truncate font-medium whitespace-nowrap">{cloudNames[cloud].binary}</span>}
      </div>
      {isHome ? (
        <header className="flex items-center gap-2.5 border-b px-5">
          <span className="text-base/[normal] font-medium text-muted-foreground">Projects, accounts and repositories</span>
        </header>
      ) : (
      <header className="flex items-center gap-2.5 border-b px-5">
        {!github && (
        <button className="flex h-8 w-[360px] items-center gap-2 rounded-lg bg-card pr-1.5 pl-2.5 text-faint ring-1 ring-border ring-inset" onClick={() => setPalette(true)} aria-label="Search services and resource types">
          <SearchIcon className="size-[15px] flex-none" />
          <span className="flex-1 text-left">
            Search services and resources
          </span>
          <span className="rounded-[5px] bg-secondary px-1.5 py-0.5 font-mono text-xs/[normal] text-muted-foreground ring-1 ring-border ring-inset">⌘K</span>
        </button>
        )}
        <div className="flex-1" />
        {services.data &&
          (pid ? (
            <Badge variant="ok" dot>running · pid {pid}</Badge>
          ) : (
            <Badge variant="destructive" dot>not responding</Badge>
          ))}
        <CloudPicker cloud={cloud} />
        {scope?.cloud === "gcp" && projects.data && <ProjectPicker project={scope.project} projects={projects.data.projects} route={route} />}
        {scope?.cloud === "aws" && accounts.data && <AwsScopePicker scope={scope} accounts={accounts.data.accounts} route={route} />}
      </header>
      )}
      {!isHome && (
      <nav className={cn("row-start-2 flex min-w-0 flex-col gap-1.5 overflow-hidden border-r py-3", open ? "items-stretch px-2.5" : "items-center")}>
        {rail.map(([id, RailIcon, label, to]) => (
            <Link
              key={id}
              to={to}
              className={cn(
                "flex items-center rounded-lg hover:text-foreground",
                open ? "h-9 gap-2.5 px-[9.5px] text-muted-foreground" : "size-9 justify-center text-faint",
                id === area && "bg-secondary text-foreground ring-1 ring-border ring-inset",
              )}
              title={open ? undefined : label}
            >
              <RailIcon size={17} className="flex-none" />
              <span className={open ? "truncate whitespace-nowrap" : "sr-only"}>{label}</span>
            </Link>
          ))}
        <button
          className={cn("mt-auto flex items-center rounded-lg text-faint hover:text-foreground", open ? "h-9 gap-2.5 px-[9.5px] text-muted-foreground" : "size-9 justify-center")}
          onClick={() => setWide(!wide)}
          aria-expanded={wide}
          aria-label={wide ? "Collapse sidebar" : "Expand sidebar"}
          title={wide ? undefined : "Expand sidebar"}
        >
          {wide ? <PanelLeftCloseIcon size={17} className="flex-none" /> : <PanelLeftOpenIcon size={17} className="flex-none" />}
          {wide && <span className="truncate whitespace-nowrap">Collapse</span>}
        </button>
      </nav>
      )}
      {isHome ? (
        <Picker />
      ) : github ? (
        <GitHubPage route={route} />
      ) : failed ? (
        <Page>
          <Empty tone="error" className="p-0">
            <span>The console couldn't reach {cloudNames[cloud].binary}: {failed}</span>
          </Empty>
        </Page>
      ) : ctx ? (
        <AppContext.Provider value={ctx}>
          <RoutePage route={route} />
          {palette && (
            <Suspense fallback={null}>
              <Palette onClose={() => setPalette(false)} />
            </Suspense>
          )}
        </AppContext.Provider>
      ) : (
        <Page>
          <Empty className="p-0 text-base">Loading…</Empty>
        </Page>
      )}
    </div>
  );
}

function RoutePage({ route }: { route: Route }) {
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
        <Page>
          <Empty className="p-0 text-base">There's no page at this address.</Empty>
        </Page>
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
      <DropdownMenuTrigger render={<Button className="pl-1.5" aria-label="Cloud" />}>
        <CloudTile cloud={cloud} size="sm" />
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
          All projects, accounts and repositories
        </DropdownMenuLinkItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

const cloudRow = "h-auto items-start gap-3 rounded-lg p-2.5 text-base [&+&]:mt-0.5";

function CloudRow({ c }: { c: CloudInfo }) {
  const tile = <CloudTile cloud={c.name} dim={!c.running} />;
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
        <CopyCommand text={c.command} />
      </span>
    </DropdownMenuItem>
  );
}
