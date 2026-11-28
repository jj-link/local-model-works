/// <reference types="@testing-library/jest-dom" />
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { http, HttpResponse } from "msw";
import { MemoryRouter } from "react-router";
import { describe, expect, it, vi } from "vitest";

// uPlot needs a real canvas; the charts are covered by trend-chart.test.tsx.
vi.mock("~/components/trend-chart", () => ({ TrendChart: () => null }));

import DeploymentGroupDetailRoute from "~/routes/serving/groups/$id";
import { server } from "../msw/server";

const member = (id: string, port: number, node: string) => ({
  id,
  recipe_digest: "sha256:glm",
  recipe_name: "GLM Flash",
  parameters: {},
  desired_state: "running",
  observed_state: "healthy",
  placements: [{ node_id: `${node}-id`, node_name: node, rank: 0 }],
  group_id: "grp-1",
  endpoint: { host: "10.0.0.1", port, model: "glm" },
});

const group = {
  id: "grp-1",
  name: "glm-pool",
  member_ids: ["dep-a", "dep-b"],
  members: [member("dep-a", 8001, "spark2"), member("dep-b", 8002, "spark1")],
  recipe_digest: "sha256:glm",
  recipe_name: "GLM Flash",
  recipe_version: "1.0.0",
  engine: "vllm",
  endpoint: { host: "10.0.0.9", port: 9000, path: "/health", model: "glm" },
  router: {
    node_id: "node-r",
    node_name: "spark3",
    port: 9000,
    capacity_per_member: 4,
    state: "failed",
    diagnostic: "router container exited (code 1)",
  },
  desired_state: "running",
  observed_state: "failed",
  created_at: "2026-11-27T00:00:00Z",
  updated_at: "2026-11-27T00:00:00Z",
};

const now = Math.floor(Date.now() / 1000);
const payload = (generation: number) => ({
  available: true,
  backend: "vllm",
  model_id: "glm",
  generation_tps: generation,
  requests_running: 1,
  requests_waiting: 0,
  slots_active: 1,
  slots_total: 4,
});

function renderRoute() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/serving/groups/grp-1"]}>
        <DeploymentGroupDetailRoute />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("Deployment group detail", () => {
  it("shows the router endpoint, members and combined live statistics", async () => {
    server.use(
      http.get("*/api/v1/deployment-groups/grp-1", () => HttpResponse.json(group)),
      http.get("*/api/v1/deployments/telemetry", () =>
        HttpResponse.json([
          { deployment_id: "dep-a", ts: now, payload: payload(12) },
          { deployment_id: "dep-b", ts: now, payload: payload(30) },
        ]),
      ),
      http.get("*/api/v1/deployments/:id/telemetry", ({ params }) =>
        HttpResponse.json([{ deployment_id: params.id, ts: now - (now % 5), payload: payload(params.id === "dep-a" ? 12 : 30) }]),
      ),
    );
    renderRoute();

    expect(await screen.findByText("glm-pool")).toBeInTheDocument();
    expect(screen.getAllByText("http://10.0.0.9:9000/v1").length).toBeGreaterThan(0);
    expect(screen.getByRole("link", { name: "spark3" })).toHaveAttribute("href", "/fleet/nodes/node-r");
    expect(screen.getByText("router container exited (code 1)")).toBeInTheDocument();

    const members = screen.getByRole("table", { name: "Group members" });
    expect(within(members).getAllByRole("link", { name: "GLM Flash" }).map((l) => l.getAttribute("href"))).toEqual([
      "/serving/deployments/dep-a",
      "/serving/deployments/dep-b",
    ]);

    const stats = screen.getByRole("region", { name: "Live serving statistics" });
    expect(await within(stats).findByText(/2 of 2 members reporting/)).toBeInTheDocument();
    expect(within(stats).getAllByText("42.0 tok/s").length).toBeGreaterThan(0);
    expect(within(stats).getByText("2 / 8")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Delete" }));
    expect(await screen.findByText(/member deployments are kept/)).toBeInTheDocument();
  });
});
