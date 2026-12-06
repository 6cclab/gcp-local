// Shared pieces: links that route without a reload, the toast, and the
// dialog.

import { CopyIcon } from "lucide-react";
import { useEffect, useState, type MouseEvent, type ReactNode } from "react";
import { toast } from "@/components/ui/toast";
import { href, type Route } from "./lib/routes";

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

/** Shows a short message in the corner: what an action did, or why it
 *  failed. A failure stays longer and is announced at once. */
export function notify(text: string, bad = false) {
  toast.add({ title: text, type: bad ? "error" : undefined, priority: bad ? "high" : "low", timeout: bad ? 8000 : 3000 });
}

/** A command to run in a terminal, with a button that copies it. */
export function Command({ text }: { text: string }) {
  const copy = () =>
    navigator.clipboard.writeText(text).then(
      () => notify(`Copied ${text}.`),
      (e) => notify(`Couldn't copy: ${(e as Error).message}`, true),
    );
  return (
    <span className="cmd">
      <span className="faint">$</span>
      {text}
      <button className="copy" onClick={copy} title="Copy" aria-label={`Copy ${text}`}>
        <CopyIcon size={13} />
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
