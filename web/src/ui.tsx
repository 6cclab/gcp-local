// Shared pieces: links that route without a reload, and the toast.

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

/** A click handler for an in-app link: a plain click routes without a
 *  reload; a modified one (new tab, new window) is left to the browser. */
export function routeClick(url: string) {
  return (e: MouseEvent) => {
    if (e.metaKey || e.ctrlKey || e.shiftKey || e.button !== 0) return;
    e.preventDefault();
    navigate(url);
  };
}

export function Link({ to, className, children, title, style }: { to: Route; className?: string; children: ReactNode; title?: string; style?: React.CSSProperties }) {
  const url = href(to);
  return (
    <a href={url} className={className} onClick={routeClick(url)} title={title} style={style}>
      {children}
    </a>
  );
}

/** Shows a short message in the corner: what an action did, or why it
 *  failed. A failure stays longer and is announced at once. */
export function notify(text: string, bad = false) {
  toast.add({ title: text, type: bad ? "error" : undefined, priority: bad ? "high" : "low", timeout: bad ? 8000 : 3000 });
}

