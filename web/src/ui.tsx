// Shared pieces: icons by name, links that route without a reload, the
// toast, and the dialog.

import { createContext, useContext, useEffect, useState, type MouseEvent, type ReactNode } from "react";
import {
  Activity, AlarmClock, Archive, ArrowUpRight, Box, Boxes, Check, ChevronDown, ChevronRight, ChevronsUpDown, Clock, Container, Copy,
  Building2, ChartColumn, Cloud, Database, DatabaseZap, Download, File, FileCode2, Flame, Folder, Globe, HardDrive, KeyRound, Layers, LayoutGrid, ListChecks, ListTree, LockKeyhole,
  Network, Package, Pencil, Play, Plus, RadioTower, RefreshCw, Rows3, ScrollText, Search, Send, Server, Shield, SquareFunction, Table2,
  Trash2, TriangleAlert, Upload, Workflow, X, Zap, type LucideIcon,
} from "lucide-react";
import { href, type Route } from "./lib/routes";

const icons: Record<string, LucideIcon> = {
  activity: Activity, "alarm-clock": AlarmClock, archive: Archive, "arrow-up-right": ArrowUpRight, box: Box, boxes: Boxes, check: Check,
  "chevron-down": ChevronDown, "chevron-right": ChevronRight, "chevrons-up-down": ChevronsUpDown, clock: Clock, container: Container, copy: Copy,
  "building-2": Building2, "chart-column": ChartColumn, cloud: Cloud, database: Database, "database-zap": DatabaseZap, download: Download, file: File, "file-code-2": FileCode2, flame: Flame, folder: Folder,
  globe: Globe, "hard-drive": HardDrive, "key-round": KeyRound, layers: Layers, "layout-grid": LayoutGrid, "list-checks": ListChecks, "list-tree": ListTree,
  "lock-keyhole": LockKeyhole, network: Network, package: Package, pencil: Pencil, play: Play, plus: Plus, "radio-tower": RadioTower,
  "refresh-cw": RefreshCw, "rows-3": Rows3, "scroll-text": ScrollText, search: Search, send: Send, server: Server, shield: Shield,
  "square-function": SquareFunction, "table-2": Table2, "trash-2": Trash2, "triangle-alert": TriangleAlert, upload: Upload, workflow: Workflow, x: X, zap: Zap,
};

export function Icon({ name, size, style }: { name: string; size?: number; style?: React.CSSProperties }) {
  const I = icons[name] ?? Box;
  return <I size={size} strokeWidth={1.75} style={style} aria-hidden="true" />;
}

/** Moves to a route without reloading the page. */
export function navigate(r: Route | string, replace = false) {
  const url = typeof r === "string" ? r : href(r);
  if (replace) history.replaceState(null, "", url);
  else history.pushState(null, "", url);
  window.dispatchEvent(new PopStateEvent("popstate"));
}

export function useLocation(): { pathname: string; search: string } {
  const [loc, setLoc] = useState({ pathname: location.pathname, search: location.search });
  useEffect(() => {
    const on = () => setLoc({ pathname: location.pathname, search: location.search });
    window.addEventListener("popstate", on);
    return () => window.removeEventListener("popstate", on);
  }, []);
  return loc;
}

export function Link({ to, className, children, title, style }: { to: Route; className?: string; children: ReactNode; title?: string; style?: React.CSSProperties }) {
  const url = href(to);
  const click = (e: MouseEvent) => {
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.button !== 0) return;
    e.preventDefault();
    navigate(url);
  };
  return (
    <a href={url} className={className} onClick={click} title={title} style={style}>
      {children}
    </a>
  );
}

type Toast = { text: string; bad?: boolean } | null;
const ToastContext = createContext<(text: string, bad?: boolean) => void>(() => {});

export function ToastProvider({ children }: { children: ReactNode }) {
  const [toast, setToast] = useState<Toast>(null);
  useEffect(() => {
    if (!toast) return;
    const t = setTimeout(() => setToast(null), toast.bad ? 8000 : 3000);
    return () => clearTimeout(t);
  }, [toast]);
  return (
    <ToastContext.Provider value={(text, bad) => setToast({ text, bad })}>
      {children}
      {toast && (
        <div className={"toast" + (toast.bad ? " bad" : "")} role="status">
          {toast.text}
        </div>
      )}
    </ToastContext.Provider>
  );
}

/** Shows a short message in the corner: what an action did, or why it
 *  failed. */
export function useToast() {
  return useContext(ToastContext);
}

/** A command to run in a terminal, with a button that copies it. */
export function Command({ text }: { text: string }) {
  const toast = useToast();
  const copy = () =>
    navigator.clipboard.writeText(text).then(
      () => toast(`Copied ${text}.`),
      (e) => toast(`Couldn't copy: ${(e as Error).message}`, true),
    );
  return (
    <span className="cmd">
      <span className="faint">$</span>
      {text}
      <button className="copy" onClick={copy} title="Copy" aria-label={`Copy ${text}`}>
        <Icon name="copy" size={13} />
      </button>
    </span>
  );
}

export function Dialog({ title, children, onClose }: { title: string; children: ReactNode; onClose: () => void }) {
  useEffect(() => {
    const on = (e: KeyboardEvent) => e.key === "Escape" && onClose();
    window.addEventListener("keydown", on);
    return () => window.removeEventListener("keydown", on);
  }, [onClose]);
  return (
    <div className="scrim" onClick={(e) => e.target === e.currentTarget && onClose()}>
      <div className="dialog" role="dialog" aria-label={title}>
        <h3>{title}</h3>
        {children}
      </div>
    </div>
  );
}

export function Seg<T extends string>({ options, value, onChange, full }: { options: [T, string][]; value: T; onChange: (v: T) => void; full?: boolean }) {
  return (
    <div className={"seg" + (full ? " full" : "")} role="tablist">
      {options.map(([v, label]) => (
        <a key={v} className={v === value ? "on" : ""} role="tab" aria-selected={v === value} onClick={() => onChange(v)}>
          {label}
        </a>
      ))}
    </div>
  );
}

export function Loading({ error, loading }: { error?: string; loading: boolean }) {
  if (error) return <div className="empty err">{error}</div>;
  if (loading) return <div className="empty">Loading…</div>;
  return null;
}
