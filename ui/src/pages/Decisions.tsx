import { useQuery } from "@tanstack/react-query";
import { useLocation, useSearchParams, Link } from "react-router";
import { queryDecisions, listAgents, listDecisionFacets } from "@/lib/api";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { Badge, decisionTypeBadgeVariant } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { ListFilter, facetOptions } from "@/components/ListFilter";
import { Skeleton } from "@/components/ui/skeleton";
import { formatDate, truncate } from "@/lib/utils";
import {
  AlertTriangle,
  ArrowUpDown,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  FileText,
  RefreshCw,
} from "lucide-react";

const columns = [
  ["valid_from", "Timestamp", ""],
  ["agent_id", "Agent", ""],
  ["decision_type", "Type", ""],
  ["outcome", "Outcome", ""],
  ["confidence", "Confidence", "text-right"],
  ["completeness_score", "Completeness", "text-right"],
  ["project", "Project", ""],
] as const;
type SortField = typeof columns[number][0];
type SortDir = "asc" | "desc";

function SortIcon({ field, active, dir }: { field: string; active: string; dir: SortDir }) {
  if (field !== active) return <ArrowUpDown className="ml-1 h-3 w-3 opacity-40" />;
  return dir === "asc"
    ? <ChevronUp className="ml-1 h-3 w-3" />
    : <ChevronDown className="ml-1 h-3 w-3" />;
}

function typeRowClass(decisionType: string): string {
  const map: Record<string, string> = {
    architecture: "type-border-architecture",
    security: "type-border-security",
    code_review: "type-border-code_review",
    trade_off: "type-border-trade_off",
    planning: "type-border-planning",
    investigation: "type-border-investigation",
    assessment: "type-border-assessment",
  };
  return map[decisionType] ?? "";
}

const PAGE_SIZE = 25;

export default function Decisions() {
  const [searchParams, setSearchParams] = useSearchParams();

  const { search } = useLocation();
  const pageParam = Number(searchParams.get("page"));
  const page = Number.isSafeInteger(pageParam * PAGE_SIZE) && Number.isInteger(pageParam) && pageParam > 0 ? pageParam : 1;
  const agentFilter = searchParams.get("agent") ?? "";
  const typeFilter = searchParams.get("type") ?? "";
  const projectFilter = searchParams.get("project") ?? "";
  const sortField = columns.find(([key]) => key === searchParams.get("sort"))?.[0] ?? "valid_from";
  const defaultDir: SortDir = sortField === "valid_from" ? "desc" : "asc";
  const dir = searchParams.get("dir");
  const sortDir = dir === "asc" || dir === "desc" ? dir : defaultDir;

  const { data, isPending, isError, error, refetch } = useQuery({
    queryKey: ["decisions", page, agentFilter, typeFilter, projectFilter, sortField, sortDir],
    queryFn: () =>
      queryDecisions({
        filters: {
          ...(agentFilter ? { agent_id: [agentFilter] } : {}),
          ...(typeFilter ? { decision_type: typeFilter } : {}),
          ...(projectFilter ? { project: projectFilter } : {}),
        },
        order_by: sortField,
        order_dir: sortDir,
        limit: PAGE_SIZE,
        offset: (page - 1) * PAGE_SIZE,
      }),
  });

  const { data: agents } = useQuery({
    queryKey: ["agents"],
    queryFn: listAgents,
    staleTime: 60_000,
  });

  const { data: facets } = useQuery({
    queryKey: ["decision-facets"],
    queryFn: listDecisionFacets,
    staleTime: 60_000,
  });

  function updateFilter(key: string, value: string) {
    const params = new URLSearchParams(searchParams);
    params.delete("page");
    if (value) params.set(key, value);
    else params.delete(key);
    setSearchParams(params);
  }

  function goToPage(next: number) {
    updateFilter("page", next > 1 ? String(next) : "");
    document.getElementById("decision-list")?.focus();
  }

  function toggleSort(field: SortField) {
    const params = new URLSearchParams(searchParams);
    params.delete("page");
    if (field === "valid_from") params.delete("sort");
    else params.set("sort", field);
    // Omission means the default for that field. Record both directions
    // explicitly when toggling so ascending-by-default columns can descend.
    if (field === sortField) params.set("dir", sortDir === "asc" ? "desc" : "asc");
    else params.delete("dir");
    setSearchParams(params);
  }

  const hasFilters = agentFilter || typeFilter || projectFilter;
  const hasNext = data?.has_more ?? (data?.total != null && page * PAGE_SIZE < data.total);

  return (
    <div className="space-y-5 animate-page">
      <div className="page-header">
        <h1 id="decision-list" tabIndex={-1} className="text-2xl font-semibold outline-none">Decisions</h1>
        <p className="mt-1 text-sm text-muted-foreground">Full audit trail of every traced AI decision</p>
      </div>

      <div className="grid grid-cols-2 items-end gap-3 lg:grid-cols-4">
        <ListFilter label="Agent" value={agentFilter} options={facetOptions("All agents", agents?.map(a => a.agent_id))}
          onChange={v => updateFilter("agent", v)} />
        <ListFilter label="Type" value={typeFilter} options={facetOptions("All types", facets?.types)}
          onChange={v => updateFilter("type", v)} />
        <ListFilter label="Project" value={projectFilter} options={facetOptions("All projects", facets?.projects)}
          onChange={v => updateFilter("project", v)} />
        <div className="flex items-end gap-1 lg:hidden">
          <ListFilter label="Sort by" value={sortField}
            options={columns.map(([key, label]) => [key, label])}
            onChange={v => toggleSort(v as SortField)} />
          <Button variant="outline" size="icon" className="shrink-0"
            aria-label={sortDir === "asc" ? "Sort descending" : "Sort ascending"} onClick={() => toggleSort(sortField)}>
            {sortDir === "asc" ? <ChevronUp className="size-4" /> : <ChevronDown className="size-4" />}
          </Button>
        </div>
        {hasFilters && (
          <Button type="button" variant="ghost" size="sm" className="justify-self-start"
            onClick={() => setSearchParams({ sort: sortField, dir: sortDir })}>Clear filters</Button>
        )}
      </div>

      {/* Table */}
      {isPending ? (
        <div className="space-y-2">
          {Array.from({ length: 10 }).map((_, i) => (
            <Skeleton key={i} className="h-10 w-full" />
          ))}
        </div>
      ) : isError ? (
        <div role="alert" className="flex flex-col items-center py-14 text-center">
          <div className="relative mb-4">
            <div className="absolute inset-0 rounded-full blur-xl bg-destructive/10" />
            <AlertTriangle className="relative h-10 w-10 text-destructive/60" />
          </div>
          <p className="text-sm font-medium text-foreground">
            Failed to load decisions
          </p>
          <p className="text-xs text-muted-foreground mt-1 max-w-md">
            {error instanceof Error
              ? error.message
              : "An unexpected error occurred while fetching decisions."}
          </p>
          <Button
            variant="outline"
            size="sm"
            className="mt-4"
            onClick={() => refetch()}
          >
            <RefreshCw className="h-3.5 w-3.5 mr-1.5" />
            Retry
          </Button>
        </div>
      ) : !data?.decisions?.length && (page > 1 || hasNext) ? (
        <div className="space-y-3 py-14 text-center text-sm">
          <p>No decisions remain on this page.</p>
          <div className="flex flex-wrap justify-center gap-2">
            {page > 1 && <Button variant="outline" onClick={() => goToPage(1)}>Back to first page</Button>}
            {hasNext && <Button variant="outline" onClick={() => goToPage(page + 1)}>Next page</Button>}
          </div>
        </div>
      ) : !data?.decisions?.length ? (
        <div className="flex flex-col items-center py-14 text-center">
          <div className="relative mb-4">
            <div className="absolute inset-0 rounded-full bg-primary/8 blur-xl" />
            <FileText className="relative h-10 w-10 text-primary/25" />
          </div>
          <p className="text-sm font-medium text-muted-foreground">No decisions found</p>
          {hasFilters ? (
            <p className="text-xs text-muted-foreground mt-1">Try adjusting your filters.</p>
          ) : (
            <p className="text-xs text-muted-foreground mt-1">No decisions have been traced yet.</p>
          )}
        </div>
      ) : (
        <>
          <Table className="max-lg:block">
            <TableHeader className="max-lg:hidden">
              <TableRow>
                {columns.map(([field, label, align]) => (
                  <TableHead key={field} className={align}
                    aria-sort={field === sortField ? sortDir === "asc" ? "ascending" : "descending" : undefined}>
                    <button
                      type="button"
                      className={`inline-flex items-center hover:text-foreground transition-colors ${align ? "ml-auto" : ""}`}
                      onClick={() => toggleSort(field)}
                    >
                      {label}
                      <SortIcon field={field} active={sortField} dir={sortDir} />
                    </button>
                  </TableHead>
                ))}
              </TableRow>
            </TableHeader>
            <TableBody className="max-lg:grid max-lg:gap-3">
              {data.decisions.map((d) => (
                  <TableRow key={d.id} className={`${typeRowClass(d.decision_type)} [overflow-wrap:anywhere] max-lg:grid max-lg:grid-cols-2 max-lg:rounded-lg max-lg:border max-lg:bg-card max-lg:p-2 max-lg:[&:last-child]:border`}>
                    <TableCell className="text-xs text-muted-foreground max-lg:col-span-full lg:whitespace-nowrap">
                      <Link
                        to={`/decisions/${d.run_id}`}
                        state={{ decisionFilters: search, decision: d.id }}
                        className="hover:underline"
                      >
                        {formatDate(d.created_at)}
                      </Link>
                    </TableCell>
                    <TableCell>
                      <Badge variant="outline" className="font-mono text-xs">
                        {d.agent_id}
                      </Badge>
                    </TableCell>
                    <TableCell>
                      <Badge variant={decisionTypeBadgeVariant(d.decision_type)}>{d.decision_type}</Badge>
                    </TableCell>
                    <TableCell className="max-lg:col-span-full lg:min-w-44 lg:max-w-md">
                      <Link
                        to={`/decisions/${d.run_id}`}
                        state={{ decisionFilters: search, decision: d.id }}
                        className="hover:underline"
                      >
                        {truncate(d.outcome, 140)}
                      </Link>
                    </TableCell>
                    <TableCell className="text-right">
                      <div className="flex flex-wrap items-center gap-2 lg:justify-end">
                        <span className="text-xs text-muted-foreground lg:hidden">Confidence</span>
                        <div className="hidden h-1.5 w-12 rounded-full bg-muted overflow-hidden lg:block">
                          <div
                            className="h-full rounded-full bg-gradient-to-r from-primary to-blue-400 progress-fill-animated shadow-[0_0_6px_-1px_hsl(var(--glow-blue)/0.4)]"
                            style={{ width: `${(d.confidence * 100).toFixed(0)}%` }}
                          />
                        </div>
                        <span className="font-mono text-xs tabular-nums w-8 text-right">
                          {(d.confidence * 100).toFixed(0)}%
                        </span>
                      </div>
                    </TableCell>
                    <TableCell className="text-right">
                      <div className="flex flex-wrap items-center gap-2 lg:justify-end">
                        <span className="text-xs text-muted-foreground lg:hidden">Completeness</span>
                        <div className="hidden h-1.5 w-12 rounded-full bg-muted overflow-hidden lg:block">
                          <div
                            className={`h-full rounded-full progress-fill-animated ${
                              d.completeness_score >= 0.7
                                ? "bg-gradient-to-r from-emerald-600 to-emerald-400 shadow-[0_0_6px_-1px_hsl(var(--glow-emerald)/0.4)]"
                                : d.completeness_score >= 0.5
                                ? "bg-gradient-to-r from-amber-600 to-amber-400 shadow-[0_0_6px_-1px_hsl(var(--glow-amber)/0.4)]"
                                : "bg-gradient-to-r from-red-600 to-red-400 shadow-[0_0_6px_-1px_hsl(var(--glow-red)/0.4)]"
                            }`}
                            style={{ width: `${(d.completeness_score * 100).toFixed(0)}%` }}
                          />
                        </div>
                        <span className={`font-mono text-xs tabular-nums w-8 text-right ${
                          d.completeness_score >= 0.7
                            ? "text-emerald-600 dark:text-emerald-400"
                            : d.completeness_score >= 0.5
                            ? "text-amber-600 dark:text-amber-400"
                            : "text-red-600 dark:text-red-400"
                        }`}>
                          {(d.completeness_score * 100).toFixed(0)}%
                        </span>
                      </div>
                    </TableCell>
                    <TableCell className="text-xs text-muted-foreground max-lg:col-span-full">
                      <span className="mr-2 lg:hidden">Project</span>
                      {d.project ? (
                        <Badge variant="outline" className="font-mono text-xs">
                          {d.project}
                        </Badge>
                      ) : (
                        <span className="opacity-40">{"\u2014"}</span>
                      )}
                    </TableCell>
                  </TableRow>
              ))}
            </TableBody>
          </Table>

          {/* Pagination */}
          <div className="flex flex-wrap items-center justify-between gap-2">
            <p className="text-sm text-muted-foreground">
              {data.total == null ? `Page ${page}` : (
                <>Showing {(page - 1) * PAGE_SIZE + 1}&ndash;{(page - 1) * PAGE_SIZE + data.decisions.length} of {data.total.toLocaleString()}</>
              )}
            </p>
            <div className="flex gap-2">
              <Button
                variant="outline"
                size="sm"
                disabled={page <= 1}
                onClick={() => goToPage(page - 1)}
              >
                <ChevronLeft className="h-4 w-4" />
                Prev
              </Button>
              <Button
                variant="outline"
                size="sm"
                disabled={!hasNext}
                onClick={() => goToPage(page + 1)}
              >
                Next
                <ChevronRight className="h-4 w-4" />
              </Button>
            </div>
          </div>
        </>
      )}
    </div>
  );
}
