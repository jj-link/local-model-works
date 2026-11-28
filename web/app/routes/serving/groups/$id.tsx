import { Link, useNavigate } from "react-router";
import { toast } from "sonner";
import { Play, Power, Trash2 } from "lucide-react";
import { useTailPathParam } from "~/lib/path-param";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "~/components/ui/table";
import {
  useDeploymentGroup,
  useStartDeploymentGroup,
  useStopDeploymentGroup,
  useDeleteDeploymentGroup,
} from "~/lib/queries";
import { StatusDot } from "~/components/status-dot";
import { EmptyState } from "~/components/empty-state";
import { CopyButton } from "~/components/copy-button";
import { ConfirmDialog } from "~/components/dialogs/confirm-dialog";
import { DeploymentLiveStats } from "~/components/fleet/deployment-monitor";
import { endpointLabel, endpointUrl, relativeTime, shortId } from "~/lib/format";

/** Replica group detail: router endpoint, lifecycle, members and combined telemetry. */
export default function DeploymentGroupDetailRoute() {
  const id = useTailPathParam();
  const navigate = useNavigate();
  const { data: g, isPending, isError, error, refetch } = useDeploymentGroup(id);
  const start = useStartDeploymentGroup();
  const stop = useStopDeploymentGroup();
  const del = useDeleteDeploymentGroup();

  if (isPending) {
    return <p className="py-10 text-center font-mono text-xs text-faint">loading deployment group…</p>;
  }
  if (isError) {
    return (
      <EmptyState
        title="Cannot load deployment group"
        detail={error instanceof Error ? error.message : undefined}
        onRetry={() => void refetch()}
      />
    );
  }
  if (!g) return null;

  const url = endpointUrl(g.endpoint);
  const retryStop = g.desired_state === "stopped" && g.observed_state !== "stopped";

  return (
    <div className="grid min-w-0 gap-4">
      <div className="lmw-panel">
        <header className="lmw-panel-head">
          <div className="flex items-center gap-2.5">
            <h1 className="lmw-label">deployment group</h1>
            <span className="font-mono text-sm text-foreground">{g.name}</span>
            <span className="font-mono text-[11px] text-faint">
              {g.recipe_name ?? shortId(g.recipe_digest)}
              {g.recipe_version ? `@${g.recipe_version}` : ""} · {g.members.length} replicas
            </span>
          </div>
          <div className="flex flex-wrap items-center gap-3">
            <div className="flex items-center gap-1.5">
              <span className="lmw-label">desired</span>
              <StatusDot state={g.desired_state === "running" ? "online" : "stopped"} label={g.desired_state} />
            </div>
            <div className="flex items-center gap-1.5">
              <span className="lmw-label">observed</span>
              <StatusDot state={g.observed_state} label={g.observed_state} pulse={g.observed_state === "starting" || g.observed_state === "stopping"} />
            </div>
          </div>
          <div className="ml-auto flex flex-wrap items-center gap-2">
            {g.desired_state === "stopped" && !retryStop ? (
              <ConfirmDialog
                title="Start deployment group"
                description={`Start ${g.name}? Stopped members are started as new runs, then the router is started on ${g.router.node_name ?? shortId(g.router.node_id)}:${g.router.port}.`}
                confirmLabel="start"
                onConfirm={async () => {
                  try {
                    const result = await start.mutateAsync(g.id);
                    toast.success("Deployment group starting", { description: `observed: ${result.observed_state}` });
                  } catch (cause) {
                    toast.error(cause instanceof Error ? cause.message : "start failed");
                    throw cause;
                  }
                }}
              >
                <span className="inline-flex items-center gap-1.5">
                  <Play aria-hidden /> Start
                </span>
              </ConfirmDialog>
            ) : null}
            {g.desired_state === "running" || retryStop ? (
              <ConfirmDialog
                title={retryStop ? "Retry stop" : "Stop deployment group"}
                description={`${retryStop ? "Retry stopping" : "Stop"} ${g.name}? The router stops first, then every member deployment is stopped.`}
                confirmLabel={retryStop ? "retry stop" : "stop"}
                tone="destructive"
                onConfirm={async () => {
                  try {
                    const result = await stop.mutateAsync(g.id);
                    toast.success(retryStop ? "Stop retried" : "Deployment group stopping", {
                      description: `observed: ${result.observed_state}`,
                    });
                  } catch (cause) {
                    toast.error(cause instanceof Error ? cause.message : "stop failed");
                    throw cause;
                  }
                }}
              >
                <span className="inline-flex items-center gap-1.5">
                  <Power aria-hidden /> {retryStop ? "Retry stop" : "Stop"}
                </span>
              </ConfirmDialog>
            ) : null}
            <ConfirmDialog
              title="Delete deployment group"
              description={`Delete ${g.name}? The router is stopped and removed and its port is released. The ${g.members.length} member deployments are kept, in their current state, and appear as separate deployments again.`}
              confirmLabel="delete group"
              tone="destructive"
              onConfirm={async () => {
                try {
                  await del.mutateAsync(g.id);
                  toast.success("Deployment group deleted", { description: "Member deployments were kept." });
                  navigate("/serving/deployments");
                } catch (cause) {
                  toast.error(cause instanceof Error ? cause.message : "delete failed");
                  throw cause;
                }
              }}
            >
              <span className="inline-flex items-center gap-1.5">
                <Trash2 aria-hidden /> Delete
              </span>
            </ConfirmDialog>
          </div>
        </header>

        <div className="grid gap-4 p-3 md:grid-cols-2">
          <div className="min-w-0">
            <p className="lmw-label mb-2">endpoint</p>
            {g.endpoint?.host && g.endpoint.port ? (
              <div className="grid gap-2 font-mono text-xs">
                <div className="flex min-w-0 items-center gap-2 rounded border border-hairline bg-raised/40 px-2 py-1.5">
                  <span className="min-w-0 truncate text-accent" title={url}>{url}</span>
                  <CopyButton value={url} label="copy url" className="ml-auto" />
                </div>
                {g.endpoint.model ? (
                  <p className="text-muted">
                    model <span className="text-foreground">{g.endpoint.model}</span>
                  </p>
                ) : null}
              </div>
            ) : (
              <p className="font-mono text-xs text-faint">no endpoint reported</p>
            )}
          </div>
          <div className="min-w-0">
            <p className="lmw-label mb-2">router</p>
            <div className="grid gap-1 font-mono text-xs text-muted">
              <p>
                node{" "}
                <Link to={`/fleet/nodes/${g.router.node_id}`} className="control text-foreground hover:text-primary">
                  {g.router.node_name ?? shortId(g.router.node_id)}
                </Link>{" "}
                · port <span className="text-foreground">{g.router.port}</span>
                {" "}· capacity <span className="text-foreground">{g.router.capacity_per_member}</span> per member
              </p>
              <p className="flex items-center gap-1.5">
                state <StatusDot state={g.router.state} label={g.router.state} pulse={g.router.state === "starting"} />
              </p>
              {g.router.diagnostic ? (
                <p className={g.router.state === "failed" ? "whitespace-pre-wrap text-fault" : "whitespace-pre-wrap"}>
                  {g.router.diagnostic}
                </p>
              ) : null}
            </div>
          </div>
        </div>
      </div>

      <DeploymentLiveStats
        deploymentIds={g.member_ids}
        label={`${g.name} · combined`}
        href={`/serving/groups/${g.id}`}
        observedState={g.observed_state}
      />

      <section className="lmw-panel min-w-0">
        <header className="lmw-panel-head">
          <h2 className="lmw-label">members</h2>
        </header>
        <div className="overflow-x-auto">
          <Table aria-label="Group members">
            <TableHeader>
              <TableRow>
                <TableHead>Deployment</TableHead>
                <TableHead>Head node</TableHead>
                <TableHead>Endpoint</TableHead>
                <TableHead>Desired</TableHead>
                <TableHead>Observed</TableHead>
                <TableHead>Updated</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {g.members.map((d) => {
                const head = d.placements?.find((p) => p.rank === 0);
                return (
                  <TableRow key={d.id}>
                    <TableCell>
                      <Link to={`/serving/deployments/${d.id}`} className="control font-medium hover:text-foreground">
                        {d.recipe_name ?? shortId(d.recipe_digest)}
                      </Link>
                      <span className="ml-2 font-mono text-[11px] text-faint">{shortId(d.id)}</span>
                    </TableCell>
                    <TableCell className="font-mono text-xs text-muted">
                      {head ? head.node_name ?? shortId(head.node_id) : "—"}
                    </TableCell>
                    <TableCell className="font-mono text-xs text-primary">
                      {d.endpoint ? endpointLabel(d.endpoint) : "—"}
                    </TableCell>
                    <TableCell>
                      <StatusDot state={d.desired_state === "running" ? "online" : "stopped"} />
                    </TableCell>
                    <TableCell>
                      <StatusDot
                        state={d.observed_state}
                        pulse={d.observed_state === "starting" || d.observed_state === "preparing"}
                      />
                    </TableCell>
                    <TableCell className="font-mono text-[11px] text-faint">
                      {d.updated_at ? relativeTime(d.updated_at) : "—"}
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </div>
      </section>
    </div>
  );
}
