// design-studio: local-stack / Console {"screen":"overview"}
// The shell every screen shares: the logo, the search, the stack's state,
// the project picker and the rail; and the router.

import { createContext, useContext, useEffect, useMemo, useState } from "react";
import { api, catalog, useFetch, type ServiceHealth } from "./api";
import type { Catalog } from "./lib/catalog";
import { href, parse, type Route } from "./lib/routes";
import { meta } from "./lib/services";
import type { TFResource } from "./lib/terraform";
import { Icon, Link, navigate, useLocation } from "./ui";
import { Overview } from "./views/Overview";
import { ServicePage, ResourceList, NewResource } from "./views/Resources";
import { ResourcePage } from "./views/Resource";
import { Logs } from "./views/Logs";
import { Terraform } from "./views/Terraform";
import { Documents } from "./views/Firestore";

export interface Ctx {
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

export function App() {
  const loc = useLocation();
  const route = parse(loc.pathname, loc.search);
  const projects = useFetch(() => api<Projects>("projects"), []);
  const cat = useFetch(catalog, []);
  const services = useFetch(() => api<ServiceHealth[]>("services"), []);
  const tf = useFetch(() => api<{ resources: TFResource[] }>("terraform"), []);
  const [palette, setPalette] = useState(false);

  useEffect(() => {
    if (route.page === "home" && projects.data) navigate({ page: "overview", project: projects.data.default }, true);
  }, [route.page, projects.data]);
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

  const project = "project" in route ? route.project : projects.data?.default ?? "";
  const ctx = useMemo<Ctx | null>(
    () => (cat.data ? { project, catalog: cat.data, services: services.data ?? [], terraform: tf.data?.resources ?? [], reloadTerraform: tf.reload } : null),
    [project, cat.data, services.data, tf.data, tf.reload],
  );
  const failed = cat.error || projects.error;
  const pid = services.data?.find((s) => s.pid)?.pid;
  const area = route.page === "overview" ? "overview" : route.page === "logs" ? "logs" : route.page === "terraform" ? "terraform" : "resources";

  return (
    <div className="app">
      <div className="logo">
        <span>
          <Icon name="layers" size={17} />
        </span>
      </div>
      <header className="top">
        <button className="search" onClick={() => setPalette(true)} aria-label="Search services and resource types">
          <Icon name="search" />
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
        {projects.data && <ProjectPicker project={project} projects={projects.data.projects} route={route} />}
      </header>
      <nav className="rail">
        {(
          [
            ["overview", "layout-grid", "Overview", { page: "overview", project }],
            ["resources", "boxes", "Resources", { page: "service", project, service: "storage" }],
            ["logs", "scroll-text", "Logs", { page: "logs", project, filter: "" }],
            ["terraform", "file-code-2", "Terraform", { page: "terraform", project }],
          ] as [string, string, string, Route][]
        ).map(([id, icon, label, to]) => (
          <Link key={id} to={to} className={id === area ? "on" : ""} title={label}>
            <Icon name={icon} size={17} />
          </Link>
        ))}
      </nav>
      {failed ? (
        <main className="main">
          <p className="err">The console couldn't reach local-stack: {failed}</p>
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
  switch (route.page) {
    case "overview":
      return <Overview />;
    case "logs":
      return <Logs filter={route.filter} />;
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

function ProjectPicker({ project, projects, route }: { project: string; projects: string[]; route: Route }) {
  const [open, setOpen] = useState(false);
  const list = projects.includes(project) ? projects : [...projects, project].sort();
  const go = (p: string) => {
    setOpen(false);
    // Stay on the same kind of page; a resource doesn't exist in the other project.
    const next: Route =
      route.page === "logs" ? { page: "logs", project: p, filter: route.filter } :
      route.page === "terraform" ? { page: "terraform", project: p } :
      route.page === "list" || route.page === "resource" || route.page === "new" || route.page === "service" ? { page: "service", project: p, service: route.service } :
      { page: "overview", project: p };
    navigate(next);
  };
  return (
    <>
      <button className="btn mono" onClick={() => setOpen(!open)} aria-haspopup="menu" aria-expanded={open}>
        {project}
        <Icon name="chevrons-up-down" />
      </button>
      {open && (
        <div className="menu" role="menu">
          {list.map((p) => (
            <a key={p} role="menuitem" className={p === project ? "on" : ""} onClick={() => go(p)}>
              {p}
            </a>
          ))}
        </div>
      )}
    </>
  );
}

/** ⌘K: jump to a service or a resource type by name. */
function Palette({ onClose }: { onClose: () => void }) {
  const { catalog, project } = useApp();
  const [q, setQ] = useState("");
  const [sel, setSel] = useState(0);
  const items = useMemo(() => {
    const out: { label: string; hint: string; icon: string; to: Route }[] = [];
    for (const s of catalog.services) {
      const m = meta(s.name);
      out.push({ label: m.title, hint: m.api, icon: m.icon, to: { page: "service", project, service: s.name } });
      for (const t of s.types) {
        if (t.parent) continue;
        out.push({ label: `${m.title}: ${t.name}`, hint: t.key, icon: m.icon, to: { page: "list", project, service: s.name, type: t.key, params: {} } });
      }
    }
    out.push({ label: "Firestore: documents", hint: "documents", icon: "flame", to: { page: "documents", project, database: "(default)", path: "" } });
    out.push({ label: "Logs", hint: "logging", icon: "scroll-text", to: { page: "logs", project, filter: "" } });
    const words = q.toLowerCase().split(/\s+/).filter(Boolean);
    return out.filter((i) => words.every((w) => (i.label + " " + i.hint).toLowerCase().includes(w))).slice(0, 12);
  }, [catalog, project, q]);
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
              <Icon name={i.icon} />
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
