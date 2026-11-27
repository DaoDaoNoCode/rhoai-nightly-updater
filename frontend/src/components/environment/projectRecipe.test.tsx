import React from "react";
import { describe, expect, it } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";

import { UserProjectView } from "./UserProjectView";
import { projectRecipe, stubUserApi } from "../../test/userFixtures";
import { jsonResponse } from "../../test/apiStub";
import { contract } from "../../test/contract";
import type { ProjectCapabilities, RecipeRun } from "../../types";

// Run a recipe in this project (B7): the user chooses project steps, each
// disabled with the backend's reason when their role does not allow it;
// the starter controls the run (Stop, Cancel, Resume, Clean up), anyone
// else in the project only sees it.

/** The capabilities of team-a, the playground refused. */
function capabilities(url: string) {
  const caps: ProjectCapabilities = contract.capabilitiesUser(new URL(url, "http://x").searchParams.get("project") ?? "team-a");
  caps.actions["playground.setup"] = { ...caps.actions["playground.setup"], allowed: false, missing: [], blockedBy: [], reason: "Ask an admin of project team-a to give you the edit role there.", code: "missing_permissions" };
  caps.actions["workbench.setup"] = { ...caps.actions["workbench.setup"], allowed: true, missing: [], blockedBy: [] };
  caps.actions["project-s3.setup"] = { ...caps.actions["project-s3.setup"], allowed: true, missing: [], blockedBy: [] };
  return jsonResponse(caps);
}

function recordedRun(state: RecipeRun["state"], overrides: Partial<RecipeRun> = {}): RecipeRun {
  return {
    id: "0123456789abcdef", operationId: "fedcba9876543210", bootId: "b", user: "dev-user", startedAt: "2026-11-26T10:00:00Z", state,
    recipe: {} as RecipeRun["recipe"],
    projectRecipe: { project: "team-a", projectUid: "u", steps: ["project-s3", "workbench"] },
    steps: [
      { id: "project-s3", title: "Project S3 storage", status: "success", typicalSeconds: 60, maxSeconds: 600 },
      { id: "workbench", title: "Workbench", status: state === "running" ? "running" : "pending", typicalSeconds: 30, maxSeconds: 900 },
    ],
    ...overrides,
  };
}

const card = () => screen.findByRole("region", { name: "Run a recipe in this project" });

describe("a project recipe", () => {
  it("offers the steps the user may run, disables the others with the reason, and runs the chosen ones in order", async () => {
    const api = stubUserApi({
      "/api/resources/projects/capabilities": capabilities,
      "/api/recipes/project/run": (url: string) => jsonResponse(projectRecipe(new URL(url, "http://x").searchParams.get("project") ?? "team-a")),
      "POST /api/recipes/project/run": () => jsonResponse({ runId: "0123456789abcdef" }, 202),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const playground = await within(region).findByRole("checkbox", { name: "Playground" });
    await waitFor(() => expect(playground).toBeDisabled());
    expect(within(region).getByText("Ask an admin of project team-a to give you the edit role there.")).toBeInTheDocument();
    const run = within(region).getByRole("button", { name: "Run recipe" });
    expect(run).toHaveAttribute("aria-disabled", "true");
    const workbench = within(region).getByRole("checkbox", { name: "Workbench" });
    await waitFor(() => expect(workbench).not.toBeDisabled());
    fireEvent.click(workbench);
    fireEvent.click(within(region).getByRole("checkbox", { name: "Project S3 storage" }));
    await waitFor(() => expect(run).not.toHaveAttribute("aria-disabled", "true"));
    fireEvent.click(run);
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/run"]).toEqual([{ project: "team-a", steps: ["project-s3", "workbench"] }]));
  });

  it("shows the starter a running run with Stop and Cancel, and someone else only its progress", async () => {
    const api = stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { running: true, canControl: true, run: recordedRun("running"), progress: { workbench: { step: "workbench", status: "running", message: "Creating the workbench" } } })),
      "POST /api/recipes/project/stop": () => jsonResponse({ stopRequested: true }),
      "POST /api/operation/cancel": () => jsonResponse({ cancelRequested: true }, 202),
    });
    const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText("Creating the workbench")).toBeInTheDocument();
    expect(within(region).queryByRole("button", { name: "Run recipe" })).toBeNull();
    fireEvent.click(within(region).getByRole("button", { name: "Stop after this step" }));
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/stop"]).toEqual([{ project: "team-a" }]));
    fireEvent.click(within(region).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(api.bodies["POST /api/operation/cancel"]).toEqual([{ id: "fedcba9876543210" }]));
    unmount();

    stubUserApi({ "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { running: true, canControl: false, run: recordedRun("running", { user: "" }) })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const other = await card();
    await within(other).findByText("Workbench");
    expect(within(other).queryByRole("button", { name: "Stop after this step" })).toBeNull();
    expect(within(other).queryByRole("button", { name: "Cancel" })).toBeNull();
    expect(within(other).queryByText(/started by/)).toBeNull();
  });

  it("resumes a stopped run and cleans up what it created, after a confirmation", async () => {
    const api = stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: recordedRun("stopped", { stopReason: "Stopped after Project S3 storage, as asked. Resume continues with Workbench." }), cleanup: ["project-s3"] })),
      "POST /api/recipes/project/resume": () => jsonResponse({ runId: "0123456789abcdef" }, 202),
      "POST /api/recipes/project/cleanup": () => jsonResponse({ runId: "1123456789abcdef" }, 202),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText(/Resume continues with Workbench/)).toBeInTheDocument();
    fireEvent.click(within(region).getByRole("button", { name: "Resume" }));
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/resume"]).toEqual([{ project: "team-a", runId: "0123456789abcdef" }]));
    fireEvent.click(within(region).getByRole("button", { name: "Clean up" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Project S3 storage")).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Clean up" }));
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/cleanup"]).toEqual([{ project: "team-a", runId: "0123456789abcdef" }]));
  });
});
