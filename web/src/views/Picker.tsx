// The console's first page: every project and account of both clouds, so
// one click picks the cloud and where to go in it.
// design-studio: local-stack / Console {"screen":"home"}
// design-studio: local-stack / Console {"screen":"home-aws-off"}

import { Building2Icon, ChevronRightIcon, CloudIcon, SearchIcon } from "lucide-react";
import { useEffect, useState } from "react";
import { api, useFetch } from "../api";
import { cardMatches, cloudNames, cloudWhere, scopeCards, type CloudInfo, type ScopeCard } from "../lib/cloud";
import { Command, navigate } from "../ui";

export function Picker() {
  const clouds = useFetch(() => api<CloudInfo[]>("clouds"), []);
  const [q, setQ] = useState("");
  // Back from starting a cloud in a terminal: look again.
  useEffect(() => {
    const on = () => clouds.reload();
    window.addEventListener("focus", on);
    return () => window.removeEventListener("focus", on);
  }, [clouds.reload]);
  return (
    <main className="home">
      <div className="home-in">
        <label className="hsearch">
          <SearchIcon size={15} />
          <input value={q} onChange={(e) => setQ(e.target.value)} placeholder="Search projects and accounts" aria-label="Search projects and accounts" autoFocus />
        </label>
        {(clouds.data ?? []).map((c) => (
          <CloudGroup key={c.name} c={c} q={q} />
        ))}
        {clouds.loading && !clouds.data && <p className="muted">Loading…</p>}
        {clouds.error && <p className="err">{clouds.error}</p>}
      </div>
    </main>
  );
}

function CloudGroup({ c, q }: { c: CloudInfo; q: string }) {
  const kind = c.name === "gcp" ? "projects" : "accounts";
  const all = scopeCards(c);
  const cards = all.filter((x) => cardMatches(x, q));
  return (
    <section className="hg" aria-label={c.title}>
      <div className="hgh">
        <span className={`ct ${c.name}${c.running ? "" : " dim"}`}>
          <CloudIcon />
        </span>
        <span className="hn">{c.title}</span>
        {c.running ? (
          <>
            <span className="chip ok">
              <span className="dot"></span>running
            </span>
            <span className="cs">{cloudWhere(c)}</span>
          </>
        ) : (
          <span className="chip plain">not running</span>
        )}
      </div>
      {!c.running ? (
        <div className="card off">
          <span className="cx">
            <span className="nm">{cloudNames[c.name].binary} isn't running</span>
            <span className="hint">Start it in a terminal, and its {kind} show here when you come back.</span>
            <Command text={c.command} />
          </span>
        </div>
      ) : all.length === 0 ? (
        <p className="faint">
          Its {kind} couldn't be listed. <a href={c.url}>Open its console</a>.
        </p>
      ) : cards.length === 0 ? (
        <p className="faint">No {kind} match "{q.trim()}".</p>
      ) : (
        <div className="cards">
          {cards.map((card) => (
            <Card key={card.name} c={c} card={card} />
          ))}
        </div>
      )}
    </section>
  );
}

function Card({ c, card }: { c: CloudInfo; card: ScopeCard }) {
  const url = new URL(card.href, location.href);
  // This console's own pages open without a reload; the other cloud's
  // console is another server.
  const sameOrigin = url.origin === location.origin;
  return (
    <a
      className={"card" + (card.isDefault ? " def" : "")}
      href={card.href}
      onClick={(e) => {
        if (!sameOrigin || e.metaKey || e.ctrlKey) return;
        e.preventDefault();
        navigate(url.pathname);
      }}
    >
      <span className={`av ${c.name}`}>{c.name === "gcp" ? card.name[0].toUpperCase() : <Building2Icon size={18} />}</span>
      <span className="cx">
        <span className="nm">{card.name}</span>
        <span className="csub">{card.sub}</span>
      </span>
      <span className="go">
        <ChevronRightIcon size={16} />
      </span>
    </a>
  );
}
