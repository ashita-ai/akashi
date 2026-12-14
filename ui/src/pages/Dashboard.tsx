import { useQuery } from "@tanstack/react-query";
import { useEffect, useMemo, useRef, useState } from "react";
import {
  ApiError,
  getRecentDecisions,
  getTraceHealth,
  getConflictAnalytics,
  queryDecisions,
} from "@/lib/api";
import type {
  Decision,
  ConflictTrendPoint,
  DecisionTypeCount,
} from "@/types/api";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Badge, decisionTypeBadgeVariant } from "@/components/ui/badge";
import { Skeleton } from "@/components/ui/skeleton";
import { cn, formatRelativeTime } from "@/lib/utils";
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

// ── Types & Constants ────────────────────────────────────────────────

type Period = "7d" | "30d" | "90d";

const PERIOD_DAYS: Record<Period, number> = { "7d": 7, "30d": 30, "90d": 90 };

const healthStatusConfig: Record<string, { label: string; color: string; ring: string }> = {
  healthy: { label: "Healthy", color: "text-emerald-500", ring: "stroke-emerald-500" },
  needs_attention: { label: "Needs Attention", color: "text-amber-500", ring: "stroke-amber-500" },
  insufficient_data: { label: "No Data", color: "text-muted-foreground", ring: "stroke-muted-foreground" },
};

// ── Helpers ──────────────────────────────────────────────────────────

function pct(n: number, total: number): string {
  if (total === 0) return "0%";
  return `${((n / total) * 100).toFixed(0)}%`;
}

function severityColor(severity: string): string {
  switch (severity) {
    case "critical":
      return "bg-red-500";
    case "high":
      return "bg-amber-500";
    case "medium":
      return "bg-yellow-400";
    case "low":
      return "bg-emerald-500";
    default:
      return "bg-muted-foreground";
  }
}

function periodToTimeRange(period: Period): { from: string; to: string } {
  const to = new Date();
  const from = new Date(to);
  from.setDate(from.getDate() - PERIOD_DAYS[period]);
  return { from: from.toISOString(), to: to.toISOString() };
}

/** Group decisions by date (YYYY-MM-DD) and compute daily averages. */
function buildDailyStats(
  decisions: Decision[],
): { date: string; count: number; avgCompleteness: number }[] {
  const byDate: Record<string, { completeness: number[] }> = {};
  for (const d of decisions) {
    const date = d.created_at.slice(0, 10);
    if (!byDate[date]) byDate[date] = { completeness: [] };
    byDate[date].completeness.push(d.completeness_score);
  }
  return Object.entries(byDate)
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([date, vals]) => ({
      date,
      count: vals.completeness.length,
      avgCompleteness:
        vals.completeness.reduce((s, v) => s + v, 0) / vals.completeness.length,
    }));
}

// ── Sub-components ───────────────────────────────────────────────────

/** Tiny SVG ring that fills to a given percentage. */
function ProgressRing({ value, className }: { value: number; className?: string }) {
  const r = 16;
  const circumference = 2 * Math.PI * r;
  const offset = circumference * (1 - Math.min(Math.max(value, 0), 1));
  return (
    <svg viewBox="0 0 40 40" className={className} aria-hidden="true">
      <defs>
        <filter id="ring-glow">
          <feGaussianBlur stdDeviation="1.5" result="blur" />
          <feMerge>
            <feMergeNode in="blur" />
            <feMergeNode in="SourceGraphic" />
          </feMerge>
        </filter>
      </defs>
      <circle cx="20" cy="20" r={r} fill="none" strokeWidth="4" className="stroke-muted/40" />
      <circle
        cx="20"
        cy="20"
        r={r}
        fill="none"
        strokeWidth="4"
        strokeLinecap="round"
        strokeDasharray={circumference}
        strokeDashoffset={offset}
        className="transition-[stroke-dashoffset] duration-700 ease-out"
        transform="rotate(-90 20 20)"
        filter="url(#ring-glow)"
      />
    </svg>
  );
}

function PeriodSelector({
  value,
  onChange,
}: {
  value: Period;
  onChange: (p: Period) => void;
}) {
  const periods: Period[] = ["7d", "30d", "90d"];
  return (
    <div role="group" aria-label="Dashboard period" className="flex gap-1 rounded-md border p-0.5">
      {periods.map((p) => (
        <button
          key={p}
          aria-pressed={value === p}
          onClick={() => onChange(p)}
          className={cn(
            "rounded px-3 py-1 text-xs font-medium transition-all duration-200",
            p === value
              ? "bg-primary text-primary-foreground shadow-sm"
              : "text-muted-foreground hover:text-foreground hover:bg-accent",
          )}
        >
          {p}
        </button>
      ))}
    </div>
  );
}

/** Horizontal stacked bar, no external chart library. */
function StackedBar({
  segments,
}: {
  segments: { label: string; value: number; color: string }[];
}) {
  const total = segments.reduce((s, seg) => s + seg.value, 0);
  if (total === 0) return <div className="h-8 rounded bg-muted" />;
  return (
    <div className="flex h-8 overflow-hidden rounded-lg shadow-inner">
      {segments.map((seg) =>
        seg.value > 0 ? (
          <div
            key={seg.label}
            className={cn(
              "group/seg relative transition-all duration-500 hover:brightness-110 hover:saturate-150",
              seg.color,
            )}
            style={{ width: `${(seg.value / total) * 100}%` }}
          >
            <span className="absolute inset-0 flex items-center justify-center text-[10px] font-bold text-white opacity-0 group-hover/seg:opacity-100 transition-opacity drop-shadow-sm">
              {seg.value}
            </span>
          </div>
        ) : null,
      )}
    </div>
  );
}

/** Keep the numbers available on touch devices and to keyboard users. */
function DailyValues({ rows }: { rows: Array<{ date: string; text: string }> }) {
  const only = rows[0];
  if (rows.length === 1 && only) {
    return (
      <div className="space-y-1 rounded-md bg-muted/50 p-3">
        <p className="text-lg font-semibold tabular-nums">{only.text}</p>
        <p className="text-xs text-muted-foreground">{only.date} · One day of data</p>
      </div>
    );
  }
  return (
    <details className="text-xs">
      <summary className="cursor-pointer py-1 font-medium text-primary">Daily values</summary>
      <dl className="max-h-48 divide-y overflow-y-auto tabular-nums">
        {rows.map(row => (
          <div key={row.date} className="flex flex-wrap justify-between gap-2 py-2">
            <dt>{row.date}</dt><dd>{row.text}</dd>
          </div>
        ))}
      </dl>
    </details>
  );
}

function resolutionTime(hours?: number | null) {
  if (hours == null) return "—";
  if (hours < 1 / 60) {
    const seconds = Math.round(hours * 3600);
    return seconds === 0 && hours > 0 ? "<1s" : `${seconds}s`;
  }
  if (hours < 1) return `${Math.round(hours * 60)}m`;
  return `${hours.toFixed(1)}h`;
}

/** Simple CSS-only bar chart for daily trends. */
function TrendChart({
  data,
  label,
  suffix = "",
}: {
  data: { date: string; value: number }[];
  label: string;
  suffix?: string;
}) {
  const max = suffix === "%" ? 100 : Math.max(...data.map((d) => d.value), 1);
  const rows = data.map(({ date, value }) => ({
    date,
    text: suffix ? `${value}${suffix} complete` : `${value} decision${value === 1 ? "" : "s"}`,
  }));
  if (rows.length === 1) return <DailyValues rows={rows} />;
  return (
    <div className="space-y-1">
      <p className="text-xs font-medium text-muted-foreground">{label}</p>
      <div aria-hidden="true" className="flex items-end gap-[2px] h-24">
        {data.map((d) => (
          <div
            key={d.date}
            className="group/bar relative flex-1 rounded-t transition-all duration-300 bg-gradient-to-t from-primary/60 to-primary hover:from-primary hover:to-primary hover:shadow-[0_-4px_12px_-2px_hsl(var(--glow-blue)/0.4)]"
            style={{ height: `${Math.max((d.value / max) * 100, 2)}%` }}
          >
            <span className="absolute -top-6 left-1/2 -translate-x-1/2 rounded bg-foreground/90 px-1.5 py-0.5 text-[10px] font-semibold text-background opacity-0 group-hover/bar:opacity-100 transition-opacity pointer-events-none whitespace-nowrap shadow-md">
              {d.value}{suffix}
            </span>
          </div>
        ))}
      </div>
      {data.length > 1 && (
        <div className="flex justify-between text-[10px] text-muted-foreground">
          <span>{data[0]!.date.slice(5)}</span>
          <span>{data[data.length - 1]!.date.slice(5)}</span>
        </div>
      )}
      <DailyValues rows={rows} />
    </div>
  );
}

/** Dual-line conflict trend: detected vs resolved. */
function ConflictTrend({ data }: { data: ConflictTrendPoint[] }) {
  const rows = data.map(({ date, detected, resolved }) => ({
    date,
    text: `${detected} detected · ${resolved} resolved`,
  }));
  if (rows.length === 1) return <DailyValues rows={rows} />;
  if (data.length > 0 && data.every(d => d.detected === 0 && d.resolved === 0)) {
    return (
      <div className="rounded-md bg-muted/50 p-3 text-sm">
        <p>No detections or resolutions in these daily totals.</p>
        <p className="mt-1 text-xs text-muted-foreground">
          {data[0]!.date} to {data[data.length - 1]!.date}
        </p>
      </div>
    );
  }
  const max = Math.max(...data.flatMap((d) => [d.detected, d.resolved]), 1);
  return (
    <div className="space-y-1">
      <div className="flex items-center gap-4 text-xs text-muted-foreground">
        <span className="flex items-center gap-1">
          <span className="inline-block h-2.5 w-2.5 rounded-full bg-gradient-to-br from-red-400 to-red-600 shadow-sm shadow-red-500/30" />
          Detected
        </span>
        <span className="flex items-center gap-1">
          <span className="inline-block h-2.5 w-2.5 rounded-full bg-gradient-to-br from-emerald-400 to-emerald-600 shadow-sm shadow-emerald-500/30" />
          Resolved
        </span>
      </div>
      <div aria-hidden="true" className="flex items-end gap-[2px] h-24">
        {data.map((d) => (
          <div key={d.date} className="group/ct relative flex-1 flex flex-col gap-[1px] justify-end h-full">
            <div
              className="bg-gradient-to-t from-red-500/70 to-red-400 rounded-t transition-all duration-300 group-hover/ct:from-red-500 group-hover/ct:to-red-400 group-hover/ct:shadow-[0_-2px_8px_-1px_rgba(239,68,68,0.4)]"
              style={{
                height: `${Math.max((d.detected / max) * 50, d.detected > 0 ? 2 : 0)}%`,
              }}
            />
            <div
              className="bg-gradient-to-t from-emerald-500/70 to-emerald-400 rounded-t transition-all duration-300 group-hover/ct:from-emerald-500 group-hover/ct:to-emerald-400 group-hover/ct:shadow-[0_-2px_8px_-1px_rgba(16,185,129,0.4)]"
              style={{
                height: `${Math.max((d.resolved / max) * 50, d.resolved > 0 ? 2 : 0)}%`,
              }}
            />
            <span className="absolute -top-6 left-1/2 -translate-x-1/2 rounded bg-foreground/90 px-1.5 py-0.5 text-[10px] font-semibold text-background opacity-0 group-hover/ct:opacity-100 transition-opacity pointer-events-none whitespace-nowrap shadow-md">
              {d.detected}d / {d.resolved}r
            </span>
          </div>
        ))}
      </div>
      {data.length > 1 && (
        <div className="flex justify-between text-[10px] text-muted-foreground">
          <span>{data[0]!.date.slice(5)}</span>
          <span>{data[data.length - 1]!.date.slice(5)}</span>
        </div>
      )}
      <DailyValues rows={rows} />
    </div>
  );
}

/** Horizontal bar chart for decision type distribution. */
function DecisionTypeChart({ data }: { data: DecisionTypeCount[] }) {
  if (data.length === 0) {
    return (
      <p className="text-sm text-muted-foreground py-4 text-center">
        No data yet.
      </p>
    );
  }

  const max = data[0]!.count;
  const colors = [
    "from-blue-600 to-blue-400",
    "from-emerald-600 to-emerald-400",
    "from-purple-600 to-purple-400",
    "from-amber-600 to-amber-400",
    "from-rose-600 to-rose-400",
    "from-cyan-600 to-cyan-400",
    "from-indigo-600 to-indigo-400",
    "from-teal-600 to-teal-400",
  ];

  const visible = data.slice(0, 5);
  const overflow = data.length - visible.length;

  return (
    <div className="space-y-2">
      {visible.map((dt, i) => (
        <div key={dt.decision_type} className="space-y-1">
          <div className="flex flex-wrap justify-between gap-1 text-xs">
            <span className="text-muted-foreground font-medium truncate mr-2">
              {dt.decision_type}
            </span>
            <span className="font-semibold tabular-nums shrink-0">
              {dt.count.toLocaleString()}
            </span>
          </div>
          <div className="h-2 rounded-full bg-muted overflow-hidden">
            <div
              className={cn(
                "h-full rounded-full bg-gradient-to-r transition-all duration-500",
                colors[i % colors.length],
              )}
              style={{
                width: max > 0 ? `${(dt.count / max) * 100}%` : "0%",
              }}
            />
          </div>
        </div>
      ))}
      {overflow > 0 && (
        <p className="text-xs text-muted-foreground pt-1">
          +{overflow} more
        </p>
      )}
    </div>
  );
}

type ScorecardAgent = {
  agent_id: string;
  decision_count: number;
  last_decision_at: string | null;
  avg_confidence?: number;
};

/** Agent scorecard table. */
function AgentScorecard({ agents }: { agents: ScorecardAgent[] }) {
  const active = [...agents]
    .filter((a) => a.decision_count > 0)
    .sort((a, b) => b.decision_count - a.decision_count);
  const sorted = active.slice(0, 5);
  const overflow = active.length - sorted.length;
  const showConfidence = sorted.some((a) => a.avg_confidence != null);

  if (sorted.length === 0) {
    return (
      <p className="text-sm text-muted-foreground py-4 text-center">
        No agent activity yet.
      </p>
    );
  }

  return (
    <div className="overflow-x-auto">
      <table className="w-full text-sm max-sm:text-xs">
        <thead>
          <tr className="border-b text-left text-xs text-muted-foreground">
            <th className="pb-2 font-medium">Agent</th>
            <th className="pb-2 font-medium text-right">Decisions</th>
            {showConfidence && (
              <th className="pb-2 font-medium text-right">Avg Conf.</th>
            )}
            <th className="pb-2 font-medium text-right max-sm:hidden">Last Active</th>
          </tr>
        </thead>
        <tbody>
          {sorted.map((a) => (
            <tr key={a.agent_id} className="border-b border-border/50">
              <td className="py-2">
                <Link to={`/decisions?agent=${encodeURIComponent(a.agent_id)}`} className="font-mono text-xs text-primary hover:underline [overflow-wrap:anywhere]">
                  {a.agent_id}
                </Link>
              </td>
              <td className="py-2 text-right tabular-nums">
                {(a.decision_count ?? 0).toLocaleString()}
              </td>
              {showConfidence && (
                <td className="py-2 text-right text-xs text-muted-foreground tabular-nums">
                  {a.avg_confidence != null
                    ? `${(a.avg_confidence * 100).toFixed(0)}%`
                    : "-"}
                </td>
              )}
              <td className="py-2 text-right text-xs text-muted-foreground max-sm:hidden">
                {a.last_decision_at
                  ? new Date(a.last_decision_at).toLocaleDateString()
                  : "-"}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {overflow > 0 && (
        <p className="text-xs text-muted-foreground pt-2">
          +{overflow} more
        </p>
      )}
    </div>
  );
}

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

      {/* ── Agent Pairs + Scorecard ── */}
      <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
        <Card>
          <CardHeader>
            <CardTitle className="text-sm font-medium flex flex-wrap items-center gap-2">
              <Users className="h-4 w-4 text-muted-foreground" />
              Conflicting Agent Pairs
              <Link to="/conflicts" className="ml-auto text-xs text-primary hover:underline">Review queue →</Link>
            </CardTitle>
          </CardHeader>
          <CardContent>
            {conflictAnalytics.isPending ? (
              <Skeleton className="h-24 w-full" />
            ) : conflictAnalytics.isError ? (
              <p className="py-4 text-sm text-muted-foreground">Conflict analytics unavailable</p>
            ) : !analytics?.by_agent_pair?.length ? (
              <p className="text-sm text-muted-foreground py-4 text-center">No agent pair conflicts.</p>
            ) : (
              <div className="space-y-2">
                {[...analytics.by_agent_pair]
                  .sort((a, b) => b.count - a.count)
                  .slice(0, 5)
                  .map((pair) => (
                    <div
                      key={`${pair.agent_a}-${pair.agent_b}`}
                      className="flex flex-wrap items-center justify-between gap-2 rounded-lg border px-3 py-2.5 transition-all duration-200 hover:bg-accent/50 hover:shadow-sm"
                    >
                      <div className="flex min-w-0 flex-wrap items-center gap-2 [overflow-wrap:anywhere]">
                        <Badge variant="outline" className="font-mono text-xs">
                          {pair.agent_a}
                        </Badge>
                        <span className="text-xs text-muted-foreground">vs</span>
                        <Badge variant="outline" className="font-mono text-xs">
                          {pair.agent_b}
                        </Badge>
                      </div>
                      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
                        <span className={cn(pair.open > 0 ? "text-amber-500" : "text-muted-foreground")}>
                          {pair.open} open
                        </span>
                        <span className="text-emerald-500">{pair.resolved} resolved</span>
                        <span className="text-muted-foreground font-medium">{pair.count} total</span>
                      </div>
                    </div>
                  ))}
                {analytics.by_agent_pair.length > 5 && (
                  <p className="text-xs text-muted-foreground pt-1">
                    +{analytics.by_agent_pair.length - 5} more
                  </p>
                )}
              </div>
            )}
          </CardContent>
        </Card>

        <Card>
          <CardHeader>
            <CardTitle className="text-sm font-medium flex flex-wrap items-center gap-2">
              <Users className="h-4 w-4 text-muted-foreground" />
              Agent Scorecard
              <span className="text-xs font-normal text-muted-foreground">(top 5)</span>
            </CardTitle>
          </CardHeader>
          <CardContent>
            {!serverAgents && decisionsTrend.isPending ? (
              <Skeleton className="h-32 w-full" />
            ) : !serverAgents && decisionsTrend.isError ? (
              <p className="py-4 text-sm text-muted-foreground">Agent activity unavailable</p>
            ) : (
              <AgentScorecard agents={periodAgentScorecard} />
            )}
          </CardContent>
        </Card>
      </div>

      {/* ── Recent Decisions ── */}
      <Card>
        <CardHeader>
          <CardTitle className="text-xs font-medium uppercase tracking-wider text-muted-foreground">Recent Decisions</CardTitle>
        </CardHeader>
        <CardContent>
          {recent.isPending ? (
            <div className="space-y-3">
              {Array.from({ length: 5 }).map((_, i) => (
                <Skeleton key={i} className="h-12 w-full" />
              ))}
            </div>
          ) : recent.isError ? (
            <p className="text-sm text-muted-foreground">Recent decisions unavailable</p>
          ) : !recent.data?.decisions?.length ? (
            <div className="flex flex-col items-center py-14 text-center">
              <div className="relative mb-4">
                <div className="absolute inset-0 rounded-full bg-primary/10 blur-xl" />
                <FileText className="relative h-10 w-10 text-primary/30" />
              </div>
              <p className="text-sm font-medium text-muted-foreground">
                No decisions recorded yet.
              </p>
              <p className="text-xs text-muted-foreground/50 mt-1 max-w-[220px]">
                Call <code className="font-mono bg-muted px-1 rounded text-[11px]">akashi_trace</code> from any agent to start the audit trail.
              </p>
            </div>
          ) : (
            <div className="space-y-1.5">
              {recent.data.decisions.map((d) => (
                <Link
                  key={d.id}
                  to={`/decisions/${d.run_id}`}
                  state={{ decision: d.id }}
                  className="animate-list-item flex flex-wrap items-center gap-2 rounded-lg border border-border/60 p-3 text-sm transition-all duration-200 hover:bg-accent/50 hover:shadow-glow-sm hover:border-primary/20 [overflow-wrap:anywhere]"
                >
                  <Badge variant="outline" className="font-mono text-xs">{d.agent_id}</Badge>
                  <span className="order-last w-full text-foreground/90 sm:order-none sm:w-auto sm:min-w-0 sm:flex-1 sm:truncate">
                    {d.outcome}
                  </span>
                  <Badge variant={decisionTypeBadgeVariant(d.decision_type)} className="text-xs">{d.decision_type}</Badge>
                  <span className="ml-auto whitespace-nowrap text-xs tabular-nums text-muted-foreground">
                    {formatRelativeTime(d.created_at)}
                  </span>
                </Link>
              ))}
            </div>
          )}
        </CardContent>
      </Card>
    </div>
  );
}
