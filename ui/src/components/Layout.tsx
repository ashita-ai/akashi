import { NavLink, Outlet, useLocation } from "react-router";
import { useAuth } from "@/lib/auth";
import { useSSE, type SSEStatus } from "@/lib/sse";
import { useTheme } from "@/lib/theme";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { AkashiBrand, AkashiLogo } from "@/components/AkashiLogo";
import {
  LayoutDashboard,
  CalendarDays,
  FileText,
  Users,
  AlertTriangle,
  Search,
  Download,
  Shield,
  LogOut,
  Menu,
  Moon,
  Sun,
  X,
} from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { cn } from "@/lib/utils";

function ConnectionDot({ status }: { status: SSEStatus }) {
  const colors: Record<SSEStatus, string> = {
    connected: "bg-emerald-500 shadow-[0_0_8px_2px] shadow-emerald-500/50 animate-pulse-glow text-emerald-500",
    connecting: "bg-amber-500 animate-pulse",
    disconnected: "bg-red-500",
  };
  const labels: Record<SSEStatus, string> = {
    connected: "Live",
    connecting: "Connecting",
    disconnected: "Offline",
  };
  return (
    <span className="flex items-center gap-2 text-[11px] font-medium text-muted-foreground uppercase tracking-wider">
      <span className={cn("h-1.5 w-1.5 rounded-full", colors[status])} />
      {labels[status]}
    </span>
  );
}

const navItems = [
  { to: "/", label: "Dashboard", icon: LayoutDashboard },
  { to: "/changes", label: "Changes", icon: CalendarDays },
  { to: "/decisions", label: "Decisions", icon: FileText },
  { to: "/agents", label: "Agents", icon: Users },
  { to: "/conflicts", label: "Conflicts", icon: AlertTriangle },
  { to: "/search", label: "Search", icon: Search },
  { to: "/export", label: "Export", icon: Download },
  { to: "/grants", label: "Grants", icon: Shield },
];

// This bookmark lives only as long as this authenticated layout. Both
// browser Back and in-app links can return via a run or a conflict detail.
export interface QueuePosition {
  search: string;
  groupId: string;
  groupIndex: number;
  linkId: string;
  expanded: boolean;
}

export default function Layout() {
  const queuePosition = useRef<QueuePosition | null>(null);
  const changePosition = useRef<{ search: string; id: string } | null>(null);
  const { pathname, state } = useLocation();
  useEffect(() => {
    if (pathname !== "/changes" && typeof state?.changes !== "string") {
      changePosition.current = null;
    }
    if (pathname !== "/conflicts" && typeof state?.queue !== "string") {
      queuePosition.current = null;
    }
  }, [pathname, state]);
  const { agentId, token, logout } = useAuth();
  const sseStatus = useSSE(token, logout);
  const { theme, toggle: toggleTheme } = useTheme();
  const [sidebarOpen, setSidebarOpen] = useState(false);
  const menuButton = useRef<HTMLButtonElement>(null);
  const closeButton = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!sidebarOpen) return;
    closeButton.current?.focus();
    const desktop = window.matchMedia("(min-width: 1024px)");
    const close = () => setSidebarOpen(false);
    desktop.addEventListener("change", close);
    return () => {
      desktop.removeEventListener("change", close);
      menuButton.current?.focus();
    };
  }, [sidebarOpen]);

  return (
    <div className="flex h-screen overflow-hidden">
      {/* Mobile overlay */}
      {sidebarOpen && (
        <div
          className="fixed inset-0 z-40 bg-black/60 backdrop-blur-sm lg:hidden"
          onClick={() => setSidebarOpen(false)}
          aria-hidden="true"
        />
      )}

      {/* Sidebar */}
      <aside
        id="sidebar"
        onKeyDown={event => {
          if (event.key === "Escape") setSidebarOpen(false);
        }}
        className={cn(
          "fixed inset-y-0 left-0 z-50 flex w-60 flex-col border-r bg-[hsl(var(--sidebar))] transition-transform lg:static lg:translate-x-0",
          sidebarOpen ? "translate-x-0" : "invisible -translate-x-full lg:visible",
        )}
      >
        {/* Brand header */}
        <div className="sidebar-brand-glow relative flex h-14 items-center justify-between border-b px-5">
          <AkashiBrand />
          <button
            className="lg:hidden text-muted-foreground hover:text-foreground transition-colors"
            onClick={() => setSidebarOpen(false)}
            ref={closeButton}
            aria-label="Close sidebar"
          >
            <X className="h-5 w-5" />
          </button>
        </div>

        {/* Navigation */}
        <nav className="flex-1 space-y-0.5 overflow-y-auto px-3 py-4" aria-label="Main navigation">
          {navItems.map(({ to, label, icon: Icon }) => (
            <NavLink
              key={to}
              to={to}
              end={to === "/"}
              onClick={() => setSidebarOpen(false)}
              className={({ isActive }) =>
                cn(
                  "group relative flex items-center gap-3 rounded-lg px-3 py-2 text-[13px] font-medium transition-all duration-200",
                  isActive
                    ? "bg-primary/[0.10] text-primary shadow-[inset_0_0_20px_-6px_hsl(var(--glow-blue)/0.20)]"
                    : "text-muted-foreground hover:bg-accent hover:text-foreground",
                )
              }
            >
              {({ isActive }) => (
                <>
                  {isActive && (
                    <span className="absolute left-0 inset-y-1.5 w-[3px] rounded-r-full bg-gradient-to-b from-primary via-primary/80 to-purple-500/60 shadow-[0_0_6px_0_hsl(var(--glow-blue)/0.6)]" />
                  )}
                  <Icon className={cn("h-4 w-4 shrink-0 transition-all duration-200", isActive && "drop-shadow-[0_0_4px_hsl(var(--glow-blue)/0.5)]")} />
                  {label}
                </>
              )}
            </NavLink>
          ))}
        </nav>

        {/* Footer */}
        <div className="border-t border-t-border/50 px-4 py-3 space-y-3">
          <div className="flex items-center justify-between">
            <ConnectionDot status={sseStatus} />
            <Button
              variant="ghost"
              size="icon"
              className="h-7 w-7 text-muted-foreground hover:text-foreground"
              onClick={toggleTheme}
              aria-label={theme === "dark" ? "Switch to light mode" : "Switch to dark mode"}
            >
              {theme === "dark" ? <Sun className="h-3.5 w-3.5" /> : <Moon className="h-3.5 w-3.5" />}
            </Button>
          </div>
          <div className="flex items-center justify-between">
            <Badge variant="outline" className="text-[11px] font-mono px-2 py-0.5">
              {agentId}
            </Badge>
            <Button
              variant="ghost"
              size="icon"
              className="h-7 w-7 text-muted-foreground hover:text-foreground"
              onClick={logout}
              aria-label="Logout"
            >
              <LogOut className="h-3.5 w-3.5" />
            </Button>
          </div>
        </div>
      </aside>

      {/* Main content */}
      <div inert={sidebarOpen} className="flex flex-1 flex-col overflow-hidden bg-atmosphere">
        <header className="flex h-14 items-center gap-4 border-b px-4 lg:hidden">
          <button ref={menuButton} aria-expanded={sidebarOpen} aria-controls="sidebar" onClick={() => setSidebarOpen(true)} aria-label="Open sidebar">
            <Menu className="h-5 w-5" />
          </button>
          <AkashiLogo className="h-6 w-6" />
          <span className="text-lg font-semibold tracking-tight">Akashi</span>
        </header>
        <main className="flex-1 overflow-y-auto p-4 sm:p-6 lg:p-8">
          <div className="mx-auto w-full max-w-[1600px]">
            <Outlet context={{ queuePosition, changePosition }} />
          </div>
        </main>
      </div>
    </div>
  );
}
