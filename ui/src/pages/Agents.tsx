import { useMemo, useState } from "react";
import { useQuery, useMutation, useQueryClient } from "@tanstack/react-query";
import { listAgentsWithStats, createAgent, deleteAgent, ApiError } from "@/lib/api";
import type { AgentWithStats } from "@/lib/api";
import type { AgentRole, CreateAgentRequest } from "@/types/api";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogTrigger,
} from "@/components/ui/dialog";
import { Skeleton } from "@/components/ui/skeleton";
import { formatDate, formatRelativeTime } from "@/lib/utils";
import { ArrowUpDown, ChevronDown, ChevronUp, Plus, Trash2 } from "lucide-react";
import { Link } from "react-router";

type SortField = "agent_id" | "name" | "role" | "decision_count" | "created_at" | "last_decision_at";
type SortDir = "asc" | "desc";

function SortIcon({ field, active, dir }: { field: string; active: string; dir: SortDir }) {
  if (field !== active) return <ArrowUpDown className="ml-1 h-3 w-3 opacity-40" />;
  return dir === "asc"
    ? <ChevronUp className="ml-1 h-3 w-3" />
    : <ChevronDown className="ml-1 h-3 w-3" />;
}

function compareAgents(a: AgentWithStats, b: AgentWithStats, field: SortField, dir: SortDir): number {
  let cmp = 0;
  switch (field) {
    case "agent_id":
      cmp = a.agent_id.localeCompare(b.agent_id);
      break;
    case "name":
      cmp = a.name.localeCompare(b.name);
      break;
    case "role":
      cmp = a.role.localeCompare(b.role);
      break;
    case "decision_count":
      cmp = (a.decision_count ?? 0) - (b.decision_count ?? 0);
      break;
    case "created_at":
      cmp = a.created_at.localeCompare(b.created_at);
      break;
    case "last_decision_at": {
      const aVal = a.last_decision_at ?? "";
      const bVal = b.last_decision_at ?? "";
      if (!aVal && !bVal) cmp = 0;
      else if (!aVal) cmp = -1;
      else if (!bVal) cmp = 1;
      else cmp = aVal.localeCompare(bVal);
      break;
    }
  }
  return dir === "asc" ? cmp : -cmp;
}

const roleColors: Record<AgentRole, "default" | "secondary" | "destructive" | "success" | "warning" | "outline"> = {
  platform_admin: "destructive",
  org_owner: "warning",
  admin: "default",
  agent: "secondary",
  reader: "outline",
};

const metadataKeys = ["model", "framework", "owner", "description"] as const;

function AgentDetails({ metadata }: { metadata: Record<string, unknown> | null }) {
  if (!metadata) return <span className="text-muted-foreground">{"\u2014"}</span>;

  const entries = metadataKeys
    .filter((k) => metadata[k] != null && String(metadata[k]).trim() !== "")
    .map((k) => ({ key: k, value: String(metadata[k]) }));

  if (entries.length === 0) return <span className="text-muted-foreground">{"\u2014"}</span>;

  return (
    <div className="flex flex-wrap gap-1">
      {entries.map(({ key, value }) => (
        <Badge key={key} variant="outline" className="text-xs font-normal">
          {key}: {value}
        </Badge>
      ))}
    </div>
  );
}

export default function Agents() {
  const queryClient = useQueryClient();
  const [createOpen, setCreateOpen] = useState(false);
  const [deleteTarget, setDeleteTarget] = useState<string | null>(null);
  const [formError, setFormError] = useState<string | null>(null);
  const [deleteError, setDeleteError] = useState<string | null>(null);
  const [selectedRole, setSelectedRole] = useState<AgentRole>("agent");
  const [sortField, setSortField] = useState<SortField>("created_at");
  const [sortDir, setSortDir] = useState<SortDir>("asc");

  function toggleSort(field: SortField) {
    if (sortField === field) {
      setSortDir((d) => (d === "asc" ? "desc" : "asc"));
    } else {
      setSortField(field);
      setSortDir("asc");
    }
  }

  const { data: agents, isPending, isError, error } = useQuery({
    queryKey: ["agents", "with-stats"],
    queryFn: listAgentsWithStats,
  });

  const createMutation = useMutation({
    mutationFn: createAgent,
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["agents"] });
      setCreateOpen(false);
      setFormError(null);
      setSelectedRole("agent");
    },
    onError: (err) => {
      setFormError(err instanceof ApiError ? err.message : "Failed to create agent");
    },
  });

  const deleteMutation = useMutation({
    mutationFn: deleteAgent,
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["agents"] });
      setDeleteTarget(null);
      setDeleteError(null);
    },
    onError: (err) => {
      setDeleteError(err instanceof ApiError ? err.message : "Failed to delete agent");
    },
  });

  const sortedAgents = useMemo(() => {
    if (!agents) return [];
    return [...agents].sort((a, b) => compareAgents(a, b, sortField, sortDir));
  }, [agents, sortField, sortDir]);

  function handleCreate(e: React.FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const form = new FormData(e.currentTarget);
    const metadata: Record<string, string> = {};
    for (const key of ["model", "framework", "owner", "description"] as const) {
      const val = (form.get(key) as string | null)?.trim();
      if (val) metadata[key] = val;
    }
    const req: CreateAgentRequest = {
      agent_id: form.get("agent_id") as string,
      name: form.get("name") as string,
      role: selectedRole,
      api_key: form.get("api_key") as string,
      ...(Object.keys(metadata).length > 0 ? { metadata } : {}),
    };
    setFormError(null);
    createMutation.mutate(req);
  }

  return (
    <div className="space-y-8 animate-page">
      <div className="page-header flex items-start justify-between gap-4">
        <div>
          <h1 className="text-2xl font-semibold">Agents</h1>
          <p className="mt-1 text-sm text-muted-foreground">Registered agents and their access grants</p>
        </div>
        <Dialog open={createOpen} onOpenChange={setCreateOpen}>
          <DialogTrigger asChild>
            <Button size="sm">
              <Plus className="h-4 w-4" />
              Create Agent
            </Button>
          </DialogTrigger>
          <DialogContent heading="Create Agent">
            <form onSubmit={handleCreate}>
              <DialogDescription>
                Register a new agent with API key credentials.
              </DialogDescription>
              <div className="space-y-4 py-4">
                <div className="space-y-2">
                  <Label htmlFor="agent_id">Agent ID</Label>
                  <Input id="agent_id" name="agent_id" required placeholder="build-agent" />
                </div>
                <div className="space-y-2">
                  <Label htmlFor="name">Name</Label>
                  <Input id="name" name="name" required placeholder="Build Agent" />
                </div>
                <div className="space-y-2">
                  <Label htmlFor="role">Role</Label>
                  <Select value={selectedRole} onValueChange={(value) => setSelectedRole(value as AgentRole)}>
                    <SelectTrigger id="role">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="reader">Reader</SelectItem>
                      <SelectItem value="agent">Agent</SelectItem>
                      <SelectItem value="admin">Admin</SelectItem>
                      <SelectItem value="org_owner">Org Owner</SelectItem>
                      <SelectItem value="platform_admin">Platform Admin</SelectItem>
                    </SelectContent>
                  </Select>
                  <input type="hidden" name="role" value={selectedRole} />
                </div>
                <div className="space-y-2">
                  <Label htmlFor="api_key">API Key</Label>
                  <Input
                    id="api_key"
                    name="api_key"
                    type="password"
                    required
                    placeholder="strong-secret-key"
                  />
                </div>
                <div className="border-t pt-3 mt-1">
                  <p className="text-xs text-muted-foreground mb-3">Optional metadata</p>
                  <div className="grid grid-cols-2 gap-3">
                    <div className="space-y-1">
                      <Label htmlFor="model" className="text-xs">Model</Label>
                      <Input id="model" name="model" placeholder="claude-opus-4-6" className="h-8 text-sm" />
                    </div>
                    <div className="space-y-1">
                      <Label htmlFor="framework" className="text-xs">Framework</Label>
                      <Input id="framework" name="framework" placeholder="LangGraph" className="h-8 text-sm" />
                    </div>
                    <div className="space-y-1">
                      <Label htmlFor="owner" className="text-xs">Owner</Label>
                      <Input id="owner" name="owner" placeholder="platform-team" className="h-8 text-sm" />
                    </div>
                    <div className="space-y-1">
                      <Label htmlFor="description" className="text-xs">Description</Label>
                      <Input id="description" name="description" placeholder="Reviews PRs" className="h-8 text-sm" />
                    </div>
                  </div>
                </div>
                {formError && (
                  <p className="text-sm text-destructive">{formError}</p>
                )}
              </div>
              <DialogFooter>
                <Button type="submit" disabled={createMutation.isPending}>
                  {createMutation.isPending ? "Creating\u2026" : "Create"}
                </Button>
              </DialogFooter>
            </form>
          </DialogContent>
        </Dialog>
      </div>

      {isPending ? (
        <div className="space-y-2">
          {Array.from({ length: 5 }).map((_, i) => (
            <Skeleton key={i} className="h-10 w-full" />
          ))}
        </div>
      ) : isError ? (
        <p role="alert" className="text-sm text-destructive py-8 text-center">
          {error instanceof ApiError ? error.message : "Failed to load agents."}
        </p>
      ) : !sortedAgents.length ? (
        <p className="text-sm text-muted-foreground py-8 text-center">
          No agents registered.
        </p>
      ) : (
        <Table>
          <TableHeader>
            <TableRow>
              {([
                ["agent_id", "Agent ID"],
                ["name", "Name"],
                ["role", "Role"],
              ] as const).map(([field, label]) => (
                <TableHead key={field}>
                  <button
                    type="button"
                    className="inline-flex items-center hover:text-foreground transition-colors"
                    onClick={() => toggleSort(field)}
                  >
                    {label}
                    <SortIcon field={field} active={sortField} dir={sortDir} />
                  </button>
                </TableHead>
              ))}
              <TableHead>Details</TableHead>
              {([
                ["decision_count", "Decisions"],
                ["created_at", "Created"],
                ["last_decision_at", "Last Active"],
              ] as const).map(([field, label]) => (
                <TableHead key={field}>
                  <button
                    type="button"
                    className="inline-flex items-center hover:text-foreground transition-colors"
                    onClick={() => toggleSort(field)}
                  >
                    {label}
                    <SortIcon field={field} active={sortField} dir={sortDir} />
                  </button>
                </TableHead>
              ))}
              <TableHead className="w-12" />
            </TableRow>
          </TableHeader>
          <TableBody>
            {sortedAgents.map((agent) => (
              <TableRow key={agent.id}>
                <TableCell className="font-mono text-sm">
                  <Link
                    to={`/decisions?agent=${encodeURIComponent(agent.agent_id)}`}
                    className="hover:underline"
                  >
                    {agent.agent_id}
                  </Link>
                </TableCell>
                <TableCell>
                  <Link
                    to={`/decisions?agent=${encodeURIComponent(agent.agent_id)}`}
                    className="hover:underline"
                  >
                    {agent.name}
                  </Link>
                </TableCell>
                <TableCell>
                  <Badge variant={roleColors[agent.role] ?? "secondary"}>
                    {agent.role}
                  </Badge>
                </TableCell>
                <TableCell>
                  <AgentDetails metadata={agent.metadata} />
                </TableCell>
                <TableCell className="text-sm text-muted-foreground tabular-nums">
                  {(agent as AgentWithStats).decision_count ?? 0}
                </TableCell>
                <TableCell className="text-sm text-muted-foreground" title={formatDate(agent.created_at)}>
                  {formatRelativeTime(agent.created_at)}
                </TableCell>
                <TableCell className="text-sm text-muted-foreground">
                  {(agent as AgentWithStats).last_decision_at
                    ? formatRelativeTime((agent as AgentWithStats).last_decision_at!)
                    : "\u2014"}
                </TableCell>
                <TableCell>
                  {agent.agent_id !== "admin" && (
                    <Dialog
                      open={deleteTarget === agent.agent_id}
                      onOpenChange={(open) => {
                        setDeleteTarget(open ? agent.agent_id : null);
                        if (!open) setDeleteError(null);
                      }}
                    >
                      <DialogTrigger asChild>
                        <Button variant="ghost" size="icon" aria-label={`Delete ${agent.agent_id}`}>
                          <Trash2 className="h-4 w-4 text-muted-foreground" />
                        </Button>
                      </DialogTrigger>
                      <DialogContent heading="Delete Agent">
                        <DialogDescription>
                          This will permanently delete agent{" "}
                          <strong>{agent.agent_id}</strong> and all
                          associated runs, events, and decisions. This
                          action cannot be undone.
                        </DialogDescription>
                        {deleteError && (
                          <p role="alert" className="text-sm text-destructive">
                            {deleteError}
                          </p>
                        )}
                        <DialogFooter>
                          <Button
                            variant="outline"
                            onClick={() => {
                              setDeleteTarget(null);
                              setDeleteError(null);
                            }}
                          >
                            Cancel
                          </Button>
                          <Button
                            variant="destructive"
                            disabled={deleteMutation.isPending}
                            onClick={() => {
                              setDeleteError(null);
                              deleteMutation.mutate(agent.agent_id);
                            }}
                          >
                            {deleteMutation.isPending
                              ? "Deleting\u2026"
                              : "Delete"}
                          </Button>
                        </DialogFooter>
                      </DialogContent>
                    </Dialog>
                  )}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      )}
    </div>
  );
}
