/// <reference types="@testing-library/jest-dom" />
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { http, HttpResponse } from "msw";
import { MemoryRouter } from "react-router";
import { describe, expect, it } from "vitest";

import DeploymentsRoute from "~/routes/serving/deployments/index";
import { server } from "../msw/server";

const deployments = [
  {
    id: "dep-healthy",
    recipe_digest: "sha256:healthy",
    recipe_name: "Healthy Model",
    parameters: {},
    desired_state: "running",
    observed_state: "healthy",
    placements: [],
  },
  {
    id: "dep-stopping",
    recipe_digest: "sha256:stopping",
    recipe_name: "Stopping Model",
    parameters: {},
    desired_state: "stopped",
    observed_state: "stopping",
    placements: [],
  },
  {
    id: "dep-stopped",
    recipe_digest: "sha256:stopped",
    recipe_name: "Stopped Model",
    parameters: {},
    desired_state: "stopped",
    observed_state: "stopped",
    placements: [],
  },
];

function renderRoute() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/serving/deployments"]}>
        <DeploymentsRoute />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

describe("Serving deployments", () => {
  it("keeps transitions active and stopped history discoverable", async () => {
    server.use(
      http.get("*/api/v1/deployments", () => HttpResponse.json(deployments)),
      http.get("*/api/v1/recipes", () => HttpResponse.json([])),
      http.get("*/api/v1/recipe-repositories", () => HttpResponse.json([])),
      http.get("*/api/v1/nodes", () => HttpResponse.json([])),
      http.get("*/api/v1/fabrics", () => HttpResponse.json([])),
    );
    renderRoute();
    await screen.findByText("Healthy Model");

    const activeHeading = screen.getByRole("heading", { name: "Active deployments" });
    const stoppedHeading = screen.getByRole("heading", { name: "Stopped deployments" });
    const activeSection = activeHeading.closest("section");
    const stoppedSection = stoppedHeading.closest("section");
    expect(activeSection).not.toBeNull();
    expect(stoppedSection).not.toBeNull();

    expect(within(activeSection as HTMLElement).getByText("Healthy Model")).toBeInTheDocument();
    expect(within(activeSection as HTMLElement).getByText("Stopping Model")).toBeInTheDocument();
    expect(within(activeSection as HTMLElement).queryByText("Stopped Model")).not.toBeInTheDocument();
    expect(within(stoppedSection as HTMLElement).getByText("Stopped Model")).toBeInTheDocument();
    expect(within(stoppedSection as HTMLElement).queryByText("Stopping Model")).not.toBeInTheDocument();

    expect(within(activeSection as HTMLElement).getAllByRole("link", { name: "Manage →" })).toHaveLength(2);
    expect(within(stoppedSection as HTMLElement).getByRole("link", { name: "Start →" })).toHaveAttribute(
      "href",
      "/serving/deployments/dep-stopped",
    );
    expect(screen.getByRole("button", { name: "Launch deployment" })).toBeInTheDocument();
  });

  it("collapses group members into one row with the router endpoint", async () => {
    const member = (id: string, port: number) => ({
      id,
      recipe_digest: "sha256:glm",
      recipe_name: "GLM Flash",
      parameters: {},
      desired_state: "running",
      observed_state: "healthy",
      placements: [],
      group_id: "grp-1",
      endpoint: { host: "10.0.0.1", port, model: "glm" },
    });
    const members = [member("dep-a", 8001), member("dep-b", 8002)];
    const group = {
      id: "grp-1",
      name: "glm-pool",
      member_ids: ["dep-a", "dep-b"],
      members,
      recipe_digest: "sha256:glm",
      recipe_name: "GLM Flash",
      engine: "vllm",
      endpoint: { host: "10.0.0.9", port: 9000, path: "/health", model: "glm" },
      router: { node_id: "node-r", node_name: "spark1", port: 9000, capacity_per_member: 4, state: "running" },
      desired_state: "running",
      observed_state: "healthy",
      created_at: "2026-11-27T00:00:00Z",
      updated_at: "2026-11-27T00:00:00Z",
    };
    server.use(
      http.get("*/api/v1/deployments", () => HttpResponse.json([...members, deployments[0]])),
      http.get("*/api/v1/deployment-groups", () => HttpResponse.json([group])),
      http.get("*/api/v1/recipes", () => HttpResponse.json([])),
      http.get("*/api/v1/recipe-repositories", () => HttpResponse.json([])),
      http.get("*/api/v1/nodes", () => HttpResponse.json([])),
      http.get("*/api/v1/fabrics", () => HttpResponse.json([])),
    );
    renderRoute();

    const groupLink = await screen.findByRole("link", { name: "glm-pool" });
    expect(groupLink).toHaveAttribute("href", "/serving/groups/grp-1");
    expect(screen.getByText("10.0.0.9:9000")).toBeInTheDocument();
    expect(screen.getByText("Healthy Model")).toBeInTheDocument();
    expect(screen.queryByText("10.0.0.1:8001")).not.toBeInTheDocument();
    expect(screen.getByText("2 active")).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: "Show members of glm-pool" }));
    expect(screen.getByText("10.0.0.1:8001")).toBeInTheDocument();
    expect(screen.getByText("10.0.0.1:8002")).toBeInTheDocument();
    const memberLinks = screen.getAllByRole("link", { name: "GLM Flash" });
    expect(memberLinks.map((link) => link.getAttribute("href"))).toEqual([
      "/serving/deployments/dep-a",
      "/serving/deployments/dep-b",
    ]);
  });
});
