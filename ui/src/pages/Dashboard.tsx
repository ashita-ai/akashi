import { useQuery } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState } from "react";
import {
  ApiError,
  getRecentDecisions,
  getTraceHealth,
  getConflictAnalytics,
  queryDecisions,
} from "@/lib/api";
import type { DecisionTypeCount } from "@/types/api";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { cn } from "@/lib/utils";
import {
  AlertTriangle,
  CalendarDays,
  ChevronDown,
  Clock,
  FileText,
  HeartPulse,
  Info,
  Lightbulb,
  Quote,
  TrendingDown,
  TrendingUp,
  Users,
  Zap,
} from "lucide-react";
import { Link } from "react-router";
import {
  ConflictTrend,
  DecisionTypeChart,
  PeriodSelector,
  ProgressRing,
  StackedBar,
  TrendChart,
  buildDailyStats,
  healthStatusConfig,
  pct,
  periodToTimeRange,
  resolutionTime,
  severityColor,
  type Period,
  type ScorecardAgent,
} from "@/components/DashboardCharts";
import { DashboardActivityCards } from "@/components/DashboardActivityCards";

// ── Main Page ────────────────────────────────────────────────────────

export default function Dashboard() {
  const [period, setPeriod] = useState<Period>("30d");
  const [tipsOpen, setTipsOpen] = useState(false);
  const [retrying, setRetrying] = useState(false);
  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => {
    // The login form unmounts on sign-in. Give keyboard users a starting
    // point without stealing focus from an active navigation control.
    if (document.activeElement === document.body) heading.current?.focus();
  }, []);

  const recent = useQuery({
    queryKey: ["dashboard", "recent"],
    queryFn: () => getRecentDecisions({ limit: 5 }),
  });
  const traceHealth = useQuery({
    queryKey: ["dashboard", "trace-health", period],
    queryFn: () => getTraceHealth(periodToTimeRange(period)),
    // The trace health endpoint is admin-only. A retry cannot grant access.
    retry: (count, error) => count < 1 && !(error instanceof ApiError && error.status === 403),
    staleTime: 30_000,
  });
  const conflictAnalytics = useQuery({
    queryKey: ["dashboard", "conflict-analytics", period],
    queryFn: () => getConflictAnalytics({ period }),
    staleTime: 30_000,
  });
  const decisionsTrend = useQuery({
    queryKey: ["dashboard", "decisions-trend", period],
    queryFn: () =>
      queryDecisions({
        filters: { time_range: periodToTimeRange(period) },
        include: ["alternatives", "evidence"],
        order_by: "created_at",
        order_dir: "desc",
        limit: 500,
        offset: 0,
      }),
    staleTime: 60_000,
  });

  const restricted = traceHealth.error instanceof ApiError && traceHealth.error.status === 403;
  const health = restricted ? undefined : traceHealth.data;
  const healthConfig = healthStatusConfig[health?.status ?? ""] ?? {
    label: "Unknown",
    color: "text-muted-foreground",
    ring: "stroke-muted-foreground",
  };
  const completeness = health?.completeness?.avg_completeness ?? 0;

  const analytics = conflictAnalytics.data;
  const decisionList = decisionsTrend.data?.decisions ?? [];
  const dailyStats = useMemo(() => buildDailyStats(decisionList), [decisionList]);

  /** Server-aggregated total decisions for the period, falling back to query total. */
  const periodTotalDecisions =
    health?.completeness != null
      ? health.completeness.total_decisions
      : decisionsTrend.data?.total;

  const serverAgents = health?.confidence_distribution?.by_agent;

  /** Period-scoped distinct active agents: prefer server-aggregated traceHealth over the 500-row sample. */
  const periodActiveAgentCount = useMemo(() => {
    if (serverAgents) {
      return serverAgents.filter((a) => a.decision_count > 0).length;
    }
    const ids = new Set(decisionList.map((d) => d.agent_id));
    return ids.size;
  }, [serverAgents, decisionList]);

  /** Period-scoped agent scorecard: prefer server-aggregated traceHealth counts, enriched with last_decision_at from recent sample when available. */
  const periodAgentScorecard = useMemo((): ScorecardAgent[] => {
    const lastAtByAgent: Record<string, string> = {};
    for (const d of decisionList) {
      const prev = lastAtByAgent[d.agent_id];
      if (!prev || d.created_at > prev) {
        lastAtByAgent[d.agent_id] = d.created_at;
      }
    }

    if (serverAgents) {
      return serverAgents.map((a) => ({
        agent_id: a.agent_id,
        decision_count: a.decision_count,
        avg_confidence: a.avg_confidence,
        last_decision_at: lastAtByAgent[a.agent_id] ?? null,
      }));
    }

    const byAgent: Record<string, { count: number; lastAt: string }> = {};
    for (const d of decisionList) {
      const prev = byAgent[d.agent_id];
      byAgent[d.agent_id] = {
        count: (prev?.count ?? 0) + 1,
        lastAt: prev && prev.lastAt > d.created_at ? prev.lastAt : d.created_at,
      };
    }
    return Object.entries(byAgent).map(([agent_id, stats]) => ({
      agent_id,
      decision_count: stats.count,
      last_decision_at: stats.lastAt,
    }));
  }, [serverAgents, decisionList]);

  const serverDecisionTypes = useMemo((): DecisionTypeCount[] | null => {
    if (health?.decision_type_distribution && health.decision_type_distribution.length > 0) {
      return health.decision_type_distribution;
    }
    const byType = health?.completeness_by_type ?? health?.by_decision_type;
    if (byType && byType.length > 0) {
      return byType.map((t) => ({
        decision_type: t.decision_type,
        count: t.count,
      }));
    }
    return null;
  }, [health?.decision_type_distribution, health?.completeness_by_type, health?.by_decision_type]);

  /** Decision type distribution: prefer server-aggregated traceHealth over the 500-row sample. */
  const periodDecisionTypes: DecisionTypeCount[] = useMemo(() => {
    if (serverDecisionTypes) {
      return [...serverDecisionTypes].sort((a, b) => b.count - a.count);
    }
    const counts: Record<string, number> = {};
    for (const d of decisionList) {
      counts[d.decision_type] = (counts[d.decision_type] ?? 0) + 1;
    }
    return Object.entries(counts)
      .map(([decision_type, count]) => ({ decision_type, count }))
      .sort((a, b) => b.count - a.count);
  }, [serverDecisionTypes, decisionList]);

  /** Trace quality metrics: prefer server-aggregated traceHealth completeness/evidence over the 500-row sample. */
  const periodTraceQuality = useMemo(() => {
    if (health?.completeness) {
      const total = health.completeness.total_decisions;
      const evidenceTotal = health.evidence?.total_decisions ?? total;
      return {
        total,
        withReasoning: health.completeness.with_reasoning,
        withAlternatives: health.completeness.with_alternatives,
        withEvidence: health.evidence?.with_evidence ?? 0,
        evidenceTotal,
      };
    }
    const total = decisionList.length;
    const withReasoning = decisionList.filter(
      (d) => d.reasoning != null && d.reasoning.length > 0,
    ).length;
    const withAlternatives = decisionList.filter(
      (d) => d.alternatives != null && d.alternatives.length > 0,
    ).length;
    const withEvidence = decisionList.filter(
      (d) => d.evidence != null && d.evidence.length > 0,
    ).length;
    return { total, withReasoning, withAlternatives, withEvidence, evidenceTotal: total };
  }, [health?.completeness, health?.evidence, decisionList]);

  const os = health?.outcome_signals;
  const conflictMetrics = health?.conflicts;
  const openConflictGroups = conflictMetrics?.open_groups ?? conflictMetrics?.open;
  const openConflictIndividual = conflictMetrics?.open_individual;
  const stabilityPct =
    os && os.decisions_total > 0
      ? ((os.decisions_total - os.revised_within_48h) / os.decisions_total) * 100
      : null;
  const citationPct =
    os && os.decisions_total > 0
      ? (os.cited_at_least_once / os.decisions_total) * 100
      : null;
  const mttrHours = analytics?.summary?.mean_time_to_resolution_hours;
  const sources = [
    { label: "trace health", query: traceHealth, restricted },
    { label: "decision trends", query: decisionsTrend },
    { label: "conflict analytics", query: conflictAnalytics },
    { label: "recent decisions", query: recent },
  ];
  const failed = sources.filter(source => source.query.isError && !source.restricted);
  const loading = sources.some(source => source.query.isPending);

  async function retryFailed(trigger: HTMLButtonElement) {
    if (retrying) return;
    setRetrying(true);
    try {
      const results = await Promise.all(failed.map(source => source.query.refetch()));
      // The retry control will disappear on success. Leave focus alone if
      // the user has moved on while a request was in flight.
      if (results.every(result => result.isSuccess) && document.activeElement === trigger) {
        heading.current?.focus();
      }
    } finally {
      setRetrying(false);
    }
  }

  return (
    <div className="space-y-5 sm:space-y-8">
      <div className="page-header flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 ref={heading} tabIndex={-1} className="text-2xl font-semibold">Dashboard</h1>
          <p className="mt-1 text-sm text-muted-foreground">
            Decision audit trail and agent coordination health
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-3">
          <Link to="/changes" className="inline-flex min-h-9 items-center gap-1.5 text-sm font-medium text-primary hover:underline">
            <CalendarDays className="size-4" /> Daily changes
          </Link>
          <PeriodSelector value={period} onChange={setPeriod} />
          {health && (
            <div className="flex items-center gap-2 rounded-full border px-3 py-1.5 text-[11px] font-medium text-muted-foreground bg-muted/30 uppercase tracking-wider">
              <span className={`h-1.5 w-1.5 rounded-full ${healthConfig.color.replace("text-", "bg-")}`} />
              {healthConfig.label}
            </div>
          )}
        </div>
      </div>

      <p role="status" className="sr-only">
        {retrying ? "Retrying dashboard requests…" : loading ? "Loading dashboard…" : failed.length ? "" : "Dashboard loaded."}
      </p>
      {restricted && (
        <p className="text-sm text-muted-foreground">
          Trace health and organization-wide conflict counts require admin access.
        </p>
      )}
      {(failed.length > 0 || retrying) && (
        <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-amber-500/50 p-3 text-sm">
          {retrying ? <p>Refreshing unavailable data…</p> : (
            <p role="alert">Some dashboard data is unavailable. Could not refresh {failed.map(source => source.label).join(", ")}.</p>
          )}
          <button
            className="min-h-9 rounded px-2 font-medium text-primary hover:underline aria-disabled:opacity-50"
            type="button"
            onClick={event => void retryFailed(event.currentTarget)}
            aria-disabled={retrying}
          >
            {retrying ? "Retrying…" : "Retry"}
          </button>
        </div>
      )}

      {/* ── Metric cards ── */}
      <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
        <Card className="gradient-border min-w-0">
          <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2 max-sm:px-3 max-sm:pt-3">
            <CardTitle className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground sm:text-xs"><Link to="/decisions" className="after:absolute after:inset-0 hover:underline">Decisions</Link></CardTitle>
            <FileText className="hidden h-4 w-4 sm:block text-primary/50" />
          </CardHeader>
          <CardContent className="max-sm:px-3 max-sm:pb-3">
            {health?.completeness == null && decisionsTrend.isPending ? (
              <Skeleton className="h-8 w-20" />
            ) : (
              <div className="text-3xl font-semibold tabular-nums tracking-tight">
                {periodTotalDecisions?.toLocaleString() ?? "—"}
              </div>
            )}
            <p className="text-[11px] text-muted-foreground mt-1">in period</p>
          </CardContent>
        </Card>

        <Card className="gradient-border min-w-0">
          <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2 max-sm:px-3 max-sm:pt-3">
            <CardTitle className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground sm:text-xs"><Link to="/agents" className="after:absolute after:inset-0 hover:underline">Active Agents</Link></CardTitle>
            <Users className="hidden h-4 w-4 sm:block text-primary/50" />
          </CardHeader>
          <CardContent className="max-sm:px-3 max-sm:pb-3">
            {!serverAgents && decisionsTrend.isPending ? (
              <Skeleton className="h-8 w-12" />
            ) : (
              <div className="text-3xl font-semibold tabular-nums tracking-tight">
                {!serverAgents && decisionsTrend.isError ? "—" : periodActiveAgentCount.toLocaleString()}
              </div>
            )}
            <p className="text-[11px] text-muted-foreground mt-1">with decisions in period</p>
          </CardContent>
        </Card>

        <Card className="gradient-border min-w-0">
          <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2 max-sm:px-3 max-sm:pt-3">
            <CardTitle className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground sm:text-xs"><Link to="/conflicts" className="after:absolute after:inset-0 hover:underline">Open Conflicts</Link></CardTitle>
            <AlertTriangle className="hidden h-4 w-4 sm:block text-amber-500/60" />
          </CardHeader>
          <CardContent className="max-sm:px-3 max-sm:pb-3">
            {traceHealth.isPending ? (
              <Skeleton className="h-8 w-12" />
            ) : (
              <div className="text-3xl font-semibold tabular-nums tracking-tight">
                {openConflictGroups?.toLocaleString() ?? "—"}
              </div>
            )}
            <p className="text-[11px] text-muted-foreground mt-1">
              {traceHealth.isPending ? "Loading" : openConflictGroups == null ? "Count unavailable" : openConflictIndividual != null && openConflictIndividual !== openConflictGroups
                ? `${openConflictIndividual.toLocaleString()} pair${openConflictIndividual !== 1 ? "s" : ""} across groups`
                : openConflictGroups ? "need attention" : "none pending"}
            </p>
          </CardContent>
        </Card>

        <Card className="gradient-border min-w-0">
          <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2 max-sm:px-3 max-sm:pt-3">
            <CardTitle className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground sm:text-xs">Trace Health</CardTitle>
            <HeartPulse className="hidden h-4 w-4 sm:block text-emerald-500/60" />
          </CardHeader>
          <CardContent className="max-sm:px-3 max-sm:pb-3">
            {traceHealth.isPending ? (
              <Skeleton className="h-8 w-20" />
            ) : traceHealth.error ? (
              <p className="text-sm text-muted-foreground">{restricted ? "Admin only" : "Unavailable"}</p>
            ) : (
              <div className="flex items-center gap-3">
                <ProgressRing
                  value={completeness}
                  className={`hidden h-10 w-10 sm:block ${healthConfig.ring}`}
                />
                <div>
                  <div className={`text-base sm:text-lg font-semibold leading-tight ${healthConfig.color}`}>
                    {healthConfig.label}
                  </div>
                  <p className="text-[11px] text-muted-foreground">
                    {(completeness * 100).toFixed(0)}% complete
                  </p>
                </div>
              </div>
            )}
          </CardContent>
        </Card>
      </div>

      {/* ── Coverage tips (collapsible) ── */}
      {health?.gaps && health.gaps.length > 0 && (
        <div className="rounded-lg border border-amber-500/20 bg-amber-500/[0.03]">
          <button
            type="button"
            aria-expanded={tipsOpen}
            aria-controls={tipsOpen ? "coverage-tips" : undefined}
            onClick={() => setTipsOpen((o) => !o)}
            className="flex w-full items-center gap-2 px-4 py-3 text-left"
          >
            <Lightbulb className="h-3.5 w-3.5 text-amber-500/80 shrink-0" />
            <span className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground sm:text-xs">
              Coverage Tips
            </span>
            <span className="text-[11px] font-normal normal-case tracking-normal text-muted-foreground/60">
              {health.gaps.length} suggestion{health.gaps.length !== 1 ? "s" : ""}
            </span>
            <ChevronDown
              className={cn(
                "ml-auto h-4 w-4 text-muted-foreground/60 transition-transform duration-200",
                tipsOpen && "rotate-180",
              )}
            />
          </button>
          {tipsOpen && (
            <div className="px-4 pb-4" id="coverage-tips">
              <ul className="space-y-1.5">
                {health.gaps.map((gap, i) => (
                  <li
                    key={i}
                    className="flex items-start gap-2.5 rounded-md px-3 py-2 text-sm bg-muted/40 border border-border/50"
                  >
                    <Info className="h-3.5 w-3.5 shrink-0 text-amber-500/70 mt-0.5" />
                    <span className="text-muted-foreground leading-snug">{gap}</span>
                  </li>
                ))}
              </ul>
            </div>
          )}
        </div>
      )}

      {/* ── Outcome Signals ── */}
      <div className="grid grid-cols-3 gap-2 sm:gap-4 [overflow-wrap:anywhere]">
        <Card className="gradient-border min-w-0 hover:glow-emerald transition-shadow duration-300">
          <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2 max-sm:px-3 max-sm:pt-3">
            <CardTitle className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground sm:text-xs">Stability</CardTitle>
            <Zap className="hidden h-4 w-4 sm:block text-emerald-500" />
          </CardHeader>
          <CardContent className="max-sm:px-3 max-sm:pb-3">
            {traceHealth.isPending ? (
              <Skeleton className="h-8 w-16" />
            ) : (
              <>
                <div className={cn(
                  "text-xl sm:text-3xl font-semibold tabular-nums tracking-tight",
                  stabilityPct !== null && stabilityPct >= 90
                    ? "text-emerald-500"
                    : stabilityPct !== null && stabilityPct >= 70
                      ? "text-amber-500"
                      : "text-foreground",
                )}>
                  {stabilityPct !== null ? `${stabilityPct.toFixed(0)}%` : "—"}
                </div>
                <p className="text-[11px] sm:text-xs text-muted-foreground">no revision within 48h</p>
              </>
            )}
          </CardContent>
        </Card>

        <Card className="gradient-border min-w-0 hover:glow-primary transition-shadow duration-300">
          <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2 max-sm:px-3 max-sm:pt-3">
            <CardTitle className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground sm:text-xs">Citation Rate</CardTitle>
            <Quote className="hidden h-4 w-4 sm:block text-blue-500" />
          </CardHeader>
          <CardContent className="max-sm:px-3 max-sm:pb-3">
            {traceHealth.isPending ? (
              <Skeleton className="h-8 w-16" />
            ) : (
              <>
                <div className="text-xl sm:text-3xl font-semibold tabular-nums tracking-tight">
                  {citationPct !== null ? `${citationPct.toFixed(0)}%` : "—"}
                </div>
                <p className="text-[11px] sm:text-xs text-muted-foreground">cited as precedent</p>
              </>
            )}
          </CardContent>
        </Card>

        <Card className="gradient-border min-w-0 hover:glow-amber transition-shadow duration-300">
          <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2 max-sm:px-3 max-sm:pt-3">
            <CardTitle className="text-[11px] font-medium uppercase tracking-wide text-muted-foreground sm:text-xs">MTTR</CardTitle>
            <Clock className="hidden h-4 w-4 sm:block text-amber-500" />
          </CardHeader>
          <CardContent className="max-sm:px-3 max-sm:pb-3">
            {conflictAnalytics.isPending ? (
              <Skeleton className="h-8 w-16" />
            ) : (
              <>
                <div className="text-xl sm:text-3xl font-semibold tabular-nums tracking-tight">
                  {resolutionTime(mttrHours)}
                </div>
                <p className="text-[11px] sm:text-xs text-muted-foreground">mean time to resolve</p>
              </>
            )}
          </CardContent>
        </Card>
      </div>

      {/* ── Decision Types + Trace Quality ── */}
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
        <Card>
          <CardHeader>
            <CardTitle className="text-sm font-medium">Decision Types</CardTitle>
          </CardHeader>
          <CardContent>
            {!serverDecisionTypes && decisionsTrend.isPending ? (
              <Skeleton className="h-32 w-full" />
            ) : !serverDecisionTypes && decisionsTrend.isError ? (
              <p className="py-4 text-sm text-muted-foreground">Decision types unavailable</p>
            ) : (
              <DecisionTypeChart data={periodDecisionTypes} />
            )}
          </CardContent>
        </Card>

        <Card>
          <CardHeader>
            <CardTitle className="text-sm font-medium">Trace Quality Breakdown</CardTitle>
          </CardHeader>
          <CardContent>
            {health?.completeness == null && decisionsTrend.isPending ? (
              <Skeleton className="h-32 w-full" />
            ) : !health?.completeness && decisionsTrend.isError ? (
              <p className="py-4 text-sm text-muted-foreground">Trace quality unavailable</p>
            ) : periodTraceQuality.total === 0 ? (
              <p className="text-sm text-muted-foreground py-4 text-center">No data yet.</p>
            ) : (
              <div className="space-y-3">
                {[
                  {
                    label: "With reasoning",
                    value: periodTraceQuality.withReasoning,
                    total: periodTraceQuality.total,
                    color: "bg-gradient-to-r from-emerald-600 to-emerald-400",
                    glow: "shadow-emerald-500/30",
                  },
                  {
                    label: "With alternatives",
                    value: periodTraceQuality.withAlternatives,
                    total: periodTraceQuality.total,
                    color: "bg-gradient-to-r from-blue-600 to-blue-400",
                    glow: "shadow-blue-500/30",
                  },
                  {
                    label: "With evidence",
                    value: periodTraceQuality.withEvidence,
                    total: periodTraceQuality.evidenceTotal,
                    color: "bg-gradient-to-r from-purple-600 to-purple-400",
                    glow: "shadow-purple-500/30",
                  },
                ].map((item) => (
                  <div key={item.label} className="space-y-1.5">
                    <div className="flex flex-wrap justify-between gap-1 text-xs">
                      <span className="text-muted-foreground font-medium">{item.label}</span>
                      <span className="font-semibold tabular-nums">
                        {item.value.toLocaleString()}/{item.total.toLocaleString()} ({pct(item.value, item.total)})
                      </span>
                    </div>
                    <div className="h-2.5 rounded-full bg-muted overflow-hidden">
                      <div
                        className={cn(
                          "h-full rounded-full progress-fill-animated shadow-sm",
                          item.color,
                          item.glow,
                        )}
                        style={{
                          width: item.total > 0 ? `${(item.value / item.total) * 100}%` : "0%",
                        }}
                      />
                    </div>
                  </div>
                ))}
              </div>
            )}
          </CardContent>
        </Card>
      </div>

      {/* ── Completeness Trend + Decision Volume ── */}
      {decisionsTrend.data?.has_more && (
        <p className="text-xs text-muted-foreground">
          Completeness and volume trends cover the latest {decisionList.length} decisions in this period.
        </p>
      )}
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
        <Card>
          <CardHeader>
            <CardTitle className="text-sm font-medium">Completeness Trend</CardTitle>
          </CardHeader>
          <CardContent>
            {decisionsTrend.isPending ? (
              <Skeleton className="h-32 w-full" />
            ) : decisionsTrend.isError ? (
              <p className="py-4 text-sm text-muted-foreground">Trend unavailable</p>
            ) : dailyStats.length === 0 ? (
              <p className="text-sm text-muted-foreground py-4 text-center">No data yet.</p>
            ) : (
              <div className="space-y-4">
                <TrendChart
                  data={dailyStats.map((d) => ({
                    date: d.date,
                    value: Math.round(d.avgCompleteness * 100),
                  }))}
                  label="Avg completeness % by day"
                  suffix="%"
                />
                {dailyStats.length >= 2 && (
                  <div className="flex flex-wrap items-center gap-2 text-xs">
                    {dailyStats[dailyStats.length - 1]!.avgCompleteness === dailyStats[0]!.avgCompleteness
                      ? <span className="text-muted-foreground">Unchanged</span>
                      : dailyStats[dailyStats.length - 1]!.avgCompleteness >
                    dailyStats[0]!.avgCompleteness ? (
                      <>
                        <TrendingUp className="h-3 w-3 text-emerald-500" />
                        <span className="text-emerald-500">Improving</span>
                      </>
                    ) : (
                      <>
                        <TrendingDown className="h-3 w-3 text-amber-500" />
                        <span className="text-amber-500">Declining</span>
                      </>
                    )}
                    <span className="text-muted-foreground">
                      {dailyStats[0]!.date.slice(5)} to{" "}
                      {dailyStats[dailyStats.length - 1]!.date.slice(5)}
                    </span>
                  </div>
                )}
              </div>
            )}
          </CardContent>
        </Card>

        <Card>
          <CardHeader>
            <CardTitle className="text-sm font-medium">Decision Volume</CardTitle>
          </CardHeader>
          <CardContent>
            {decisionsTrend.isPending ? (
              <Skeleton className="h-32 w-full" />
            ) : decisionsTrend.isError ? (
              <p className="py-4 text-sm text-muted-foreground">Trend unavailable</p>
            ) : dailyStats.length === 0 ? (
              <p className="text-sm text-muted-foreground py-4 text-center">No data yet.</p>
            ) : (
              <TrendChart
                data={dailyStats.map((d) => ({
                  date: d.date,
                  value: d.count,
                }))}
                label="Decisions per day"
              />
            )}
          </CardContent>
        </Card>
      </div>

      {/* ── Conflict Trend + Severity ── */}
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
        <Card>
          <CardHeader>
            <CardTitle className="text-sm font-medium">Conflict Trend</CardTitle>
          </CardHeader>
          <CardContent>
            {conflictAnalytics.isPending ? (
              <Skeleton className="h-32 w-full" />
            ) : conflictAnalytics.isError ? (
              <p className="py-4 text-sm text-muted-foreground">Conflict analytics unavailable</p>
            ) : !analytics?.trend?.length ? (
              <p className="text-sm text-muted-foreground py-4 text-center">No conflict data yet.</p>
            ) : (
              <ConflictTrend data={analytics.trend} />
            )}
          </CardContent>
        </Card>

        <Card>
          <CardHeader>
            <CardTitle className="text-sm font-medium">Conflicts by Severity</CardTitle>
          </CardHeader>
          <CardContent>
            {conflictAnalytics.isPending ? (
              <Skeleton className="h-24 w-full" />
            ) : conflictAnalytics.isError ? (
              <p className="py-4 text-sm text-muted-foreground">Conflict analytics unavailable</p>
            ) : !analytics?.by_severity?.length ? (
              <p className="text-sm text-muted-foreground py-4 text-center">No conflicts detected.</p>
            ) : (
              <div className="space-y-3">
                <StackedBar
                  segments={analytics.by_severity.map((s) => ({
                    label: s.severity,
                    value: s.count,
                    color: severityColor(s.severity),
                  }))}
                />
                <div className="flex flex-wrap gap-3 text-xs">
                  {analytics.by_severity.map((s) => (
                    <span key={s.severity} className="flex items-center gap-1">
                      <span className={cn("inline-block h-2 w-2 rounded-full", severityColor(s.severity))} />
                      {s.severity}: {s.count}
                    </span>
                  ))}
                </div>
              </div>
            )}
          </CardContent>
        </Card>
      </div>


      <DashboardActivityCards
        analytics={analytics}
        conflictAnalyticsPending={conflictAnalytics.isPending}
        conflictAnalyticsError={conflictAnalytics.isError}
        serverAgentsPresent={Boolean(serverAgents)}
        decisionsTrendPending={decisionsTrend.isPending}
        decisionsTrendError={decisionsTrend.isError}
        periodAgentScorecard={periodAgentScorecard}
        recentDecisions={recent.data?.decisions}
        recentPending={recent.isPending}
        recentError={recent.isError}
      />
    </div>
  );
}
