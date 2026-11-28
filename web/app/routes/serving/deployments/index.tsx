import { useState } from "react";
import { Link } from "react-router";
import { ChevronDown, ChevronRight, Radio } from "lucide-react";
import { Button } from "~/components/ui/button";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "~/components/ui/table";
import { useDeploymentGroups, useDeployments } from "~/lib/queries";
import { StatusDot } from "~/components/status-dot";
import { EmptyState } from "~/components/empty-state";
import { PlanDeploymentDialog } from "~/components/dialogs/plan-deployment-dialog";
import { RecipeUpdateButton } from "~/components/recipes/recipe-update-button";
import { endpointLabel, relativeTime, shortDigest } from "~/lib/format";
import {
  groupDeploymentRows,
  isCurrentDeployment,
  isCurrentDeploymentRow,
  type DeploymentTableRow,
} from "~/lib/telemetry";
import type { Deployment, DeploymentGroup } from "~/lib/api";

function EngineCell({ engine }: { engine?: string }) {
  return (
    <TableCell>
      {engine === "vllm" ? "vLLM" : engine === "sglang" ? "SGLang" : engine || "Not reported"}
    </TableCell>
  );
}

function DeploymentRow({ deployment, actionLabel, member }: { deployment: Deployment; actionLabel: string; member?: boolean }) {
  return (
    <TableRow className={member ? "bg-raised/30" : undefined}>
      <TableCell className={member ? "pl-9" : undefined}>
        <Link
          to={`/serving/deployments/${deployment.id}`}
          className="control font-medium hover:text-foreground"
        >
          {deployment.recipe_name ?? deployment.recipe_digest.slice(0, 12)}
        </Link>
      </TableCell>
      <TableCell>
        <span className="font-mono text-xs text-muted">
          {shortDigest(deployment.recipe_digest)}
        </span>
      </TableCell>
      <TableCell>{deployment.endpoint?.model || "Not reported"}</TableCell>
      <EngineCell engine={deployment.engine} />
      <TableCell className="font-mono text-xs text-primary">
        {deployment.endpoint ? endpointLabel(deployment.endpoint) : "—"}
      </TableCell>
      <TableCell>
        <StatusDot state={deployment.desired_state === "running" ? "online" : "stopped"} />
      </TableCell>
      <TableCell>
        <StatusDot
          state={deployment.observed_state}
          pulse={deployment.observed_state === "starting" || deployment.observed_state === "preparing"}
        />
      </TableCell>
      <TableCell className="font-mono text-[11px] text-faint">
        {deployment.created_at ? relativeTime(deployment.created_at) : "—"}
      </TableCell>
      <TableCell className="text-right">
        <div className="flex items-center justify-end gap-3">
          <RecipeUpdateButton recipeDigest={deployment.recipe_digest} />
          <Link
            to={`/serving/deployments/${deployment.id}`}
            className="control font-mono text-xs font-medium text-primary hover:text-foreground"
          >
            {actionLabel}
          </Link>
        </div>
      </TableCell>
    </TableRow>
  );
}

function GroupRows({ group, members, stopped }: { group: DeploymentGroup; members: Deployment[]; stopped: boolean }) {
  const [expanded, setExpanded] = useState(false);
  return (
    <>
      <TableRow>
        <TableCell>
          <div className="flex items-center gap-1.5">
            <button
              type="button"
              onClick={() => setExpanded((open) => !open)}
              aria-expanded={expanded}
              aria-label={`${expanded ? "Hide" : "Show"} members of ${group.name}`}
              className="rounded p-0.5 text-muted hover:bg-raised hover:text-foreground"
            >
              {expanded ? <ChevronDown aria-hidden className="size-3.5" /> : <ChevronRight aria-hidden className="size-3.5" />}
            </button>
            <Link to={`/serving/groups/${group.id}`} className="control font-medium hover:text-foreground">
              {group.name}
            </Link>
            <span className="font-mono text-[11px] text-faint">{members.length} replicas</span>
          </div>
        </TableCell>
        <TableCell>
          <span className="font-mono text-xs text-muted">{shortDigest(group.recipe_digest)}</span>
        </TableCell>
        <TableCell>{group.endpoint?.model || "Not reported"}</TableCell>
        <EngineCell engine={group.engine} />
        <TableCell className="font-mono text-xs text-primary">
          {group.endpoint ? endpointLabel(group.endpoint) : "—"}
        </TableCell>
        <TableCell>
          <StatusDot state={group.desired_state === "running" ? "online" : "stopped"} />
        </TableCell>
        <TableCell>
          <StatusDot state={group.observed_state} pulse={group.observed_state === "starting" || group.observed_state === "stopping"} />
        </TableCell>
        <TableCell className="font-mono text-[11px] text-faint">
          {group.created_at ? relativeTime(group.created_at) : "—"}
        </TableCell>
        <TableCell className="text-right">
          <Link
            to={`/serving/groups/${group.id}`}
            className="control font-mono text-xs font-medium text-primary hover:text-foreground"
          >
            {stopped ? "Start →" : "Manage →"}
          </Link>
        </TableCell>
      </TableRow>
      {expanded
        ? members.map((deployment) => (
            <DeploymentRow
              key={deployment.id}
              deployment={deployment}
              actionLabel={isCurrentDeployment(deployment) ? "Manage →" : "Start →"}
              member
            />
          ))
        : null}
    </>
  );
}

function DeploymentTable({ rows, stopped }: { rows: DeploymentTableRow[]; stopped: boolean }) {
  if (rows.length === 0) {
    return (
      <EmptyState
        className="m-3"
        title={stopped ? "No stopped deployments" : "No active deployments"}
        hint={
          stopped
            ? "Stopped deployment history remains here until you delete it."
            : "Launch an installed recipe to place a model on the fleet."
        }
      />
    );
  }

  return (
    <div className="overflow-x-auto">
      <Table>
        <TableHeader>
          <TableRow>
            <TableHead>Deployment</TableHead>
            <TableHead>Recipe</TableHead>
            <TableHead>Model</TableHead>
            <TableHead>Engine</TableHead>
            <TableHead>Endpoint</TableHead>
            <TableHead>Desired</TableHead>
            <TableHead>Observed</TableHead>
            <TableHead>Created</TableHead>
            <TableHead className="text-right">Action</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.map((row) =>
            row.kind === "group" ? (
              <GroupRows key={`group-${row.group.id}`} group={row.group} members={row.members} stopped={stopped} />
            ) : (
              <DeploymentRow
                key={row.deployment.id}
                deployment={row.deployment}
                actionLabel={stopped ? "Start →" : "Manage →"}
              />
            ),
          )}
        </TableBody>
      </Table>
    </div>
  );
}

export default function DeploymentsRoute() {
  const { data, isPending, isError, error, refetch } = useDeployments();
  const [planOpen, setPlanOpen] = useState(false);
  const deployments = data ?? [];
  const groupsQ = useDeploymentGroups({ enabled: deployments.some((deployment) => deployment.group_id) });
  const rows = groupDeploymentRows(deployments, groupsQ.data ?? []);
  const activeRows = rows.filter(isCurrentDeploymentRow);
  const stoppedRows = rows.filter((row) => !isCurrentDeploymentRow(row));

  const content = (stopped: boolean) => {
    if (isPending) {
      return <p className="px-3 py-8 text-center font-mono text-xs text-faint">loading deployments…</p>;
    }
    if (isError) {
      return stopped ? null : (
        <EmptyState
          className="m-3"
          title="Cannot load deployments"
          detail={error instanceof Error ? error.message : undefined}
          onRetry={() => void refetch()}
        />
      );
    }
    return (
      <DeploymentTable
        rows={stopped ? stoppedRows : activeRows}
        stopped={stopped}
      />
    );
  };

  return (
    <div className="grid gap-4">
      <section className="lmw-panel">
        <header className="lmw-panel-head">
          <h1 className="lmw-label">Active deployments</h1>
          <span className="font-mono text-[11px] text-faint">{activeRows.length} active</span>
          <Button size="sm" className="ml-auto" onClick={() => setPlanOpen(true)}>
            <Radio aria-hidden /> Launch deployment
          </Button>
        </header>
        {content(false)}
      </section>

      <section className="lmw-panel">
        <header className="lmw-panel-head">
          <h2 className="lmw-label">Stopped deployments</h2>
          <span className="font-mono text-[11px] text-faint">{stoppedRows.length} stopped</span>
        </header>
        {content(true)}
      </section>

      <PlanDeploymentDialog open={planOpen} onOpenChange={setPlanOpen} />
    </div>
  );
}
