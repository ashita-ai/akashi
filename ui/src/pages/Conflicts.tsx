import { useReviewDialog } from "@/components/useReviewDialog";
import { TRIAGE_SHORTCUTS, useConflictTriageShortcuts } from "@/components/useConflictTriageShortcuts";
import { ActionError } from "@/components/ActionError";
import { ListFilter, facetOptions } from "@/components/ListFilter";
import { displaySides, FALSE_POSITIVE_LABEL_OPTIONS, refreshAfterReview } from "@/lib/reviews";
import { ReviewReceipt, ReviewHistory } from "@/components/ReviewHistory";
import { useReview, ReviewImpact } from "@/components/ReviewImpact";
import { ConflictAgents, ConflictWinner, type WinnerChoice } from "@/components/ConflictWinner";
import { Link, useLocation, useOutletContext, useSearchParams } from "react-router";
import type { QueuePosition } from "@/components/Layout";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import {
  listConflictGroups,
  patchConflict,
  getConflictDetail,
  listAgents,
  listDecisionFacets,
  listSupersedesSuggestions,
  confirmSupersedesSuggestion,
  dismissSupersedesSuggestion,
  ApiError,
} from "@/lib/api";
import type {
  DecisionConflict,
  FalsePositiveLabel,
  SupersedesSuggestion,
} from "@/types/api";
import { ReconcileConflictDialog } from "@/components/ReconcileConflictDialog";
import { SupersedesSuggestionCard, replacementId, suggestionAnchor } from "@/components/SupersedesSuggestionCard";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
} from "@/components/ui/dialog";
import { ConflictGroupCard, severityConfig } from "@/components/ConflictGroupCard";
import {
  AlertTriangle,
  ArrowLeft,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  HelpCircle,
  Keyboard,
  RefreshCw,
  XCircle,
} from "lucide-react";
import { useLayoutEffect, useState, type RefObject } from "react";

// ── Page ────────────────────────────────────────────────────────────────────

const PAGE_SIZE = 25;
const tabs = [
  { id: "conflicts", label: "Conflict Groups", short: "Groups" },
  { id: "supersedes", label: "Supersedes Suggestions", short: "Suggestions" },
  { id: "reviews", label: "Your reviews", short: "Your reviews" },
] as const;
type ConflictsTab = typeof tabs[number]["id"];

export default function Conflicts() {
  const queryClient = useQueryClient();
  const [savedBatch, setSavedBatch] = useState<string>();
  const [searchParams, setSearchParams] = useSearchParams();
  const { search, hash, state } = useLocation();
  const changes = typeof state?.changes === "string" && (!state.changes || state.changes.startsWith("?"))
    ? state.changes : undefined;
  const queuePosition = useOutletContext<{ queuePosition: RefObject<QueuePosition | null> } | null>()?.queuePosition;
  const [returnTo] = useState(() => queuePosition?.current);

  const activeTab = tabs.find(tab => tab.id === searchParams.get("tab"))?.id ?? "conflicts";
  const pageParam = Number(searchParams.get("page"));
  const page = Number.isSafeInteger(pageParam * PAGE_SIZE) && Number.isInteger(pageParam) && pageParam > 0 ? pageParam : 1;
  const kind = searchParams.get("conflict_kind");
  const status = searchParams.get("status");
  const severity = searchParams.get("severity");
  const filters = {
    agent_id: searchParams.get("agent") || undefined,
    project: searchParams.get("project") || undefined,
    decision_type: searchParams.get("decision_type") || undefined,
    severity: severity && Object.hasOwn(severityConfig, severity) ? severity : undefined,
    conflict_kind: kind === "cross_agent" || kind === "self_contradiction" ? kind : undefined,
    status: status === "all" ? undefined : status === "resolved" || status === "false_positive" ? status : "open",
  } satisfies NonNullable<Parameters<typeof listConflictGroups>[0]>;
  const extraCount = [filters.agent_id, filters.project, filters.decision_type, filters.conflict_kind].filter(Boolean).length;
  const hasOtherFilters = extraCount > 0 || !!filters.severity;
  const hasFilters = hasOtherFilters || filters.status !== "open";
  const [showExtra, setShowExtra] = useState(extraCount > 0);

  const { data: facets } = useQuery({
    queryKey: ["decision-facets"],
    queryFn: listDecisionFacets,
    enabled: activeTab === "conflicts",
    staleTime: 60_000,
  });

  const { data: agentsData } = useQuery({
    queryKey: ["agents"],
    queryFn: listAgents,
    enabled: activeTab === "conflicts",
    staleTime: 60_000,
  });

  const [adjudicateTarget, setAdjudicateTarget] =
    useState<DecisionConflict | null>(null);
  const [adjudicateStatus, setAdjudicateStatus] =
    useState<string>("resolved");
  const [adjudicateNote, setAdjudicateNote] = useState("");
  const [adjudicateWinner, setAdjudicateWinner] = useState<WinnerChoice | null>(null);
  const [falsePositiveLabel, setFalsePositiveLabel] =
    useState<FalsePositiveLabel>("unrelated_false_positive");
  const [adjudicateError, setAdjudicateError] = useState<string | null>(null);
  const [selectedIndex, setSelectedIndex] = useState<number>(-1);
  const [shortcutsOpen, setShortcutsOpen] = useState(false);

  const [reconcileTarget, setReconcileTarget] =
    useState<DecisionConflict | null>(null);

  const {
    data: conflictDetail,
    isFetching: isLoadingDetail,
    error: detailError,
    refetch: retryDetail,
  } = useQuery({
    queryKey: ["conflict-detail", adjudicateTarget?.id],
    queryFn: () => getConflictDetail(adjudicateTarget!.id),
    enabled: adjudicateTarget !== null,
    staleTime: 30_000,
  });
  const recommendation = detailError ? null : conflictDetail?.recommendation ?? null;
  const inaccessible = detailError instanceof ApiError && [403, 404].includes(detailError.status);
  // A live update may close a conflict while its dialog is still open.
  const alreadyClosed = conflictDetail?.status === "resolved" || conflictDetail?.status === "false_positive";

  const { data, isPending, isFetching, isError, error, refetch } = useQuery({
    queryKey: ["conflict-groups", page, filters],
    enabled: activeTab === "conflicts",
    queryFn: () =>
      listConflictGroups({
        limit: PAGE_SIZE,
        offset: (page - 1) * PAGE_SIZE,
        ...filters,
      }),
  });

  // An older suggestion reached through Changes may be outside the
  // newest page. The server can prioritize a still-visible pair.
  const linked = activeTab === "supersedes"
    ? /^#suggestion-([a-f\d-]{36})-([a-f\d-]{36})$/i.exec(hash)
    : null;
  const focus = linked ? `${linked[1]},${linked[2]}` : undefined;
  const {
    data: supersedesSuggestions = [],
    isPending: isSuggestionsPending,
    isError: isSuggestionsError,
    error: suggestionsError,
    refetch: refetchSuggestions,
  } = useQuery({
    queryKey: ["supersedes-suggestions", focus],
    queryFn: () => listSupersedesSuggestions(focus),
    enabled: activeTab !== "reviews",
    staleTime: 30_000,
  });

  const groups = data?.conflict_groups;
  // The target from Changes may mount after the page or may already have been reviewed.
  const requestedSuggestion = activeTab === "supersedes" && hash.startsWith("#suggestion-")
    ? hash.slice(1) : null;
  const targetSuggestion = requestedSuggestion &&
    supersedesSuggestions.some(s => suggestionAnchor(s) === requestedSuggestion)
    ? requestedSuggestion : null;
  useLayoutEffect(() => {
    if (targetSuggestion) document.getElementById(targetSuggestion)?.focus();
  }, [targetSuggestion]);

  // Wait for any invalidated queue to refresh. A saved review may have
  // removed the pair or even the group while we were away.
  useLayoutEffect(() => {
    if (!returnTo || queuePosition?.current !== returnTo) return;
    if (search !== returnTo.search) {
      queuePosition.current = null;
      return;
    }
    if (isPending || isFetching) return;
    queuePosition.current = null;
    if (document.activeElement !== document.body) return;
    const nearby = groups?.[Math.min(returnTo.groupIndex, groups.length - 1)];
    const target = document.getElementById(returnTo.linkId)
      ?? document.getElementById(`queue-group-${returnTo.groupId}`)
      ?? (nearby && document.getElementById(`queue-group-${nearby.id}`))
      ?? document.getElementById("queue-start");
    target?.focus();
    target?.scrollIntoView?.({ block: "center" });
  }, [queuePosition, returnTo, search, isPending, isFetching, groups]);

  const hasNext = data?.has_more ?? (data?.total != null && page * PAGE_SIZE < data.total);

  const review = useReview(adjudicateTarget?.id, adjudicateWinner);
  const adjudicateMutation = useMutation({
    onMutate: () => setAdjudicateError(null),
    mutationFn: (params: {
      id: string;
      status: string;
      resolution_note?: string;
      winning_decision_id?: string;
      cascade?: boolean;
      false_positive_label?: FalsePositiveLabel;
    }) =>
      patchConflict(params.id, {
        review: review.input(),
        status: params.status,
        resolution_note: params.resolution_note,
        winning_decision_id: params.winning_decision_id,
        cascade: params.cascade,
        false_positive_label: params.false_positive_label,
      }),
    onSuccess: (result) => {
      setSavedBatch(result.resolution_batch_id);
      refreshAfterReview(queryClient);
      setAdjudicateTarget(null);
      setAdjudicateNote("");
      setAdjudicateWinner(null);
      setFalsePositiveLabel("unrelated_false_positive");
      setAdjudicateError(null);
    },
    onError: (err) => {
      if (review.handleConflict(err)) return setAdjudicateError(null);
      if (err instanceof ApiError && err.status === 409) void retryDetail();
      setAdjudicateError(
        err instanceof ApiError ? err.message : "Failed to update conflict",
      );
    },
  });

  const adjudicateDialog = useReviewDialog({
    dirty: Boolean(adjudicateNote.trim()),
    pending: adjudicateMutation.isPending,
    onDismiss: () => setAdjudicateTarget(null),
  });

  const suggestionActionMutation = useMutation({
    mutationFn: async (params: {
      action: "confirm" | "dismiss";
      decisionId: string;
      supersededId: string;
    }) => {
      if (params.action === "confirm") {
        await confirmSupersedesSuggestion(params.decisionId, params.supersededId);
      } else {
        await dismissSupersedesSuggestion(params.decisionId, params.supersededId);
      }
    },
    onSuccess: (_, { action, decisionId, supersededId }) => {
      // Prevent a second submission while the refreshed list is on its way.
      queryClient.setQueriesData<SupersedesSuggestion[]>({ queryKey: ["supersedes-suggestions"] }, rows =>
        rows?.filter(row => action === "confirm"
          ? replacementId(row) !== supersededId && row.superseded_id !== supersededId
          : replacementId(row) !== decisionId || row.superseded_id !== supersededId),
      );
      refreshAfterReview(queryClient, true);
    },
  });

  function changeParam(key: string, value: string) {
    const params = new URLSearchParams(searchParams);
    if (key !== "page" && key !== "tab") params.delete("page");
    if (value) params.set(key, value);
    else params.delete(key);
    setSearchParams(params, { state });
  }

  function setTab(tab: ConflictsTab) {
    setSavedBatch(undefined);
    changeParam("tab", tab === "conflicts" ? "" : tab);
  }

  function goToPage(next: number) {
    changeParam("page", next > 1 ? String(next) : "");
    document.getElementById("queue-start")?.focus();
  }

  function openAdjudicateDialog(
    conflict: DecisionConflict,
    initial?: { status?: "resolved" | "false_positive"; winner?: WinnerChoice | null },
  ) {
    setAdjudicateTarget(conflict);
    setAdjudicateStatus(initial?.status ?? "resolved");
    setAdjudicateNote("");
    setAdjudicateWinner(initial?.winner ?? null);
    setFalsePositiveLabel("unrelated_false_positive");
    setAdjudicateError(null);
  }

  function openReconcileDialog(conflict: DecisionConflict) {
    setReconcileTarget(conflict);
  }

  const effectiveSelectedIndex =
    groups && groups.length > 0 && selectedIndex >= 0
      ? Math.min(selectedIndex, groups.length - 1)
      : -1;

  function activeOpenConflict(): DecisionConflict | null {
    if (!groups || groups.length === 0) return null;
    const idx = effectiveSelectedIndex >= 0 ? effectiveSelectedIndex : 0;
    const group = groups[idx];
    if (!group) return null;
    const rep = group.representative ?? group.open_conflicts?.[0];
    return rep && rep.status === "open" ? rep : null;
  }

  useConflictTriageShortcuts({
    enabled: activeTab === "conflicts",
    dialogOpen: adjudicateTarget !== null || reconcileTarget !== null || shortcutsOpen,
    helpOpen: shortcutsOpen,
    count: groups?.length ?? 0,
    selectedIndex: effectiveSelectedIndex,
    onSelect: (index) => {
      setSelectedIndex(index);
      const id = groups?.[index]?.id;
      if (id) {
        document.getElementById(`conflict-group-row-${id}`)?.scrollIntoView?.({ block: "nearest" });
      }
    },
    onToggleExpand: () => {
      if (!groups || groups.length === 0) return;
      const idx = effectiveSelectedIndex >= 0 ? effectiveSelectedIndex : 0;
      const id = groups[idx]?.id;
      if (!id) return;
      if (effectiveSelectedIndex < 0) setSelectedIndex(0);
      document.getElementById(`queue-group-${id}`)?.click();
    },
    onPickSide: (sideIndex) => {
      const target = activeOpenConflict();
      if (!target) return;
      const winningDecisionId = sideIndex === 0 ? target.decision_a_id : target.decision_b_id;
      openAdjudicateDialog(target, {
        status: "resolved",
        winner: { winning_decision_id: winningDecisionId, cascade: false },
      });
    },
    onFalsePositive: () => {
      const target = activeOpenConflict();
      if (!target) return;
      openAdjudicateDialog(target, { status: "false_positive", winner: null });
    },
    onReconcile: () => {
      const target = activeOpenConflict();
      if (!target) return;
      openReconcileDialog(target);
    },
    onUndoReview: () => {
      setTab("reviews");
    },
    onToggleHelp: () => setShortcutsOpen((prev) => !prev),
  });

  function handleAdjudicate() {
    if (!adjudicateTarget || alreadyClosed || inaccessible || !review.ready) return;
    adjudicateMutation.mutate({
      id: adjudicateTarget.id,
      status: adjudicateStatus,
      ...(adjudicateNote.trim() ? { resolution_note: adjudicateNote.trim() } : {}),
      ...(adjudicateStatus === "resolved" ? adjudicateWinner : null),
      ...(adjudicateStatus === "false_positive"
        ? { false_positive_label: falsePositiveLabel }
        : {}),
    });
  }

  return (
    <div className="space-y-3 sm:space-y-5 animate-page">
      {changes !== undefined && (
        <Link to={{ pathname: "/changes", search: changes }} state={{ changeLink: state.changeLink }}
          className="inline-flex min-h-10 items-center gap-2 text-sm text-muted-foreground hover:text-foreground">
          <ArrowLeft className="size-4" /> Back to changes
        </Link>
      )}
      <div className="page-header flex items-start justify-between gap-4">
        <div>
          <h1 id="queue-start" tabIndex={-1} className="outline-none text-2xl font-semibold">Conflicts</h1>
          <p className="mt-1 hidden text-sm text-muted-foreground sm:block">Contradictions detected between agent decisions</p>
        </div>
        {activeTab === "conflicts" && (
          <div className="flex items-center gap-2 shrink-0 mt-1">
            {data?.total != null && data.total > 0 && (
              <Badge role="status" variant="outline" className="text-xs">
                {data.total} group{data.total !== 1 ? "s" : ""}
              </Badge>
            )}
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="hidden sm:inline-flex gap-1.5 text-xs text-muted-foreground"
              aria-label="Keyboard shortcuts"
              onClick={() => setShortcutsOpen(true)}
            >
              <Keyboard className="size-3.5" aria-hidden="true" />
              Shortcuts
            </Button>
          </div>
        )}
      </div>

      <div role="tablist" aria-label="Conflict triage views" className="flex flex-wrap items-center border-b">
        {tabs.map(({ id, label, short }, index) => (
          <button key={id} id={`tab-${id}`} type="button" role="tab" aria-controls="triage-panel"
            aria-selected={activeTab === id} tabIndex={activeTab === id ? 0 : -1} aria-label={label}
            onClick={() => setTab(id)}
            onKeyDown={(event) => {
              let target = index;
              switch (event.key) {
                case "ArrowLeft": target = (index + tabs.length - 1) % tabs.length; break;
                case "ArrowRight": target = (index + 1) % tabs.length; break;
                case "Home": target = 0; break;
                case "End": target = tabs.length - 1; break;
                default: return;
              }
              event.preventDefault();
              const next = tabs[target]!.id;
              document.getElementById(`tab-${next}`)?.focus();
              setTab(next);
            }}
            className="inline-flex flex-1 items-center justify-center gap-1 whitespace-nowrap border-b-2 border-transparent px-1 py-2 -mb-px text-xs font-medium text-muted-foreground hover:text-foreground aria-selected:border-primary aria-selected:text-foreground sm:flex-none sm:px-3 sm:text-sm">
            <span className="sm:hidden">{short}</span><span className="hidden sm:inline">{label}</span>
            {id === "supersedes" && supersedesSuggestions.length > 0 && (
              <Badge variant="warning" className="px-1.5 py-0 text-xs">{supersedesSuggestions.length}</Badge>
            )}
          </button>
        ))}
      </div>

      <div id="triage-panel" role="tabpanel" aria-labelledby={`tab-${activeTab}`} className="space-y-4">
        {activeTab !== "reviews" && <ReviewReceipt batch={savedBatch} />}
        {activeTab === "reviews" ? <ReviewHistory /> : activeTab === "supersedes" ? (
          <div className="space-y-4">
            {suggestionActionMutation.isSuccess ? (
              <p role="status" className="text-sm">
                {suggestionActionMutation.variables.action === "confirm"
                  ? `Replacement confirmed. Decision ${suggestionActionMutation.variables.supersededId.slice(0, 8)} retired.`
                  : "Suggestion dismissed. Both decisions are unchanged."}
              </p>
            ) : requestedSuggestion && !targetSuggestion && !isSuggestionsPending && !isSuggestionsError && (
              <p role="status" className="text-sm text-muted-foreground">This suggestion is no longer in the list.</p>
            )}
            {isSuggestionsPending ? (
              <div className="space-y-3">
                {Array.from({ length: 3 }).map((_, i) => (
                  <Skeleton key={i} className="h-28 w-full" />
                ))}
              </div>
            ) : isSuggestionsError ? (
              <div role="alert" className="flex flex-col items-center py-14 text-center">
                <AlertTriangle className="h-10 w-10 text-destructive/60 mb-3" />
                <p className="text-sm font-medium text-foreground">
                  Failed to load supersedes suggestions
                </p>
                <p className="text-xs text-muted-foreground mt-1 max-w-md">
                  {suggestionsError instanceof Error
                    ? suggestionsError.message
                    : "An unexpected error occurred."}
                </p>
                <Button
                  variant="outline"
                  size="sm"
                  className="mt-4"
                  onClick={() => refetchSuggestions()}
                >
                  <RefreshCw className="h-3.5 w-3.5 mr-1.5" />
                  Retry
                </Button>
              </div>
            ) : supersedesSuggestions.length === 0 ? (
              <div className="flex flex-col items-center py-14 text-center">
                <CheckCircle2 className="h-10 w-10 text-emerald-500/30 mb-3" />
                <p className="text-sm font-medium text-muted-foreground">
                  No pending supersedes suggestions
                </p>
                <p className="text-xs text-muted-foreground/60 mt-1 max-w-md">
                  When a decision appears to replace another, you can review both here.
                </p>
              </div>
            ) : (
              <div className="space-y-3">
                {supersedesSuggestions.map((suggestion) => {
                  const decisionId = replacementId(suggestion);
                  const rowKey = `${decisionId}:${suggestion.superseded_id}`;
                  const attempted = suggestionActionMutation.variables;
                  const matches = attempted?.decisionId === decisionId && attempted.supersededId === suggestion.superseded_id;
                  return (
                    <SupersedesSuggestionCard
                      key={rowKey}
                      suggestion={suggestion}
                      isBusy={suggestionActionMutation.isPending}
                      failure={matches ? suggestionActionMutation.error : null}
                      onConfirm={(dId, sId) =>
                        suggestionActionMutation.mutate({
                          action: "confirm",
                          decisionId: dId,
                          supersededId: sId,
                        })
                      }
                      onDismiss={(dId, sId) =>
                        suggestionActionMutation.mutate({
                          action: "dismiss",
                          decisionId: dId,
                          supersededId: sId,
                        })
                      }
                    />
                  );
                })}
              </div>
            )}
          </div>
        ) : (
          <>
            <div className="grid grid-cols-2 gap-x-3 gap-y-2 sm:grid-cols-3 xl:grid-cols-6">
              <ListFilter label="Status" value={filters.status ?? "all"}
                options={[["open", "Open"], ["resolved", "Resolved"], ["false_positive", "False positive"], ["all", "All statuses"]]}
                onChange={v => changeParam("status", v === "open" ? "" : v)} />
              <ListFilter label="Severity" value={filters.severity ?? ""}
                options={[["", "All severities"], ...Object.entries(severityConfig).map(([k, v]): [string, string] => [k, v.label])]}
                onChange={v => changeParam("severity", v)} />
              <div className={`col-span-full flex items-center sm:order-last justify-between ${hasFilters ? "" : "sm:hidden"}`}>
                <Button variant="ghost" size="sm" className="sm:hidden" aria-expanded={showExtra}
                  aria-controls="extra-filters" onClick={() => setShowExtra(!showExtra)}>
                  {showExtra ? <ChevronUp className="size-4" /> : <ChevronDown className="size-4" />}
                  {showExtra ? "Fewer filters" : "More filters"}{extraCount ? ` (${extraCount})` : ""}
                </Button>
                {hasFilters && (
                  <Button variant="ghost" size="sm" className="sm:ml-auto" onClick={() => setSearchParams({})}>
                    Clear filters
                  </Button>
                )}
              </div>
              <div id="extra-filters" className={showExtra ? "contents" : "hidden sm:contents"}>
                <ListFilter label="Project" value={filters.project ?? ""}
                  options={facetOptions("All projects", facets?.projects)}
                  onChange={v => changeParam("project", v)} />
                <ListFilter label="Agent" value={filters.agent_id ?? ""}
                  options={facetOptions("All agents", agentsData?.map(a => a.agent_id))}
                  onChange={v => changeParam("agent", v)} />
                <ListFilter label="Decision type" value={filters.decision_type ?? ""}
                  options={facetOptions("All types", facets?.types)}
                  onChange={v => changeParam("decision_type", v)} />
                <ListFilter label="Conflict kind" value={filters.conflict_kind ?? ""}
                  options={[["", "All kinds"], ["cross_agent", "Cross-agent"], ["self_contradiction", "Same agent"]]}
                  onChange={v => changeParam("conflict_kind", v)} />
              </div>
            </div>

            {!isError && data?.scoring_warning && (
              <div role="alert" className="flex items-start gap-2 rounded-md border p-3 text-sm">
                <AlertTriangle className="mt-0.5 size-4 shrink-0 text-amber-600" aria-hidden="true" />
                <span>{data.scoring_warning}</span>
              </div>
            )}
            {isPending ? (
              <div className="space-y-4">
                {Array.from({ length: 3 }).map((_, i) => (
                  <Skeleton key={i} className="h-32 w-full" />
                ))}
              </div>
            ) : isError ? (
              <div role="alert" className="flex flex-col items-center py-14 text-center">
                <div className="relative mb-4">
                  <div className="absolute inset-0 rounded-full blur-xl bg-destructive/10" />
                  <AlertTriangle className="relative h-10 w-10 text-destructive/60" />
                </div>
                <p className="text-sm font-medium text-foreground">
                  Failed to load conflicts
                </p>
                <p className="text-xs text-muted-foreground mt-1 max-w-md">
                  {error instanceof Error
                    ? error.message
                    : "An unexpected error occurred while fetching conflicts."}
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
            ) : !groups?.length && (page > 1 || hasNext) ? (
              <div className="space-y-3 py-14 text-center text-sm">
                <p>No conflicts remain on this page.</p>
                <div className="flex flex-wrap justify-center gap-2">
                  {page > 1 && <Button variant="outline" onClick={() => goToPage(1)}>Back to first page</Button>}
                  {hasNext && <Button variant="outline" onClick={() => goToPage(page + 1)}>Next page</Button>}
                </div>
              </div>
            ) : !groups?.length ? (
              <div className="mx-auto max-w-md space-y-2 py-14 text-center text-sm">
                <p role="status" className="font-medium">
                  {!hasFilters ? "No open conflicts"
                    : !hasOtherFilters && !filters.status ? "No recorded conflicts"
                    : "No conflicts match the current filters"}
                </p>
                <p className="leading-relaxed text-muted-foreground">
                  This queue shows recorded conflicts only when you can view both decisions.
                  Akashi checks selected pairs and can miss disagreements.
                </p>
                {filters.status === "open" && (
                  <Button variant="outline" size="sm" onClick={() => changeParam("status", "all")}>
                    Include closed conflicts
                  </Button>
                )}
              </div>
            ) : (
              <>
                <div className="space-y-3">
                  {groups.map((group, groupIndex) => (
                    <div
                      key={group.id}
                      id={`conflict-group-row-${group.id}`}
                      className={returnTo?.search === search ? undefined : "animate-list-item"}
                      onClick={() => setSelectedIndex(groupIndex)}
                    >
                      <ConflictGroupCard
                        group={group}
                        selected={effectiveSelectedIndex === groupIndex}
                        initiallyExpanded={returnTo?.search === search && returnTo.groupId === group.id && returnTo.expanded}
                        onInspect={(linkId, expanded) => {
                          if (queuePosition) queuePosition.current = { search, groupId: group.id, groupIndex, linkId, expanded };
                        }}
                        onAdjudicate={openAdjudicateDialog}
                        onReconcile={openReconcileDialog}
                      />
                    </div>
                  ))}
                </div>

                {data && (page > 1 || hasNext) && (
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <p className="text-sm text-muted-foreground">
                      {data.total == null ? `Page ${page}` : (
                        <>Showing {(page - 1) * PAGE_SIZE + 1}&ndash;{(page - 1) * PAGE_SIZE + groups.length} of {data.total.toLocaleString()}</>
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
                )}
              </>
            )}
          </>
        )}
      </div>

      {/* Adjudication dialog */}
      <Dialog
        open={adjudicateTarget !== null}
        onOpenChange={adjudicateDialog.onOpenChange}
      >
        <DialogContent
          {...adjudicateDialog.focusProps}
          className="[overflow-wrap:anywhere]"
          heading="Adjudicate Conflict"
        >
          <DialogDescription>
            Update the status of this conflict between{" "}
            {adjudicateTarget && <ConflictAgents conflict={adjudicateTarget} />}{" "}
            on <strong>{adjudicateTarget?.decision_type}</strong>.
          </DialogDescription>
          <fieldset disabled={adjudicateMutation.isPending} className="min-w-0 space-y-4 py-2">
            {/* Disputed question */}
            {adjudicateTarget?.disputed_question && (
              <div className="rounded-md border bg-amber-500/5 border-amber-500/20 p-3 flex items-start gap-2">
                <HelpCircle className="h-4 w-4 text-amber-500 shrink-0 mt-0.5" />
                <p className="text-sm font-medium text-foreground leading-snug">
                  {adjudicateTarget.disputed_question}
                </p>
              </div>
            )}

            {isLoadingDetail ? (
              <p role="status" className="text-sm text-muted-foreground">Checking current conflict status…</p>
            ) : detailError && (
              <div role="alert" className="flex flex-wrap items-center gap-2 rounded-md border border-amber-500/50 p-3 text-sm">
                <p>{inaccessible
                  ? "This conflict is no longer available. Check your access or return to the queue."
                  : "Could not refresh the conflict status or recommendation. Showing the queue snapshot."}</p>
                <Button type="button" variant="outline" size="sm" onClick={() => void retryDetail()}>Retry details</Button>
              </div>
            )}
            {adjudicateTarget && (adjudicateTarget.reasoning_a || adjudicateTarget.reasoning_b
              || adjudicateTarget.claim_text_a || adjudicateTarget.claim_text_b) && (
              <details className="space-y-2 rounded-md border p-3 text-sm">
                <summary className="cursor-pointer font-medium">Claims and reasoning</summary>
                {displaySides(adjudicateTarget).map(side => {
                  const claim = adjudicateTarget[`claim_text_${side}`];
                  const reasoning = adjudicateTarget[`reasoning_${side}`];
                  if (!claim && !reasoning) return null;
                  return (
                    <div key={side} className="space-y-1 border-t pt-2">
                      <p className="text-xs font-semibold">Side {side.toUpperCase()} · {adjudicateTarget[`agent_${side}`]}</p>
                      {claim && <blockquote className="whitespace-pre-wrap border-l-2 border-primary/50 pl-2">{claim}</blockquote>}
                      {reasoning && <p className="whitespace-pre-wrap text-muted-foreground">{reasoning}</p>}
                    </div>
                  );
                })}
              </details>
            )}

            <fieldset className="min-w-0 space-y-2">
              <legend className="text-sm font-medium">Action</legend>
              <div className="flex flex-wrap gap-2">
                <Button
                  aria-pressed={adjudicateStatus === "resolved"}
                  variant={
                    adjudicateStatus === "resolved" ? "default" : "outline"
                  }
                  size="sm"
                  onClick={() => setAdjudicateStatus("resolved")}
                >
                  <CheckCircle2 className="h-3.5 w-3.5 mr-1.5" />
                  Resolve
                </Button>
                <Button
                  aria-pressed={adjudicateStatus === "false_positive"}
                  variant={
                    adjudicateStatus === "false_positive" ? "default" : "outline"
                  }
                  size="sm"
                  onClick={() => {
                    setAdjudicateStatus("false_positive");
                    setAdjudicateWinner(null);
                  }}
                >
                  <XCircle className="h-3.5 w-3.5 mr-1.5" />
                  False Positive
                </Button>
              </div>
            </fieldset>
            {adjudicateStatus === "resolved" && adjudicateTarget && (
              <ConflictWinner
                scopeBlocked={review.scopeBlocked}
                conflict={adjudicateTarget}
                recommendation={recommendation}
                value={adjudicateWinner}
                onChange={setAdjudicateWinner}
              />
            )}
            {!alreadyClosed && !inaccessible && <ReviewImpact review={review} />}
            {adjudicateStatus === "false_positive" && (
              <div className="space-y-2">
                <label
                  htmlFor="adjudicate-fp-label"
                  className="text-sm font-medium"
                >
                  False positive reason
                </label>
                <select
                  id="adjudicate-fp-label"
                  value={falsePositiveLabel}
                  onChange={(e) =>
                    setFalsePositiveLabel(e.target.value as FalsePositiveLabel)
                  }
                  className="flex h-9 w-full rounded-md border border-input bg-background px-3 py-1 text-sm shadow-sm focus:outline-none focus:ring-2 focus:ring-ring"
                >
                  {FALSE_POSITIVE_LABEL_OPTIONS.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </div>
            )}
            <div className="space-y-2">
              <label htmlFor="resolution-note" className="text-sm font-medium">Note (optional)</label>
              <textarea
                id="resolution-note"
                className="w-full rounded-md border bg-background px-3 py-2 text-sm min-h-[80px] resize-none focus:outline-none focus:ring-2 focus:ring-ring"
                placeholder="Describe why this conflict was adjudicated this way..."
                value={adjudicateNote}
                onChange={(e) => setAdjudicateNote(e.target.value)}
              />
            </div>
            {alreadyClosed && (
              <p role="alert" className="text-sm text-destructive">
                This conflict has already been reviewed. Close the dialog to return to the queue.
              </p>
            )}
            {!alreadyClosed && adjudicateError && (
              <ActionError key={adjudicateMutation.submittedAt} message={adjudicateError} />
            )}
          </fieldset>
          <DialogFooter>
            <Button
              variant="outline"
              disabled={adjudicateMutation.isPending}
              onClick={adjudicateDialog.dismiss}
            >
              {alreadyClosed ? "Close" : "Cancel"}
            </Button>
            <Button
              onClick={handleAdjudicate}
              disabled={adjudicateMutation.isPending || alreadyClosed || inaccessible || !review.ready}
            >
              <Check className="h-4 w-4 mr-1.5" />
              {adjudicateMutation.isPending ? "Saving\u2026" : "Save"}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* Reconcile (ADR-016 Synthesis) dialog */}
      <ReconcileConflictDialog
        onSaved={setSavedBatch}
        conflict={reconcileTarget}
        open={reconcileTarget !== null}
        onOpenChange={(open) => !open && setReconcileTarget(null)}
      />

      {/* Keyboard shortcuts help dialog */}
      <Dialog open={shortcutsOpen} onOpenChange={setShortcutsOpen}>
        <DialogContent heading="Keyboard Shortcuts">
          <DialogDescription>
            Triage open conflict groups quickly without leaving the keyboard. Shortcuts pause while typing or when a review dialog is open.
          </DialogDescription>
          <dl className="divide-y text-sm">
            {TRIAGE_SHORTCUTS.map((item) => (
              <div key={item.key} className="flex items-center justify-between gap-4 py-2">
                <dt className="font-mono text-xs rounded border bg-muted px-2 py-0.5 text-foreground">{item.key}</dt>
                <dd className="text-muted-foreground text-right">{item.description}</dd>
              </div>
            ))}
          </dl>
          <DialogFooter>
            <Button variant="outline" onClick={() => setShortcutsOpen(false)}>Close</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  );
}
