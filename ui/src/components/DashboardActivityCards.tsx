import { Link } from "react-router";
import { FileText, Users } from "lucide-react";
import { Badge, decisionTypeBadgeVariant } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { AgentScorecard, type ScorecardAgent } from "@/components/DashboardCharts";
import { cn, formatRelativeTime } from "@/lib/utils";
import type { ConflictAnalytics, Decision } from "@/types/api";

export function DashboardActivityCards({
  analytics,
  conflictAnalyticsPending,
  conflictAnalyticsError,
  serverAgentsPresent,
  decisionsTrendPending,
  decisionsTrendError,
  periodAgentScorecard,
  recentDecisions,
  recentPending,
  recentError,
}: {
  analytics?: ConflictAnalytics;
  conflictAnalyticsPending: boolean;
  conflictAnalyticsError: boolean;
  serverAgentsPresent: boolean;
  decisionsTrendPending: boolean;
  decisionsTrendError: boolean;
  periodAgentScorecard: ScorecardAgent[];
  recentDecisions?: Decision[];
  recentPending: boolean;
  recentError: boolean;
}) {
  return (
    <>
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
            {conflictAnalyticsPending ? (
              <Skeleton className="h-24 w-full" />
            ) : conflictAnalyticsError ? (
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
            {!serverAgentsPresent && decisionsTrendPending ? (
              <Skeleton className="h-32 w-full" />
            ) : !serverAgentsPresent && decisionsTrendError ? (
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
          {recentPending ? (
            <div className="space-y-3">
              {Array.from({ length: 5 }).map((_, i) => (
                <Skeleton key={i} className="h-12 w-full" />
              ))}
            </div>
          ) : recentError ? (
            <p className="text-sm text-muted-foreground">Recent decisions unavailable</p>
          ) : !recentDecisions?.length ? (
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
              {recentDecisions.map((d) => (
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
    </>
  );
}
