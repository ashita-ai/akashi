import { Link } from "react-router";
import type {
  Decision,
  ConflictTrendPoint,
  DecisionTypeCount,
} from "@/types/api";
import { cn } from "@/lib/utils";

// ── Types & Constants ────────────────────────────────────────────────

export type Period = "7d" | "30d" | "90d";

export const PERIOD_DAYS: Record<Period, number> = { "7d": 7, "30d": 30, "90d": 90 };

export const healthStatusConfig: Record<string, { label: string; color: string; ring: string }> = {
  healthy: { label: "Healthy", color: "text-emerald-500", ring: "stroke-emerald-500" },
  needs_attention: { label: "Needs Attention", color: "text-amber-500", ring: "stroke-amber-500" },
  insufficient_data: { label: "No Data", color: "text-muted-foreground", ring: "stroke-muted-foreground" },
};

// ── Helpers ──────────────────────────────────────────────────────────

export function pct(n: number, total: number): string {
  if (total === 0) return "0%";
  return `${((n / total) * 100).toFixed(0)}%`;
}

export function severityColor(severity: string): string {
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

export function periodToTimeRange(period: Period): { from: string; to: string } {
  const to = new Date();
  const from = new Date(to);
  from.setDate(from.getDate() - PERIOD_DAYS[period]);
  return { from: from.toISOString(), to: to.toISOString() };
}

/** Group decisions by date (YYYY-MM-DD) and compute daily averages. */
export function buildDailyStats(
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
export function ProgressRing({ value, className }: { value: number; className?: string }) {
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

export function PeriodSelector({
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
export function StackedBar({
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
export function DailyValues({ rows }: { rows: Array<{ date: string; text: string }> }) {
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

export function resolutionTime(hours?: number | null) {
  if (hours == null) return "—";
  if (hours < 1 / 60) {
    const seconds = Math.round(hours * 3600);
    return seconds === 0 && hours > 0 ? "<1s" : `${seconds}s`;
  }
  if (hours < 1) return `${Math.round(hours * 60)}m`;
  return `${hours.toFixed(1)}h`;
}

/** Simple CSS-only bar chart for daily trends. */
export function TrendChart({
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
export function ConflictTrend({ data }: { data: ConflictTrendPoint[] }) {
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
export function DecisionTypeChart({ data }: { data: DecisionTypeCount[] }) {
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

export type ScorecardAgent = {
  agent_id: string;
  decision_count: number;
  last_decision_at: string | null;
  avg_confidence?: number;
};

/** Agent scorecard table. */
export function AgentScorecard({ agents }: { agents: ScorecardAgent[] }) {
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

