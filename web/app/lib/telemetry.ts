// Pure selectors aggregating live node/serving telemetry for the Fleet
// overview and node detail. Kept framework-free so unit tests exercise the
// exact math and thresholds the components render.
import type { Deployment, DeploymentGroup, Node, NodePayload, ServingPayload } from "~/lib/api";

export type TelemetryRange = "15m" | "1h" | "24h" | "7d";
export const TELEMETRY_RANGES: TelemetryRange[] = ["15m", "1h", "24h", "7d"];


/** A deployment still needs operator attention unless it is fully stopped. */
export function isCurrentDeployment(deployment: Deployment): boolean {
  return !(deployment.desired_state === "stopped" && deployment.observed_state === "stopped");
}

export type DeploymentTableRow =
  | { kind: "deployment"; deployment: Deployment }
  | { kind: "group"; group: DeploymentGroup; members: Deployment[] };

/**
 * Collapse group members into one row per group, placed where the group's
 * first listed member appears. Members come from the group view, in position
 * order. Deployments of groups that are not in `groups` stay ungrouped.
 */
export function groupDeploymentRows(deployments: Deployment[], groups: DeploymentGroup[]): DeploymentTableRow[] {
  const groupByMember = new Map<string, DeploymentGroup>();
  for (const group of groups) {
    for (const id of group.member_ids) groupByMember.set(id, group);
  }
  const rows: DeploymentTableRow[] = [];
  const placed = new Set<string>();
  for (const deployment of deployments) {
    const group = groupByMember.get(deployment.id);
    if (!group) {
      rows.push({ kind: "deployment", deployment });
      continue;
    }
    if (placed.has(group.id)) continue;
    placed.add(group.id);
    rows.push({ kind: "group", group, members: group.members });
  }
  return rows;
}

/** A row needs operator attention unless it (group: router and members) is fully stopped. */
export function isCurrentDeploymentRow(row: DeploymentTableRow): boolean {
  const states = row.kind === "group" ? row.group : row.deployment;
  return !(states.desired_state === "stopped" && states.observed_state === "stopped");
}

export interface RangePolicy {
  resolution: "5s" | "1m";
  windowMs: number;
  limit: number;
}

/** 15m/1h query 5s; 24h/7d query 1m; the 7d request uses limit 10080. */
export function rangePolicy(range: TelemetryRange): RangePolicy {
  switch (range) {
    case "15m":
      return { resolution: "5s", windowMs: 15 * 60_000, limit: 1000 };
    case "1h":
      return { resolution: "5s", windowMs: 60 * 60_000, limit: 2000 };
    case "24h":
      return { resolution: "1m", windowMs: 24 * 60 * 60_000, limit: 1440 };
    case "7d":
      return { resolution: "1m", windowMs: 7 * 24 * 60 * 60_000, limit: 10080 };
  }
}

/** Node is live when enrolled/online and its heartbeat is recent. */
export function isLiveNode(node: Node | undefined | null, now: number = Date.now()): boolean {
  if (!node || node.status !== "online") return false;
  const hb = Date.parse(node.last_heartbeat ?? "");
  if (Number.isNaN(hb)) return false;
  return now - hb < 30_000;
}

/** A sample is fresh only when at most 15s old AND the state is live. */
export function isFreshSample(tsSeconds: number, live: boolean, now: number = Date.now()): boolean {
  return live && tsSeconds > 0 && now - tsSeconds * 1000 <= 15_000;
}

export interface FilesystemAgg {
  mountPath: string;
  usedBytes: number;
  totalBytes: number;
  pct: number;
}

export interface AggregatedNodePayload {
  cpuUsage?: number;
  cpuCores?: number;
  memUsed?: number;
  memTotal?: number;
  gpuUtilMax?: number;
  swapUsed?: number;
  swapTotal?: number;
  swappiness?: number;
  gpuTempMax?: number;
  gpuMemUsed?: number;
  gpuMemTotal?: number;
  gpuPower?: number;
  gpuPowerLimit?: number;
  netRxRate?: number;
  netTxRate?: number;
  uptime?: number;
  filesystems: FilesystemAgg[];
}

/**
 * Aggregate a node payload deterministically: sums accelerator memory/power,
 * uses the maximum accelerator utilization and temperature, and uses the
 * aggregate host network rates.
 */
export function aggregateNodePayload(p: NodePayload | undefined): AggregatedNodePayload {
  const out: AggregatedNodePayload = { filesystems: [] };
  if (!p) return out;
  out.cpuUsage = p.cpu?.usage_percent;
  out.cpuCores = p.cpu?.cores;
  out.memUsed = p.memory?.used_bytes;
  out.memTotal = p.memory?.total_bytes;
  out.swapUsed = p.memory?.swap_used_bytes;
  out.swapTotal = p.memory?.swap_total_bytes;
  out.swappiness = p.memory?.swappiness;
  out.netRxRate = p.network?.rx_bytes_per_second;
  out.netTxRate = p.network?.tx_bytes_per_second;
  if (typeof p.uptime_seconds === "number") out.uptime = p.uptime_seconds;
  let maxUtil: number | undefined;
  let maxTemp: number | undefined;
  let sumMemUsed = 0;
  let sumMemTotal = 0;
  let sumPower = 0;
  let sumLimit = 0;
  for (const a of p.accelerators ?? []) {
    if (typeof a.utilization_percent === "number") {
      maxUtil = a.utilization_percent > (maxUtil ?? -1) ? a.utilization_percent : maxUtil;
    }
    if (typeof a.temperature_c === "number") {
      maxTemp = a.temperature_c > (maxTemp ?? -1) ? a.temperature_c : maxTemp;
    }
    sumMemUsed += a.memory_used_bytes ?? 0;
    sumMemTotal += a.memory_total_bytes ?? 0;
    sumPower += a.power_mw ?? 0;
    sumLimit += a.power_limit_mw ?? 0;
  }
  if (maxUtil !== undefined) out.gpuUtilMax = maxUtil;
  if (maxTemp !== undefined) out.gpuTempMax = maxTemp;
  out.gpuMemUsed = sumMemUsed;
  out.gpuMemTotal = sumMemTotal;
  out.gpuPower = sumPower;
  out.gpuPowerLimit = sumLimit;
  for (const fs of p.filesystems ?? []) {
    out.filesystems.push({
      mountPath: fs.mount_path ?? "",
      usedBytes: fs.used_bytes ?? 0,
      totalBytes: fs.total_bytes ?? 0,
      pct: (fs.total_bytes ?? 0) > 0 ? ((fs.used_bytes ?? 0) / (fs.total_bytes ?? 1)) * 100 : 0,
    });
  }
  out.filesystems.sort((a, b) => b.pct - a.pct);
  return out;
}

export type Tone = "ok" | "warn" | "fault";

/** Utilization/occupancy: warning above 60%, fault above 85%. */
export function utilizationTone(pct: number): Tone {
  if (pct > 85) return "fault";
  if (pct > 60) return "warn";
  return "ok";
}

/** Temperature: warning above 65°C, fault above 85°C. */
export function temperatureTone(c: number): Tone {
  if (c > 85) return "fault";
  if (c > 65) return "warn";
  return "ok";
}

/** Bytes-per-second rate tone: warning above 60% of 10 Gbps link, fault 85%. */
export function rateTone(rate: number): Tone {
  const pct = (rate / (10 * 1_000 * 1_000_000)) * 100;
  if (pct > 85) return "fault";
  if (pct > 60) return "warn";
  return "ok";
}

export interface DeploymentHost {
  deploymentId: string;
  nodeId: string;
  rank: number;
}

/** Expand every deployment placement into (deploymentId, nodeId, rank) rows. */
export function deploymentHosts(deployments: Deployment[]): DeploymentHost[] {
  const out: DeploymentHost[] = [];
  for (const d of deployments) {
    for (const pl of d.placements ?? []) {
      if (!pl.node_id) continue;
      out.push({ deploymentId: d.id, nodeId: pl.node_id, rank: pl.rank ?? 0 });
    }
  }
  return out;
}
export interface NodeDeploymentRow {
  deploymentId: string;
  recipeName?: string;
  recipeDigest?: string;
  engine?: string;
  endpointModel?: string;
  observedState?: string;
  desiredState?: string;
  rank: number;
  rankZero: boolean;
}
/**
 * Current deployments placed on a node, sorted with desired-running rank-zero
 * services first, then by recipe_name / id.
 */
export function deploymentsOnNode(deployments: Deployment[], nodeId: string): NodeDeploymentRow[] {
  const rows: NodeDeploymentRow[] = [];
  for (const d of deployments) {
    if (!isCurrentDeployment(d)) continue;
    for (const pl of d.placements ?? []) {
      if (pl.node_id !== nodeId) continue;
      rows.push({
        deploymentId: d.id,
        recipeName: d.recipe_name,
        recipeDigest: d.recipe_digest,
        engine: d.engine,
        endpointModel: d.endpoint?.model,
        observedState: d.observed_state,
        desiredState: d.desired_state,
        rank: pl.rank ?? 0,
        rankZero: (pl.rank ?? 0) === 0,
      });
    }
  }
  rows.sort((a, b) => {
    const aRankZero = a.rankZero && a.desiredState === "running" ? 0 : 1;
    const bRankZero = b.rankZero && b.desiredState === "running" ? 0 : 1;
    if (aRankZero !== bRankZero) return aRankZero - bRankZero;
    const an = a.recipeName ?? a.deploymentId;
    const bn = b.recipeName ?? b.deploymentId;
    if (an !== bn) return an < bn ? -1 : 1;
    return a.deploymentId < b.deploymentId ? -1 : 1;
  });
  return rows;
}

export type ServingCounter = "requests_running" | "requests_waiting" | "slots_active" | "slots_total" | "preemptions_total";

/** Recover omitempty zeros only for counters that the collector supports. */
export function reportedCount(p: ServingPayload, key: ServingCounter): number | null {
  if (!p.available) return null;
  if (p[key] != null) return p[key];
  // A collector reports running and waiting together, and waiting survives
  // JSON even at zero, so its presence means a zero running count is real.
  if (key === "requests_running" && p.requests_waiting != null) return 0;
  if (key === "requests_running" && ["vllm", "sglang", "llamacpp", "tensorfold"].includes(p.backend ?? "")) return 0;
  if (key === "preemptions_total" && p.backend === "vllm") return 0;
  if (key === "slots_active" && (["vllm", "sglang", "llamacpp"].includes(p.backend ?? "") || (p.slots_total ?? 0) > 0)) return 0;
  if (key === "slots_total" && p.backend === "llamacpp") return 0;
  return null;
}

export interface ServingPoint {
  ts: number;
  payload: ServingPayload;
}

export interface CombinedServingSample extends ServingPoint {
  /** Members whose sample contributed to this point. */
  reporting: number;
}

const SUMMED_COUNTERS: ServingCounter[] = ["requests_running", "requests_waiting", "slots_active", "slots_total", "preemptions_total"];

function finite(v: number | null | undefined): v is number {
  return v != null && Number.isFinite(v);
}

/** Sum only when every member reports the value; a partial sum would understate the group. */
function sumAll(values: (number | null | undefined)[]): number | undefined {
  let total = 0;
  for (const v of values) {
    if (!finite(v)) return undefined;
    total += v;
  }
  return total;
}

/** Mean over the members that report a ratio, weighted by their slot totals when all have slots. */
function slotWeightedMean(payloads: ServingPayload[], pick: (p: ServingPayload) => number | null | undefined): number | undefined {
  const rows = payloads.filter((p) => finite(pick(p)));
  if (rows.length === 0) return undefined;
  const weights = rows.map((p) => reportedCount(p, "slots_total") ?? 0);
  const weighted = weights.every((w) => w > 0);
  let total = 0;
  let weight = 0;
  rows.forEach((p, i) => {
    const w = weighted ? weights[i] : 1;
    total += (pick(p) as number) * w;
    weight += w;
  });
  return total / weight;
}

function extreme(payloads: ServingPayload[], pick: (p: ServingPayload) => number | null | undefined, fn: (...v: number[]) => number): number | undefined {
  const values = payloads.map(pick).filter(finite);
  return values.length ? fn(...values) : undefined;
}

/**
 * Combine simultaneous member payloads into one group payload. Throughputs
 * and counters are summed (only when every available member reports them);
 * cache/acceptance ratios are slot-weighted means, the busiest-stream ratio
 * and p95 latencies are the worst member, never sums of ratios. Unavailable
 * members contribute no values.
 */
export function combineServingPayloads(payloads: ServingPayload[]): ServingPayload {
  if (payloads.length === 1) return payloads[0];
  const up = payloads.filter((p) => p.available);
  if (up.length === 0) {
    const first = payloads[0];
    return { available: false, backend: first?.backend, error_code: first?.error_code, error: first?.error };
  }
  const backends = new Set(up.map((p) => p.backend));
  const out: ServingPayload = {
    available: true,
    backend: backends.size === 1 ? up[0].backend : undefined,
    model_id: up.find((p) => p.model_id)?.model_id,
    generation_tps: sumAll(up.map((p) => p.generation_tps)) ?? null,
    prefill_tps: sumAll(up.map((p) => p.prefill_tps)) ?? null,
    kv_cache_usage_ratio: slotWeightedMean(up, (p) => p.kv_cache_usage_ratio) ?? null,
    kv_cache_max_stream_usage_ratio: extreme(up, (p) => p.kv_cache_max_stream_usage_ratio, Math.max) ?? null,
    prefix_cache_hit_ratio: slotWeightedMean(up, (p) => p.prefix_cache_hit_ratio) ?? null,
    spec_acceptance_ratio: slotWeightedMean(up, (p) => p.spec_acceptance_ratio) ?? null,
    ttft_p95_seconds: extreme(up, (p) => p.ttft_p95_seconds, Math.max) ?? null,
    e2e_p95_seconds: extreme(up, (p) => p.e2e_p95_seconds, Math.max) ?? null,
    itl_p95_seconds: extreme(up, (p) => p.itl_p95_seconds, Math.max) ?? null,
    context_length: extreme(up, (p) => p.context_length || null, Math.min),
  };
  for (const key of SUMMED_COUNTERS) {
    const total = sumAll(up.map((p) => reportedCount(p, key)));
    if (total != null) out[key] = total;
  }
  return out;
}

/** Member samples farther apart than this many buckets are not simultaneous. */
const ALIGN_TOLERANCE_BUCKETS = 2;

/**
 * Combine member serving histories into one series aligned by time bucket.
 * A member is expected in every bucket within its own reporting span (padded
 * by the alignment tolerance); a bucket where an expected member has no
 * sample is dropped rather than filled with zeros. Outside its span a member
 * is not serving and contributes nothing. One member returns its own series.
 */
export function combineServingHistories(histories: ServingPoint[][], bucketSeconds: number): CombinedServingSample[] {
  if (histories.length === 1) return histories[0].map((s) => ({ ts: s.ts, payload: s.payload, reporting: 1 }));
  const pad = bucketSeconds * ALIGN_TOLERANCE_BUCKETS;
  const members = histories
    .filter((h) => h.length > 0)
    .map((h) => {
      const byBucket = new Map<number, ServingPayload>();
      let first = Infinity;
      let last = -Infinity;
      for (const s of h) {
        const b = Math.floor(s.ts / bucketSeconds) * bucketSeconds;
        byBucket.set(b, s.payload);
        first = Math.min(first, b);
        last = Math.max(last, b);
      }
      return { byBucket, from: first - pad, to: last + pad };
    });
  const buckets = [...new Set(members.flatMap((m) => [...m.byBucket.keys()]))].sort((a, b) => a - b);
  const out: CombinedServingSample[] = [];
  for (const b of buckets) {
    const payloads: ServingPayload[] = [];
    let complete = true;
    for (const m of members) {
      if (b < m.from || b > m.to) continue;
      const payload = m.byBucket.get(b);
      if (!payload) {
        complete = false;
        break;
      }
      payloads.push(payload);
    }
    if (complete) out.push({ ts: b, payload: combineServingPayloads(payloads), reporting: payloads.length });
  }
  return out;
}

/**
 * Combine members' latest samples. Samples older than the newest by more than
 * the alignment tolerance are left out (a stopped member's last report is not
 * current); the result carries the oldest contributing timestamp.
 */
export function combineLatestServing(samples: ServingPoint[], bucketSeconds = 5): CombinedServingSample | undefined {
  if (samples.length === 0) return undefined;
  if (samples.length === 1) return { ...samples[0], reporting: 1 };
  const newest = Math.max(...samples.map((s) => s.ts));
  const current = samples.filter((s) => s.ts >= newest - bucketSeconds * ALIGN_TOLERANCE_BUCKETS);
  return {
    ts: Math.min(...current.map((s) => s.ts)),
    payload: combineServingPayloads(current.map((s) => s.payload)),
    reporting: current.length,
  };
}
