import { describe, expect, it } from "vitest";
import {
  rangePolicy,
  isLiveNode,
  isFreshSample,
  aggregateNodePayload,
  utilizationTone,
  temperatureTone,
  deploymentsOnNode,
  isCurrentDeployment,
  isCurrentDeploymentRow,
  groupDeploymentRows,
  combineServingHistories,
  combineLatestServing,
  combineServingPayloads,
  type ServingPoint,
} from "~/lib/telemetry";
import type { Deployment, DeploymentGroup, Node, NodePayload, ServingPayload } from "~/lib/api";

const NOW = 1_800_000_000_000;

function node(over: Partial<Node> = {}): Node {
  return {
    id: "n1",
    status: "online",
    display_name: "n1",
    created_at: new Date(NOW).toISOString(),
    last_heartbeat: new Date(NOW).toISOString(),
    inventory: { hostname: "h", os: "linux", arch: "x86_64", docker: { ok: true, version: "v" }, accelerators: [] },
    ...over,
  };
}

describe("rangePolicy", () => {
  it("maps UI ranges to resolution and 7d uses limit 10080", () => {
    expect(rangePolicy("15m")).toEqual({ resolution: "5s", windowMs: 900_000, limit: 1000 });
    expect(rangePolicy("1h").resolution).toBe("5s");
    expect(rangePolicy("24h").resolution).toBe("1m");
    expect(rangePolicy("7d")).toMatchObject({ resolution: "1m", limit: 10080 });
  });
});

describe("freshness", () => {
  it("requires online state and a recent timestamp", () => {
    expect(isLiveNode(node(), NOW)).toBe(true);
    expect(isLiveNode(node({ status: "offline" }), NOW)).toBe(false);
    expect(isLiveNode(node({ last_heartbeat: new Date(NOW - 120_000).toISOString() }), NOW)).toBe(false);
    expect(isFreshSample(Math.floor(NOW / 1000) - 5, true, NOW)).toBe(true);
    expect(isFreshSample(Math.floor(NOW / 1000) - 20, true, NOW)).toBe(false);
    expect(isFreshSample(Math.floor(NOW / 1000), false, NOW)).toBe(false);
  });
});

describe("aggregateNodePayload", () => {
  it("sums memory/power and takes max utilization/temperature across GPUs", () => {
    const p: NodePayload = {
      cpu: { usage_percent: 12 },
      network: { rx_bytes_per_second: 500, tx_bytes_per_second: 300 },
      accelerators: [
        { index: 0, utilization_percent: 40, memory_used_bytes: 100, memory_total_bytes: 1000, temperature_c: 50, power_mw: 10, power_limit_mw: 100 },
        { index: 1, utilization_percent: 70, memory_used_bytes: 200, memory_total_bytes: 1000, temperature_c: 80, power_mw: 20, power_limit_mw: 100 },
      ],
    };
    const agg = aggregateNodePayload(p);
    expect(agg.gpuUtilMax).toBe(70);
    expect(agg.gpuTempMax).toBe(80);
    expect(agg.gpuMemUsed).toBe(300);
    expect(agg.gpuMemTotal).toBe(2000);
    expect(agg.gpuPower).toBe(30);
    expect(agg.gpuPowerLimit).toBe(200);
    expect(agg.cpuUsage).toBe(12);
    expect(agg.netRxRate).toBe(500);
  });

  it("renders unavailable for missing capacity, zero for valid zeroes", () => {
    const agg = aggregateNodePayload({ cpu: { usage_percent: 0 }, accelerators: [{ index: 0, utilization_percent: 0, memory_used_bytes: 0, memory_total_bytes: 0 }] });
    expect(agg.gpuMemTotal).toBe(0);
    expect(agg.cpuUsage).toBe(0);
    expect(agg.memTotal).toBeUndefined();
  });
});

describe("thresholds", () => {
  it("utilization warns above 60 and faults above 85", () => {
    expect(utilizationTone(50)).toBe("ok");
    expect(utilizationTone(61)).toBe("warn");
    expect(utilizationTone(90)).toBe("fault");
  });
  it("temperature warns above 65 and faults above 85", () => {
    expect(temperatureTone(60)).toBe("ok");
    expect(temperatureTone(70)).toBe("warn");
    expect(temperatureTone(90)).toBe("fault");
  });
});

describe("isCurrentDeployment", () => {
  it("keeps every lifecycle state active except fully stopped history", () => {
    expect(isCurrentDeployment({ desired_state: "running", observed_state: "failed" } as Deployment)).toBe(true);
    expect(isCurrentDeployment({ desired_state: "stopped", observed_state: "stopping" } as Deployment)).toBe(true);
    expect(isCurrentDeployment({ desired_state: "stopped", observed_state: "unknown" } as Deployment)).toBe(true);
    expect(isCurrentDeployment({ desired_state: "stopped", observed_state: "stopped" } as Deployment)).toBe(false);
  });
});

describe("deploymentsOnNode", () => {
  const deps: Deployment[] = [
    { id: "d-worker", desired_state: "running", placements: [{ node_id: "node-a", rank: 1 }] } as Deployment,
    { id: "d-zero", desired_state: "running", placements: [{ node_id: "node-a", rank: 0 }] } as Deployment,
    { id: "d-stopped", desired_state: "stopped", observed_state: "stopped", placements: [{ node_id: "node-a", rank: 0 }] } as Deployment,
    { id: "d-other", desired_state: "running", placements: [{ node_id: "node-b", rank: 0 }] } as Deployment,
  ];
  it("keeps only current placements on the target node", () => {
    const rows = deploymentsOnNode(deps, "node-a");
    const ids = rows.map((r) => r.deploymentId);
    expect(ids.sort()).toEqual(["d-worker", "d-zero"].sort());
  });
  it("sorts desired-running rank-zero services first", () => {
    const rows = deploymentsOnNode(deps, "node-a");
    expect(rows[0].deploymentId).toBe("d-zero");
    expect(rows[0].rankZero).toBe(true);
  });
  it("projects recipe digest, engine, and endpoint model joins", () => {
    const joined: Deployment = {
      id: "d-join",
      recipe_digest: "sha256:recipe-join",
      recipe_name: "Join Recipe",
      engine: "vllm",
      desired_state: "running",
      placements: [{ node_id: "node-a", rank: 0 }],
      endpoint: { host: "h", port: 1, model: "Join Model" },
    } as unknown as Deployment;
    const [row] = deploymentsOnNode([joined], "node-a");
    expect(row.deploymentId).toBe("d-join");
    expect(row.recipeName).toBe("Join Recipe");
    expect(row.recipeDigest).toBe("sha256:recipe-join");
    expect(row.engine).toBe("vllm");
    expect(row.endpointModel).toBe("Join Model");
  });
});

describe("groupDeploymentRows", () => {
  const dep = (id: string, over: Partial<Deployment> = {}) =>
    ({ id, recipe_digest: "sha256:r", desired_state: "running", observed_state: "healthy", ...over }) as Deployment;
  const a = dep("a", { group_id: "g1" });
  const b = dep("b", { group_id: "g1" });
  const solo = dep("solo");
  const stopped = dep("old", { desired_state: "stopped", observed_state: "stopped" });
  const group = {
    id: "g1",
    name: "glm",
    member_ids: ["b", "a"],
    members: [b, a],
    desired_state: "running",
    observed_state: "degraded",
  } as unknown as DeploymentGroup;

  it("collapses members into one group row at the first member's position", () => {
    const rows = groupDeploymentRows([solo, a, stopped, b], [group]);
    expect(rows.map((r) => (r.kind === "group" ? `group:${r.group.id}` : r.deployment.id))).toEqual(["solo", "group:g1", "old"]);
    const groupRow = rows[1];
    expect(groupRow.kind === "group" && groupRow.members.map((m) => m.id)).toEqual(["b", "a"]);
  });

  it("leaves ungrouped deployments unchanged", () => {
    const rows = groupDeploymentRows([solo, stopped], []);
    expect(rows).toEqual([
      { kind: "deployment", deployment: solo },
      { kind: "deployment", deployment: stopped },
    ]);
    // Members of a group that is not loaded render as plain deployments.
    expect(groupDeploymentRows([a, b], []).every((r) => r.kind === "deployment")).toBe(true);
  });

  it("classifies group rows by group states", () => {
    const [row] = groupDeploymentRows([a, b], [group]);
    expect(isCurrentDeploymentRow(row)).toBe(true);
    const stoppedGroup = { ...group, desired_state: "stopped", observed_state: "stopped" } as DeploymentGroup;
    const [stoppedRow] = groupDeploymentRows([a, b], [stoppedGroup]);
    expect(isCurrentDeploymentRow(stoppedRow)).toBe(false);
    expect(isCurrentDeploymentRow({ kind: "deployment", deployment: stopped })).toBe(false);
  });
});

describe("combined serving telemetry", () => {
  const vllm = (over: Partial<ServingPayload> = {}): ServingPayload => ({
    available: true,
    backend: "vllm",
    model_id: "glm",
    generation_tps: 10,
    prefill_tps: 100,
    requests_running: 2,
    requests_waiting: 0,
    slots_active: 2,
    slots_total: 4,
    kv_cache_usage_ratio: 0.5,
    spec_acceptance_ratio: 0.6,
    ...over,
  });
  const pt = (ts: number, payload: ServingPayload): ServingPoint => ({ ts, payload });

  it("sums throughput, requests and slots across members per aligned bucket", () => {
    const combined = combineServingHistories(
      [
        [pt(100, vllm()), pt(105, vllm({ generation_tps: 20 }))],
        [pt(100, vllm({ generation_tps: 30, requests_waiting: 3 })), pt(105, vllm({ generation_tps: 5 }))],
      ],
      5,
    );
    expect(combined.map((s) => s.ts)).toEqual([100, 105]);
    const first = combined[0].payload;
    expect(first.generation_tps).toBe(40);
    expect(first.prefill_tps).toBe(200);
    expect(first.requests_running).toBe(4);
    expect(first.requests_waiting).toBe(3);
    expect(first.slots_active).toBe(4);
    expect(first.slots_total).toBe(8);
    expect(combined[1].payload.generation_tps).toBe(25);
    expect(combined[0].reporting).toBe(2);
  });

  it("aligns samples into buckets", () => {
    const combined = combineServingHistories([[pt(61, vllm())], [pt(119, vllm())]], 60);
    expect(combined).toHaveLength(1);
    expect(combined[0].ts).toBe(60);
    expect(combined[0].payload.generation_tps).toBe(20);
  });

  it("drops a bucket a member is missing instead of counting it as zero", () => {
    const combined = combineServingHistories(
      [
        [pt(100, vllm()), pt(105, vllm()), pt(110, vllm())],
        [pt(100, vllm()), pt(110, vllm())],
      ],
      5,
    );
    expect(combined.map((s) => s.ts)).toEqual([100, 110]);
    expect(combined.every((s) => s.payload.generation_tps === 20)).toBe(true);
  });

  it("excludes a member outside its reporting span", () => {
    const a = [100, 105, 110, 115, 120, 125, 130].map((ts) => pt(ts, vllm()));
    const b = [100, 105].map((ts) => pt(ts, vllm()));
    const combined = combineServingHistories([a, b], 5);
    // b stopped after 105: buckets within the alignment tolerance are unknown,
    // later buckets are a's alone.
    expect(combined.map((s) => [s.ts, s.payload.generation_tps, s.reporting])).toEqual([
      [100, 20, 2],
      [105, 20, 2],
      [120, 10, 1],
      [125, 10, 1],
      [130, 10, 1],
    ]);
  });

  it("never sums ratios: KV and draft acceptance are slot-weighted means", () => {
    const p = combineServingPayloads([
      vllm({ slots_total: 4, kv_cache_usage_ratio: 0.8, spec_acceptance_ratio: 0.5, kv_cache_max_stream_usage_ratio: 0.3 }),
      vllm({ slots_total: 12, kv_cache_usage_ratio: 0.4, spec_acceptance_ratio: 0.9, kv_cache_max_stream_usage_ratio: 0.7 }),
    ]);
    expect(p.kv_cache_usage_ratio).toBeCloseTo((0.8 * 4 + 0.4 * 12) / 16);
    expect(p.spec_acceptance_ratio).toBeCloseTo((0.5 * 4 + 0.9 * 12) / 16);
    expect(p.kv_cache_max_stream_usage_ratio).toBe(0.7);
    expect(p.kv_cache_usage_ratio as number).toBeLessThanOrEqual(1);
  });

  it("does not report a partial sum when a member lacks a metric", () => {
    const p = combineServingPayloads([vllm(), vllm({ generation_tps: null, requests_waiting: undefined })]);
    expect(p.generation_tps).toBeNull();
    expect(p.requests_waiting).toBeUndefined();
    expect(p.prefill_tps).toBe(200);
  });

  it("ignores unavailable members' values and keeps the error when none are up", () => {
    const down: ServingPayload = { available: false, backend: "vllm", error_code: "probe.refused" };
    expect(combineServingPayloads([vllm(), down]).generation_tps).toBe(10);
    expect(combineServingPayloads([down, down])).toMatchObject({ available: false, error_code: "probe.refused" });
  });

  it("returns a single member's series and latest sample unchanged", () => {
    const history = [pt(100, vllm()), pt(110, vllm({ generation_tps: 1 }))];
    expect(combineServingHistories([history], 5)).toEqual(history.map((s) => ({ ...s, reporting: 1 })));
    expect(combineServingHistories([history], 5)[1].payload).toBe(history[1].payload);
    expect(combineLatestServing([history[0]])).toEqual({ ...history[0], reporting: 1 });
  });

  it("combines current latest samples and leaves out a stale member", () => {
    const latest = combineLatestServing([pt(200, vllm()), pt(197, vllm()), pt(50, vllm())]);
    expect(latest?.reporting).toBe(2);
    expect(latest?.ts).toBe(197);
    expect(latest?.payload.generation_tps).toBe(20);
    expect(combineLatestServing([])).toBeUndefined();
  });
});
