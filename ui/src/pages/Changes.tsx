import { useQuery } from "@tanstack/react-query";
import {
  ArrowRight, ArrowUpRight, ChevronLeft, ChevronRight, CircleCheck, FileText,
  GitCompareArrows, RefreshCw, TriangleAlert,
} from "lucide-react";
import { useLayoutEffect, useRef, type ReactNode, type RefObject } from "react";
import { Link, useLocation, useOutletContext, useSearchParams } from "react-router";
import { ListFilter, facetOptions } from "@/components/ListFilter";
import { Badge, badgeVariants } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { listChanges, listDecisionFacets, type Change, type ChangeSource } from "@/lib/api";
import { displaySides } from "@/lib/reviews";
import { cn } from "@/lib/utils";

const sections = [
  { id: "review", title: "Needs review", jump: "Review", icon: TriangleAlert, color: "text-amber-700 dark:text-amber-400",
    description: "Still open from this day." },
  { id: "revisions", title: "Decision changes", jump: "Revisions", icon: GitCompareArrows, color: "text-primary",
    description: "Replacements and retractions. A retracted decision no longer applies." },
  { id: "closed", title: "Closed conflicts", jump: "Closed", icon: CircleCheck, color: "text-emerald-700 dark:text-emerald-400",
    description: "Includes automatic closures. A winner is shown only when recorded." },
  { id: "recorded", title: "Recorded decisions", jump: "Recorded", icon: FileText, color: "text-muted-foreground",
    description: "Includes backdated decisions and replacements recorded on this day." },
] as const;

const kinds = {
  conflict: { section: "review", label: "Open conflict" },
  suggested: { section: "review", label: "Suggested replacement" },
  supersedes: { section: "revisions", label: "Replaced" },
  reconciles: { section: "revisions", label: "Reconciled" },
  retracted: { section: "revisions", label: "Retracted" },
  resolved: { section: "closed", label: "Resolved" },
  false_positive: { section: "closed", label: "Dismissed as false positive" },
  recorded: { section: "recorded", label: "Recorded" },
};

function localDate(date: Date) {
  return [date.getFullYear().toString().padStart(4, "0"), String(date.getMonth() + 1).padStart(2, "0"),
    String(date.getDate()).padStart(2, "0")].join("-");
}

// Local calendar boundaries matter here. A day can have 23 or 25 hours.
export function dayWindow(value: string | null, now = new Date()) {
  const today = localDate(now);
  const valid = value && /^\d{4}-\d{2}-\d{2}$/.test(value) && value <= today &&
    localDate(new Date(`${value}T00:00:00`)) === value;
  const day = valid ? value : today;
  const start = new Date(`${day}T00:00:00`);
  const adjacent = (offset: number) => {
    const date = new Date(start);
    date.setDate(start.getDate() + offset);
    date.setHours(0, 0, 0, 0);
    return date;
  };
  const end = adjacent(1);
  return {
    today, day, previous: localDate(adjacent(-1)), next: localDate(end),
    from: start.toISOString(), to: end.toISOString(),
  };
}

function time(value: string | number) {
  return new Date(value).toLocaleTimeString(undefined, { hour: "numeric", minute: "2-digit" });
}

function changeId(change: Change) {
  // A conflict can move to Closed while its details are open.
  if (change.conflict_id && ["conflict", "resolved", "false_positive"].includes(change.kind)) {
    return `change-conflict-${change.conflict_id}`;
  }
  return ["change", change.kind, change.decision.id, change.peer?.id].filter(Boolean).join("-");
}

// Compare only the differing words between a shared prefix and suffix.
// An excerpt keeps a small edit visible when the outcomes share a long
// opening. Never infer the importance or meaning of an edit from its size.
function replacementExcerpts(before: string, proposed: string) {
  const a = before.trim().split(/\s+/);
  const b = proposed.trim().split(/\s+/);
  const length = Math.min(a.length, b.length);
  let start = 0;
  while (start < length && a[start] === b[start]) start++;
  let end = 0;
  while (start + end < length && a.at(-1 - end) === b.at(-1 - end)) end++;

  const changed = Math.max(a.length, b.length) - start - end;
  if (start + end < 2 || changed === 0 || changed > 12) return null;
  function excerpt(words: string[]) {
    const from = Math.max(0, start - 7);
    const until = Math.min(words.length, words.length - end + 7);
    const middle = words.slice(start, words.length - end).join(" ");
    return (
      <>
        {from > 0 && "… "}{words.slice(from, start).join(" ")}
        {middle && <> <mark className="rounded bg-primary/15 font-semibold text-foreground">{middle}</mark> </>}
        {!middle && " "}
        {words.slice(words.length - end, until).join(" ")}{until < words.length && " …"}
      </>
    );
  }
  return { before: excerpt(a), proposed: excerpt(b) };
}

function Source({ source, label, winner, changeLink, search, excerpt }: {
  excerpt?: ReactNode;
  source: ChangeSource; label?: string; winner: boolean; changeLink: string; search: string;
}) {
  return (
    <Link id={changeLink} to={`/decisions/${source.run_id}#decision-${source.id}`}
      state={{ changes: search, changeLink, decision: source.id }}
      className="group relative block min-w-0 space-y-1.5 rounded-md bg-muted/50 p-3 hover:bg-muted">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1 pr-5 text-xs text-muted-foreground">
        {label && <span className="font-semibold text-foreground">{label}</span>}
        {winner && <Badge variant="success">Winner</Badge>}
        {!source.active && <Badge variant="outline">Retired</Badge>}
        <span className="font-mono">{source.agent_id}</span>
        <span>{source.decision_type}</span>
        <span className="min-w-0">{source.project || "No project"}</span>
        <span className="sr-only">Open decision</span>
        <ArrowUpRight aria-hidden className="absolute right-2.5 top-3 size-4 text-primary" />
      </div>
      <p className={cn("text-sm leading-relaxed group-hover:underline", !excerpt && "line-clamp-3")}>
        {excerpt ?? source.outcome}
      </p>
    </Link>
  );
}

function ChangeRow({ change, search }: { change: Change; search: string }) {
  const { kind, decision, peer, conflict_id } = change;
  const id = changeId(change);
  const suggestion = kind === "suggested";
  const directed = suggestion || kind === "supersedes" || kind === "reconciles";
  const excerpts = directed && peer ? replacementExcerpts(peer.outcome, decision.outcome) : null;
  // Keep replacements in the proposed direction, even for backdated decisions.
  const peerFirst = peer && (directed ||
    displaySides({ agent_a: decision.agent_id, agent_b: peer.agent_id })[0] === "b");
  const original = suggestion ? "Earlier decision" : "Original";
  const replacement = suggestion ? "Possible replacement" : "Replacement";
  const target = suggestion && peer
    ? `/conflicts?tab=supersedes#suggestion-${decision.id}-${peer.id}`
    : conflict_id ? `/conflicts/${conflict_id}` : undefined;
  const source = (item: ChangeSource, label?: string) => (
    <Source source={item} excerpt={item === decision ? excerpts?.proposed : excerpts?.before}
      label={label} search={search} changeLink={`${id}-${item.id}`}
      winner={kind === "resolved" && item.id === change.winning_decision_id} />
  );

  return (
    <li className="space-y-1.5 px-3 py-3 sm:px-5">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <span className="text-sm font-medium">{kinds[kind].label}</span>
        <time dateTime={change.at} className="text-xs tabular-nums text-muted-foreground">
          {time(change.at)}
        </time>
        {target && (
          <Link id={id} to={target} state={{ changes: search, changeLink: id }}
            aria-describedby={`${id}-sources`}
            className="ml-auto inline-flex min-h-9 items-center gap-1 text-sm font-medium text-primary hover:underline">
            {suggestion || kind === "conflict"
              ? <>Review{" "}<span className="sr-only sm:not-sr-only">{suggestion ? "suggestion" : "conflict"}</span></>
              : "View details"}
            <ArrowRight aria-hidden className="size-4" />
          </Link>
        )}
      </div>
      <div id={`${id}-sources`} className={cn("grid gap-2", peer && "sm:grid-cols-2")}>
        {peerFirst && source(peer, directed ? original : undefined)}
        {source(decision, directed ? replacement : undefined)}
        {!peerFirst && peer && source(peer)}
      </div>
    </li>
  );
}

export default function Changes() {
  const [params, setParams] = useSearchParams();
  const project = params.get("project") ?? "";
  const { day, today, previous, next, from, to } = dayWindow(params.get("date"));
  function selection(date: string, scope: string) {
    const result = new URLSearchParams({ date });
    if (scope) result.set("project", scope);
    return result;
  }
  const search = `?${selection(day, project)}`;
  const facets = useQuery({ queryKey: ["decision-facets"], queryFn: listDecisionFacets });
  const query = useQuery({
    queryKey: ["changes", from, to, project],
    queryFn: ({ signal }) => listChanges(from, to, project, signal),
    // Review status can change even on a past day. Restore a fresh snapshot
    // when returning from a resolution, and keep it still while reading.
    gcTime: 0,
    staleTime: 0,
    refetchOnWindowFocus: false,
  });
  const { state } = useLocation();
  const bookmark = useOutletContext<{ changePosition: RefObject<{ search: string; id: string } | null> } | null>()?.changePosition;
  const restored = useRef(false);
  const heading = useRef<HTMLHeadingElement>(null);
  useLayoutEffect(() => {
    if (restored.current || query.isPending || query.isFetching) return;
    restored.current = true;
    const id = bookmark?.current?.search === search ? bookmark.current.id : state?.changeLink;
    if (bookmark) bookmark.current = null;
    if (document.activeElement !== document.body) return;
    const link = typeof id === "string" && id.startsWith("change-") ? document.getElementById(id) : null;
    (link ?? heading.current)?.focus();
  }, [bookmark, search, state, query.isPending, query.isFetching]);

  const rows = query.data?.changes ?? [];
  const groups = sections.map(section => ({
    ...section, items: rows.filter(item => kinds[item.kind].section === section.id),
  })).filter(group => group.items.length);
  const dateLabel = new Date(from).toLocaleDateString(undefined, { dateStyle: "full" });
  const refreshed = new Date(query.dataUpdatedAt).toLocaleString(undefined, {
    month: "short", day: "numeric", hour: "numeric", minute: "2-digit", timeZoneName: "short",
  });

  return (
    <div className="space-y-3 [overflow-wrap:anywhere] sm:space-y-5">
      <div className="page-header">
        <div className="flex items-center justify-between gap-2">
          <h1 ref={heading} tabIndex={-1} className="text-2xl font-semibold outline-none">Changes</h1>
          <Button variant="outline" aria-disabled={query.isFetching} onClick={() => { if (!query.isFetching) void query.refetch(); }}>
            <RefreshCw aria-hidden className={cn("size-4", query.isFetching && "animate-spin")} /> Refresh
          </Button>
        </div>
        <p className="text-sm text-muted-foreground">{dateLabel}</p>
      </div>

      <div className="flex flex-wrap items-end gap-2 sm:gap-4">
        <div className="min-w-0 space-y-1">
          <label htmlFor="changes-date" className="block text-xs font-medium text-muted-foreground">Local date</label>
          <div className="flex items-center gap-1">
            <Button variant="outline" size="icon" aria-label="Previous day" onClick={() => setParams(selection(previous, project))}>
              <ChevronLeft className="size-4" />
            </Button>
            <input id="changes-date" type="date" max={today} value={day}
              className="h-9 min-w-0 rounded-md border bg-background px-2 text-sm dark:[color-scheme:dark]"
              onChange={e => { if (e.target.validity.valid && e.target.value) setParams(selection(e.target.value, project)); }} />
            <Button variant="outline" size="icon" aria-label="Next day" disabled={day >= today}
              onClick={() => setParams(selection(next, project))}>
              <ChevronRight className="size-4" />
            </Button>
            <Button variant="outline" className="ml-1 px-2.5" disabled={day === today}
              onClick={() => setParams(selection(today, project))}>Today</Button>
          </div>
        </div>
        <div className="min-w-0 flex-1 basis-44 sm:max-w-xs">
          <ListFilter label="Project" value={project} options={facetOptions("All projects", facets.data?.projects)}
            onChange={scope => setParams(selection(day, scope))} />
        </div>
      </div>
      {facets.isError && (
        <p role="alert" className="text-sm">Project list unavailable.{" "}
          <button className="text-primary underline" onClick={() => void facets.refetch()}>Retry projects</button>
        </p>
      )}
      <div role="status" className="text-sm text-muted-foreground">
        {query.isFetching ? "Loading changes…" : query.isError ? null : (
          <>Current snapshot · {refreshed}</>
        )}
      </div>
      {query.isError ? (
        <div role="alert" className="space-y-2 py-8 text-center text-sm">
          <p>Could not load changes for this day.</p>
          <Button variant="outline" onClick={() => void query.refetch()}>Retry</Button>
        </div>
      ) : query.isPending ? (
        <Skeleton className="h-40 w-full" />
      ) : rows.length === 0 ? (
        <Card className="space-y-2 p-8 text-center text-sm">
          <p>No changes to show for this day{project && ` in ${project}`}.</p>
          <Link to={{ pathname: "/conflicts", search: project ? `?${new URLSearchParams({ project })}` : "" }}
            className="inline-block py-2 text-primary hover:underline">Check the open conflict queue</Link>
        </Card>
      ) : (
        <div className="space-y-4 sm:space-y-6" onClickCapture={event => {
          if (!bookmark || event.button || event.metaKey || event.ctrlKey || event.altKey || event.shiftKey) return;
          const link = (event.target as Element).closest<HTMLAnchorElement>("a[id]");
          if (link) bookmark.current = { search, id: link.id };
        }}>
          {query.data?.truncated && (
            <p role="note" className="rounded-md border border-amber-500/40 bg-amber-500/10 p-3 text-sm">
              Showing {rows.length} changes, prioritizing items that need review. Counts cover these entries only.
              {!project && " Choose a project to narrow the list."}
            </p>
          )}
          {groups.length > 1 && (
            <nav aria-label="Jump to changes" className="grid grid-cols-2 gap-x-4 border-b pb-2 sm:flex sm:flex-wrap">
              {groups.map(({ id, jump, items }) => (
                <a key={id} href={`#changes-${id}`}
                  className="inline-flex min-h-8 items-center gap-1.5 text-sm font-medium text-primary hover:underline">
                  {jump}{" "}<span className="rounded bg-primary/10 px-1.5 text-xs tabular-nums">{items.length}</span>
                </a>
              ))}
            </nav>
          )}
          {groups.map(({ id, title, icon: Icon, color, description, items }) => (
            <section key={id} aria-labelledby={`changes-${id}`} className="space-y-2">
              <h2 id={`changes-${id}`} tabIndex={-1} className="flex scroll-mt-4 items-center gap-2 text-lg font-semibold">
                <Icon className={cn("size-5", color)} aria-hidden />{title}{" "}
                <span className={badgeVariants({ variant: "secondary" })}>{items.length}</span>
              </h2>
              <p className="text-sm text-muted-foreground">{description}</p>
              <Card>
                <ul className="divide-y">
                  {items.map(change => <ChangeRow key={changeId(change)} change={change} search={search} />)}
                </ul>
              </Card>
            </section>
          ))}
        </div>
      )}
    </div>
  );
}
