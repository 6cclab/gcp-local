// The console's first page: every cloud's projects, accounts and
// repositories, so one click picks the cloud and where to go in it.
// design-studio: local-stack / Console {"screen":"home"}
// design-studio: local-stack / Console {"screen":"home-aws-off"}

import { Building2Icon, ChevronRightIcon, FolderGit2Icon, SearchIcon } from "lucide-react";
import { useEffect, useState } from "react";
import { api, useFetch } from "../api";
import { cardMatches, cloudHome, cloudNames, cloudWhere, opensInPlace, scopeCards, type CloudInfo, type ScopeCard } from "../lib/cloud";
import { CloudTile } from "@/components/cloud-tile";
import { CopyCommand } from "@/components/copy-command";
import { Page } from "@/components/page";
import { Badge } from "@/components/ui/badge";
import { Card } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Input } from "@/components/ui/input";
import { cn } from "@/lib/utils";
import { navigate } from "../ui";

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
    <Page className="col-span-full col-start-1 flex-row justify-center gap-0 px-6 py-12">
      <div className="flex w-full max-w-[980px] flex-col gap-[30px]">
        <label className="flex h-10 w-[440px] max-w-full shrink-0 items-center gap-2.5 self-center rounded-[10px] bg-card px-3 text-faint ring-1 ring-border ring-inset focus-within:ring-primary focus-within:shadow-[0_0_0_3px_color-mix(in_oklab,var(--primary)_25%,transparent)]">
          <SearchIcon className="size-[15px] shrink-0" />
          <Input className="h-auto flex-1 rounded-none border-0 bg-transparent p-0 [line-height:normal] focus-visible:ring-0" value={q} onChange={(e) => setQ(e.target.value)} placeholder="Search projects, accounts and repositories" aria-label="Search projects, accounts and repositories" autoFocus />
        </label>
        {(clouds.data ?? []).map((c) => (
          <CloudGroup key={c.name} c={c} q={q} />
        ))}
        {clouds.loading && !clouds.data && <Empty className="p-0 text-base">Loading…</Empty>}
        {clouds.error && <Empty tone="error" className="p-0">{clouds.error}</Empty>}
      </div>
    </Page>
  );
}

function CloudGroup({ c, q }: { c: CloudInfo; q: string }) {
  const kind = c.name === "gcp" ? "projects" : c.name === "aws" ? "accounts" : "repositories";
  const all = scopeCards(c);
  const cards = all.filter((x) => cardMatches(x, q));
  return (
    <section className="flex flex-col gap-3" aria-label={c.title}>
      <div className="flex items-center gap-2.5 px-1">
        <CloudTile cloud={c.name} dim={!c.running} />
        <span className="text-md/[normal] font-semibold">{c.title}</span>
        {c.running ? (
          <>
            <Badge variant="ok" dot>running</Badge>
            <span className="font-mono text-xs/[normal] text-faint">{cloudWhere(c)}</span>
          </>
        ) : (
          <Badge>not running</Badge>
        )}
      </div>
      {!c.running ? (
        <Card className="max-w-[485px] rounded-2xl border border-dashed bg-transparent px-5 py-[18px] ring-0">
          <span className="flex min-w-0 flex-1 flex-col gap-[3px]">
            <span className="flex items-center gap-2 text-md/[normal] font-semibold text-foreground">{cloudNames[c.name].binary} isn't running</span>
            <span className="text-base/[normal] text-muted-foreground">Start it in a terminal, and its {kind} show here when you come back.</span>
            <CopyCommand text={c.command} className="max-w-[320px]" />
          </span>
        </Card>
      ) : all.length === 0 && c.name === "github" ? (
        <p className="text-faint">
          No runs yet. <a href={cloudHome(c)}>Open its console</a> to run a workflow.
        </p>
      ) : all.length === 0 ? (
        <p className="text-faint">
          Its {kind} couldn't be listed. <a href={c.url}>Open its console</a>.
        </p>
      ) : cards.length === 0 ? (
        <p className="text-faint">No {kind} match "{q.trim()}".</p>
      ) : (
        <div className="grid grid-cols-2 gap-2.5">
          {cards.map((card) => (
            <ScopeLink key={card.name} c={c} card={card} />
          ))}
        </div>
      )}
    </section>
  );
}

function ScopeLink({ c, card }: { c: CloudInfo; card: ScopeCard }) {
  const url = new URL(card.href, location.href);
  // This cloud's own pages open without a reload; another cloud's console
  // needs a fresh page, even on the same address.
  const inPlace = opensInPlace(url, location);
  return (
    <a
      className={cn(
        "flex h-20 items-center gap-3.5 rounded-2xl bg-card px-5 text-foreground ring-1 ring-border ring-inset hover:bg-accent",
        card.isDefault && "ring-[#33333b]",
      )}
      href={card.href}
      onClick={(e) => {
        if (!inPlace || e.metaKey || e.ctrlKey) return;
        e.preventDefault();
        navigate(url.pathname + url.search);
      }}
    >
      <span className={cn(
        "flex size-[42px] flex-none items-center justify-center rounded-full text-[15px] [line-height:normal] font-semibold ring-[1.5px] ring-inset",
        c.name === "gcp"
          ? "bg-[color-mix(in_oklab,var(--gcp)_14%,var(--secondary))] text-[#93b7ff] ring-gcp/45"
          : c.name === "aws"
            ? "bg-[color-mix(in_oklab,var(--aws)_12%,var(--secondary))] text-[#f4b860] ring-aws/42"
            : "bg-[color-mix(in_oklab,var(--github)_12%,var(--secondary))] text-[#d6d6de] ring-github/40",
      )}>{c.name === "gcp" ? card.name[0].toUpperCase() : c.name === "aws" ? <Building2Icon size={18} /> : <FolderGit2Icon size={18} />}</span>
      <span className="flex min-w-0 flex-1 flex-col gap-[3px]">
        <span className="flex items-center gap-2 text-md/[normal] font-semibold text-foreground">{card.name}</span>
        <span className="font-mono text-sm/[normal] text-faint">{card.sub}</span>
      </span>
      <span className="ml-auto flex text-faint">
        <ChevronRightIcon size={16} />
      </span>
    </a>
  );
}
