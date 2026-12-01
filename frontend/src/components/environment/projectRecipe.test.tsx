import React from "react";
import { describe, expect, it } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";

import { UserProjectView } from "./UserProjectView";
import { CAPABILITY_UNKNOWN } from "./projectActions";
import { projectRecipe, stubUserApi } from "../../test/userFixtures";
import { jsonResponse } from "../../test/apiStub";
import { contract } from "../../test/contract";
import type { CatalogModel, ProjectCapabilities, RecipeRun } from "../../types";
import { projectStatus } from "../../test/userFixtures";

// Run a recipe in this project (B7): the user chooses project steps, each
// disabled with the backend's reason when their role does not allow it;
// the starter controls the run (Stop, Cancel, Resume, Clean up), anyone
// else in the project only sees it.

/** The capabilities of team-a, the playground refused. */
function capabilities(url: string) {
  const caps: ProjectCapabilities = contract.capabilitiesUser(new URL(url, "http://x").searchParams.get("project") ?? "team-a");
  caps.actions["project-pipeline-server.setup"] = { ...caps.actions["project-pipeline-server.setup"], allowed: true, missing: [], blockedBy: [] };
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

/** The project without the parts a recipe sets up (storage, pipeline server, workbench, playground): the default team-a has them all. */
function withoutParts(): Record<string, unknown> {
  const status = projectStatus("team-a");
  return {
    "/api/resources/project-s3": { ...contract.projectStorageUser("team-a"), deployed: false, ready: false, readyForPipelineServer: false, objects: [], usedBy: [] },
    "/api/resources/workbench": { ...contract.workbenchUser("team-a"), items: [] },
    "/api/resources/status": () => jsonResponse({ ...status, pipelineServers: [] }),
    "/api/resources/playground": () => jsonResponse({ ...contract.playground("team-a"), items: [] }),
  };
}

/** A Clean up request that only asks for its preview. */
const isPreview = (init?: RequestInit): boolean => typeof init?.body === "string" && (JSON.parse(init.body) as { preview?: boolean }).preview === true;

const card = () => screen.findByRole("region", { name: "Run a recipe in this project" });

describe("a project recipe", () => {
  it("offers the steps the user may run, disables the others with the reason, and runs the chosen ones in order", async () => {
    const api = stubUserApi({
      ...withoutParts(),
      "/api/resources/projects/capabilities": capabilities,
      "/api/recipes/project/run": (url: string) => jsonResponse(projectRecipe(new URL(url, "http://x").searchParams.get("project") ?? "team-a")),
      "POST /api/recipes/project/run": () => jsonResponse({ runId: "0123456789abcdef" }, 202),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const playground = await within(region).findByRole("checkbox", { name: "Playground" });
    await waitFor(() => expect(playground).toBeDisabled());
    // The refusal is said under the part, not only in a tooltip.
    expect(await within(region).findByText("Ask an admin of project team-a to give you the edit role there.")).toBeInTheDocument();
    // Each part says what it sets up and how long it usually takes.
    expect(within(region).getByText(/A Jupyter workbench, nightly-workbench, with its own storage\. Usually under a minute\./)).toBeInTheDocument();
    // Run is not a grey button without a reason: it says what is missing.
    const run = within(region).getByRole("button", { name: "Run recipe" });
    expect(run).not.toHaveAttribute("aria-disabled", "true");
    fireEvent.click(run);
    expect(await within(region).findByText("Choose at least one part to set up.")).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).toBeNull();
    // A part that needs another first says so, and Run says it too.
    const pipeline = within(region).getByRole("checkbox", { name: "Pipeline server (on the project's S3 storage)" });
    await waitFor(() => expect(pipeline).not.toBeDisabled());
    fireEvent.click(pipeline);
    expect(within(region).getByText("Needs Project S3 storage first: choose it too.")).toBeInTheDocument();
    fireEvent.click(run);
    expect(await within(region).findByText("Pipeline server (on the project's S3 storage) needs Project S3 storage first: choose it too.")).toBeInTheDocument();
    fireEvent.click(pipeline);
    const workbench = within(region).getByRole("checkbox", { name: "Workbench" });
    await waitFor(() => expect(workbench).not.toBeDisabled());
    fireEvent.click(workbench);
    fireEvent.click(within(region).getByRole("checkbox", { name: "Project S3 storage" }));
    expect(within(region).getByText(/Usually takes 2 minutes, at most 25 minutes\./)).toBeInTheDocument();
    fireEvent.click(run);
    // Nothing starts before the confirmation, which lists what each part makes.
    const dialog = await screen.findByRole("dialog");
    expect(api.bodies["POST /api/recipes/project/run"]).toBeUndefined();
    expect(within(dialog).getByText("This sets up in team-a:")).toBeInTheDocument();
    expect(within(dialog).getByText("S3 storage (SeaweedFS) in team-a, reachable only inside the cluster")).toBeInTheDocument();
    expect(within(dialog).getByText(/^Workbench nightly-workbench: .* of storage$/)).toBeInTheDocument();
    expect(within(dialog).getByText(/You can leave this page; the run goes on\./)).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Run recipe" }));
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/run"]).toEqual([{ project: "team-a", steps: ["project-s3", "workbench"] }]));
    // A started run clears the choices.
    await waitFor(() => expect(within(region).getByRole("checkbox", { name: "Workbench" })).not.toBeChecked());
  });

  it("shows the starter a running run with Stop and Cancel, and someone else only its progress", async () => {
    const api = stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { running: true, canControl: true, run: recordedRun("running"), progress: { workbench: { step: "workbench", status: "running", message: "Creating the workbench" } } })),
      "POST /api/recipes/project/stop": () => jsonResponse({ stopRequested: true }),
      "POST /api/operation/cancel": () => jsonResponse({ cancelRequested: true }, 202),
    });
    const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText(/^Creating the workbench\. Usually under a minute, up to 15 minutes\.$/)).toBeInTheDocument();
    expect(within(region).getByRole("heading", { name: "Current run" })).toBeInTheDocument();
    expect(within(region).queryByRole("button", { name: "Run recipe" })).toBeNull();
    // The parts the recipe works on say so (no banner under the card that already shows the run).
    expect(await within(screen.getByRole("region", { name: "Workbench" })).findByText("Being set up by the recipe")).toBeInTheDocument();
    expect(screen.queryByText(/A recipe is running in team-a/)).toBeNull();
    // Each step's state is read out with its title, not only shown by its icon.
    expect(within(region).getByText(": Done")).toHaveClass("pf-v6-screen-reader");
    expect(within(region).getByText(": Running")).toBeInTheDocument();
    fireEvent.click(within(region).getByRole("button", { name: "Stop after this step" }));
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/stop"]).toEqual([{ project: "team-a" }]));
    const cancel = within(region).getByRole("button", { name: "Cancel" });
    await waitFor(() => expect(cancel).not.toHaveAttribute("aria-disabled", "true"));
    fireEvent.click(cancel);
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

  it("tells a run that succeeded as what the run did, not as what the project has now", async () => {
    const done = recordedRun("succeeded", { stopReason: "", steps: [{ id: "workbench", title: "Workbench", status: "success", typicalSeconds: 30, maxSeconds: 900 }] });
    stubUserApi({ "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: done })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText("Every part you chose was set up.")).toBeInTheDocument();
    expect(within(region).queryByText(/is set up/)).toBeNull();
  });

  it("resumes a stopped run and cleans up what it created, after a confirmation", async () => {
    const api = stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: recordedRun("stopped", { stopReason: "Stopped after Project S3 storage, as asked. Resume continues with Workbench." }), cleanup: ["project-s3"] })),
      "POST /api/recipes/project/resume": () => jsonResponse({ runId: "0123456789abcdef" }, 202),
      "POST /api/recipes/project/cleanup": (_url: string, init?: RequestInit) => isPreview(init)
        ? jsonResponse({ remove: ["project-s3"], unchanged: { workbench: "it is not the one the run created (it was made again since), so it is left unchanged." } })
        : jsonResponse({ runId: "1123456789abcdef" }, 202),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText(/Resume continues with Workbench/)).toBeInTheDocument();
    // A step the stop kept from running reads "Not run", not "Waiting".
    expect(within(region).getByText("Not run.")).toBeInTheDocument();
    expect(within(region).getByRole("heading", { name: "Last run" })).toBeInTheDocument();
    fireEvent.click(within(region).getByRole("button", { name: "Resume" }));
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/resume"]).toEqual([{ project: "team-a", runId: "0123456789abcdef" }]));
    fireEvent.click(within(region).getByRole("button", { name: "Clean up" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Project S3 storage")).toBeInTheDocument();
    // A part the run made that was re-made since is said up front, not listed for removal.
    expect(within(dialog).getByText(/Left unchanged: Workbench \(it is not the one the run created/)).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Clean up" }));
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/cleanup"]).toEqual([
      { project: "team-a", runId: "0123456789abcdef", preview: true },
      // What the preview removes, so the server removes nothing else.
      { project: "team-a", runId: "0123456789abcdef", confirmRemove: ["project-s3"] },
    ]));
  });

  it("lists a part Clean up removes in part both to remove and with what it leaves unchanged", async () => {
    stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: recordedRun("failed"), cleanup: ["mlflow-samples"] })),
      "POST /api/recipes/project/cleanup": (_url: string, init?: RequestInit) => isPreview(init)
        ? jsonResponse({ remove: ["mlflow-samples"], unchanged: { "mlflow-samples": "Agent skill was added again since the run, so it is left unchanged." } })
        : jsonResponse({ runId: "1123456789abcdef" }, 202),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    fireEvent.click(await within(region).findByRole("button", { name: "Clean up" }));
    const dialog = await screen.findByRole("dialog");
    // The samples it removes are listed, and so are the ones it leaves.
    expect(within(dialog).getByText("This removes from team-a:")).toBeInTheDocument();
    expect(within(dialog).getByRole("listitem")).toHaveTextContent("MLflow sample data");
    expect(within(dialog).getByText("Left unchanged: MLflow sample data (Agent skill was added again since the run, so it is left unchanged).")).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Clean up" })).toBeEnabled();
  });

  it("says a part the run may have made cannot be checked now, and keeps Clean up until it can", async () => {
    const api = stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: recordedRun("failed"), cleanup: ["workbench"] })),
      "POST /api/recipes/project/cleanup": (_url: string, init?: RequestInit) => isPreview(init)
        ? jsonResponse({ remove: [], unresolved: { workbench: "whether the run made it cannot be checked now (HTTP 500); try again" } })
        : jsonResponse({ runId: "1123456789abcdef" }, 202),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    fireEvent.click(await within(region).findByRole("button", { name: "Clean up" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Cannot check now whether the run made some parts")).toBeInTheDocument();
    expect(within(dialog).getByText(/Workbench: whether the run made it cannot be checked now \(HTTP 500\); try again\. Clean up waits/)).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Clean up" })).toBeDisabled();
    expect(api.bodies["POST /api/recipes/project/cleanup"]).toEqual([{ project: "team-a", runId: "0123456789abcdef", preview: true }]);
  });

  it("defaults the model to one the user may deploy, and keeps the choice of model when the default is denied", async () => {
    const catalog = [
      { name: "qwen35-2b", displayName: "Qwen3.5 2B", default: true },
      { name: "smollm2-135m-instruct", displayName: "SmolLM2 135M" },
    ] as CatalogModel[];
    const api = stubUserApi({
      "/api/resources/status": () => jsonResponse({ ...projectStatus("team-a"), modelCatalog: catalog }),
      "/api/resources/projects/capabilities": (url: string) => {
        const caps: ProjectCapabilities = contract.capabilitiesUser(new URL(url, "http://x").searchParams.get("project") ?? "team-a");
        caps.actions["models.setup"] = {
          ...caps.actions["models.setup"], allowed: true,
          targets: {
            "qwen35-2b": { allowed: false, missing: [], reason: "Ask for room for this model.", code: "missing_permissions" },
            "smollm2-135m-instruct": { allowed: true, missing: [] },
          },
        };
        return jsonResponse(caps);
      },
      "POST /api/recipes/project/run": () => jsonResponse({ runId: "0123456789abcdef" }, 202),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const model = await within(region).findByRole("checkbox", { name: "Model" });
    await waitFor(() => expect(model).not.toBeDisabled());
    fireEvent.click(model);
    const select = await within(region).findByRole("combobox", { name: "Model" });
    await waitFor(() => expect(select).toHaveValue("smollm2-135m-instruct"));
    expect(within(select).getByRole("option", { name: /Qwen3.5 2B/ })).toBeDisabled();
    const run = within(region).getByRole("button", { name: "Run recipe" });
    await waitFor(() => expect(run).not.toHaveAttribute("aria-disabled", "true"));
    fireEvent.click(run);
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Model SmolLM2 135M. Reachable only inside the cluster: the Gen AI playground cannot use it.")).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Run recipe" }));
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/run"]).toEqual([{ project: "team-a", steps: ["model"], model: "smollm2-135m-instruct" }]));
  });

  it("keeps the Model step off when only a retired model's setup is allowed (a new run offers no retired model)", async () => {
    const catalog = [
      { name: "qwen35-0-8b", displayName: "Qwen3.5 0.8B", default: true },
      { name: "qwen25-05b-instruct", displayName: "Qwen2.5 0.5B Instruct", retired: true },
    ] as CatalogModel[];
    stubUserApi({
      "/api/resources/status": () => jsonResponse({ ...projectStatus("team-a"), modelCatalog: catalog }),
      "/api/resources/projects/capabilities": (url: string) => {
        const caps: ProjectCapabilities = contract.capabilitiesUser(new URL(url, "http://x").searchParams.get("project") ?? "team-a");
        caps.actions["models.setup"] = {
          ...caps.actions["models.setup"], allowed: false, reason: "Deploy a model in team-a needs permissions.", code: "missing_permissions",
          targets: {
            "qwen35-0-8b": { allowed: false, missing: [], reason: "Ask for permission to deploy this model.", code: "missing_permissions" },
            "qwen25-05b-instruct": { allowed: true, missing: [] },
          },
        };
        return jsonResponse(caps);
      },
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const model = await within(region).findByRole("checkbox", { name: "Model" });
    await waitFor(() => expect(model).toBeDisabled());
  });

  it("keeps the Model step off, never on the action's answer, when no model is offered or the catalog is not read", async () => {
    for (const catalog of [[{ name: "qwen25-05b-instruct", displayName: "Qwen2.5 0.5B Instruct", retired: true }], undefined] as (CatalogModel[] | undefined)[]) {
      stubUserApi({
        "/api/resources/status": () => jsonResponse({ ...projectStatus("team-a"), modelCatalog: catalog }),
        "/api/resources/projects/capabilities": (url: string) => {
          const caps: ProjectCapabilities = contract.capabilitiesUser(new URL(url, "http://x").searchParams.get("project") ?? "team-a");
          // Allowed as a whole, with no answer per model.
          caps.actions["models.setup"] = { ...caps.actions["models.setup"], allowed: true, targets: undefined };
          return jsonResponse(caps);
        },
      });
      const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
      const region = await card();
      const model = await within(region).findByRole("checkbox", { name: "Model" });
      // A step without a target follows the capabilities: once one is enabled, they are loaded.
      await waitFor(() => expect(within(region).getAllByRole("checkbox").some((c) => !(c as HTMLInputElement).disabled)).toBe(true));
      expect(model).toBeDisabled();
      unmount();
    }
  });

  it("gives the backend's reason on the Model step when model setup is refused without per-model answers", async () => {
    const reason = "Model serving (KServe) is not turned on in this cluster; a cluster-admin turns it on.";
    stubUserApi({
      "/api/resources/projects/capabilities": (url: string) => {
        const caps: ProjectCapabilities = contract.capabilitiesUser(new URL(url, "http://x").searchParams.get("project") ?? "team-a");
        caps.actions["models.setup"] = { ...caps.actions["models.setup"], allowed: false, reason, code: "prerequisites", targets: undefined };
        return jsonResponse(caps);
      },
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const model = await within(region).findByRole("checkbox", { name: "Model" });
    expect(await within(region).findByText(reason)).toBeInTheDocument();
    expect(model).toBeDisabled();
    expect(within(region).queryByText(CAPABILITY_UNKNOWN)).toBeNull();
  });

  it("warns, and does not offer a run, while another member's run is not finished", async () => {
    stubUserApi({ "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { run: recordedRun("stopped", { user: "" }), blockedByOtherRun: true })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText("Another member's recipe run isn't finished")).toBeInTheDocument();
    expect(within(region).getByRole("button", { name: "Run recipe" })).toHaveAttribute("aria-disabled", "true");
    // The parts cannot be chosen either, and the steps that never ran read "Not run".
    expect(within(region).getByRole("checkbox", { name: "Model" })).toBeDisabled();
    expect(within(region).getByText("Not run.")).toBeInTheDocument();
    expect(within(region).queryByRole("button", { name: "Resume" })).toBeNull();
  });

  it("asks to take the dashboard connection off its workbenches before Clean up removes the pipeline server", async () => {
    const status = projectStatus("team-a");
    const server = { ...(status.pipelineServers?.[0] ?? {}), name: "dspa", namespace: "team-a", managedByTool: true, projectStorage: true,
      connectionWorkbenches: [{ name: "my-wb", uid: "11111111-2222-3333-4444-555555555555", running: true }] };
    const api = stubUserApi({
      "/api/resources/status": () => jsonResponse({ ...status, pipelineServers: [server] }),
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: recordedRun("failed"), cleanup: ["project-pipeline-server"] })),
      "POST /api/recipes/project/cleanup": (_url: string, init?: RequestInit) => isPreview(init)
        ? jsonResponse({ remove: ["project-pipeline-server"] })
        : jsonResponse({ runId: "1123456789abcdef" }, 202),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    fireEvent.click(await within(region).findByRole("button", { name: "Clean up" }));
    const dialog = await screen.findByRole("dialog");
    const confirm = within(dialog).getByRole("button", { name: "Clean up" });
    expect(confirm).toBeDisabled();
    fireEvent.click(within(dialog).getByRole("checkbox", { name: /Take the dashboard connection off my-wb \(a running workbench restarts\)/ }));
    await waitFor(() => expect(confirm).not.toBeDisabled());
    fireEvent.click(confirm);
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/cleanup"]?.[1]).toEqual(
      { project: "team-a", runId: "0123456789abcdef", confirmRemove: ["project-pipeline-server"], confirmWorkbenches: { "my-wb": "11111111-2222-3333-4444-555555555555" } }));
  });

  it("disables the playground step, with why, when no chat model of the project can be used by the playground (MaaS ones do not count)", async () => {
    stubUserApi({
      "/api/resources/playground": () => jsonResponse({ ...contract.playground("team-a"), project: "team-a", items: [],
        // A Models as a Service model does not count: the Playground part's Set up does not offer it to users.
        models: [{ name: "smol", source: "namespace", ready: true, chat: true, unusable: "KServe currently reports its address without the port." },
          { name: "maas-chat", source: "maas", ready: true, chat: true }] }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const playground = await within(region).findByRole("checkbox", { name: "Playground" });
    // One line under the part; the long why behind "Why?".
    await waitFor(() => expect(within(region).getByText("Needs a chat model the playground can reach.")).toBeInTheDocument());
    expect(playground).toBeDisabled();
    fireEvent.click(within(region).getByRole("button", { name: "Why?" }));
    expect(await screen.findByText(/None of the project's chat models can be used by the playground/)).toBeInTheDocument();
  });

  it("offers a Clean up that stopped as Clean up again, with its preview and confirmation, not a bare Resume", async () => {
    const status = projectStatus("team-a");
    const server = { ...(status.pipelineServers?.[0] ?? {}), name: "dspa", namespace: "team-a", managedByTool: true, projectStorage: true,
      connectionWorkbenches: [{ name: "my-wb", uid: "11111111-2222-3333-4444-555555555555" }] };
    const cleanupRun = recordedRun("failed", {
      projectRecipe: { project: "team-a", projectUid: "u", steps: ["project-pipeline-server", "project-s3"], cleanup: true, cleanupOf: "0123456789abcdee" },
      steps: [{ id: "project-pipeline-server", title: "Remove the pipeline server", status: "failed", typicalSeconds: 60, maxSeconds: 900 },
        { id: "project-s3", title: "Remove the project S3 storage", status: "pending", typicalSeconds: 60, maxSeconds: 600 }],
    });
    const api = stubUserApi({
      "/api/resources/status": () => jsonResponse({ ...status, pipelineServers: [server] }),
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: cleanupRun, cleanup: ["project-pipeline-server", "project-s3"] })),
      "POST /api/recipes/project/cleanup": (_url: string, init?: RequestInit) => isPreview(init)
        ? jsonResponse({ remove: ["project-pipeline-server", "project-s3"] })
        : jsonResponse({ runId: "0123456789abcdef" }, 202),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByRole("button", { name: "Clean up" })).toBeInTheDocument();
    expect(within(region).queryByRole("button", { name: "Resume" })).toBeNull();
    fireEvent.click(within(region).getByRole("button", { name: "Clean up" }));
    const dialog = await screen.findByRole("dialog");
    fireEvent.click(within(dialog).getByRole("checkbox", { name: /Take the dashboard connection off my-wb/ }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Clean up" }));
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/cleanup"]?.[1]).toEqual(
      { project: "team-a", runId: "0123456789abcdef", confirmRemove: ["project-pipeline-server", "project-s3"], confirmWorkbenches: { "my-wb": "11111111-2222-3333-4444-555555555555" } }));
  });

  it("reads a run cancelled during a step as cancelled: its step, its outcome, and the steps after it not run", async () => {
    const run = recordedRun("stopped", {
      errorCode: "cancelled", stopReason: "Cancelled during Project S3 storage, as asked. What the run set up by then stays: Clean up removes it, or Resume continues with Project S3 storage.",
      steps: [
        { id: "project-s3", title: "Project S3 storage", status: "failed", errorCode: "cancelled", message: "Cancelled by the user who started it during this step. What it set up by then stays: the recipe's Clean up removes it.", typicalSeconds: 60, maxSeconds: 600 },
        { id: "workbench", title: "Workbench", status: "pending", typicalSeconds: 30, maxSeconds: 900 },
      ],
    });
    stubUserApi({ "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run, cleanup: ["project-s3"] })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText(/^Cancelled during Project S3 storage, as asked\./)).toBeInTheDocument();
    expect(within(region).getAllByText("Cancelled").length).toBeGreaterThan(0);
    expect(within(region).queryByText("Failed")).toBeNull();
    expect(within(region).getByText(/during this step\. What it set up by then stays: the recipe's Clean up removes it\./)).toBeInTheDocument();
    expect(within(region).getByText("Not run.")).toBeInTheDocument();
    // Its own actions sit with it; removal in the secondary danger style, not a second filled button.
    expect(within(region).getByRole("button", { name: "Resume" })).toHaveClass("pf-m-secondary");
    expect(within(region).getByRole("button", { name: "Clean up" })).toHaveClass("pf-m-danger");
    expect(within(region).getByRole("button", { name: "Clean up" })).toHaveClass("pf-m-secondary");
  });

  it("shows a part the project has already as set up, not as a choice", async () => {
    stubUserApi({ "/api/resources/projects/capabilities": capabilities });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const workbench = await within(region).findByRole("checkbox", { name: "Workbench" });
    await waitFor(() => expect(within(region).getAllByText("Already set up in team-a.").length).toBeGreaterThan(0));
    expect(workbench).toBeDisabled();
  });

  it("says exactly what Clean up keeps and what it deletes: the workbench's storage stays, the pipeline server's run history goes", async () => {
    const status = projectStatus("team-a");
    const server = { ...(status.pipelineServers?.[0] ?? {}), name: "dspa", namespace: "team-a", managedByTool: true, projectStorage: true, dataPVCs: ["mariadb-dspa"], connectionWorkbenches: [] };
    stubUserApi({
      "/api/resources/status": () => jsonResponse({ ...status, pipelineServers: [server] }),
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: recordedRun("failed"), cleanup: ["project-pipeline-server", "workbench"] })),
      "POST /api/recipes/project/cleanup": () => jsonResponse({ remove: ["workbench", "project-pipeline-server"] }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    fireEvent.click(await within(region).findByRole("button", { name: "Clean up" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("The workbench's storage nightly-workbench-storage and its files stay.")).toBeInTheDocument();
    expect(within(dialog).getByText("The pipeline server's run history (database volume mariadb-dspa) is deleted with it.")).toBeInTheDocument();
    expect(within(dialog).queryByText(/Storage volumes and their files are kept/)).toBeNull();
  });

  it("drops a Clean up preview that answers after the user switched to another project", async () => {
    let answer: (r: Response) => void = () => undefined;
    const api = stubUserApi({
      "/api/recipes/project/run": (url: string) => jsonResponse(projectRecipe(new URL(url, "http://x").searchParams.get("project") ?? "team-a",
        { canControl: true, run: recordedRun("failed"), cleanup: ["workbench"] })),
      "POST /api/recipes/project/cleanup": () => new Promise<Response>((resolve) => { answer = resolve; }),
    });
    const { rerender } = render(<UserProjectView project="team-a" refreshKey={0} />);
    fireEvent.click(await within(await card()).findByRole("button", { name: "Clean up" }));
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/cleanup"]).toHaveLength(1));
    rerender(<UserProjectView project="team-b" refreshKey={0} />);
    await within(await card()).findByRole("button", { name: "Clean up" });
    answer(jsonResponse({ remove: ["workbench"] }));
    // Give the stale answer its turn: no dialog opens for team-b with team-a's run.
    await waitFor(() => expect(screen.getByText(/Sets up the parts you choose in team-b/)).toBeInTheDocument());
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(api.bodies["POST /api/recipes/project/cleanup"]).toEqual([{ project: "team-a", runId: "0123456789abcdef", preview: true }]);
  });

  it("shows Cancelling with Cancel disabled once the cancel was asked for, while the step finishes", async () => {
    stubUserApi({ "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { running: true, canControl: true, cancelRequested: true,
      run: recordedRun("running", { steps: [...recordedRun("running").steps, { id: "playground", title: "Playground", status: "pending", typicalSeconds: 120, maxSeconds: 540 }] }) })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText("Cancelling")).toBeInTheDocument();
    expect(within(region).getByRole("button", { name: "Cancel" })).toHaveAttribute("aria-disabled", "true");
    expect(within(region).getByRole("button", { name: "Stop after this step" })).toHaveAttribute("aria-disabled", "true");
    expect(within(region).getByText(/Cancel was asked for: the step stops at its next safe point, or finishes first\./)).toBeInTheDocument();
    expect(within(region).getByText("Will not run: the run ends once the current step does.")).toBeInTheDocument();
    // The parts still waiting will not be set up by this run: only the running one says the recipe works on it.
    expect(await within(screen.getByRole("region", { name: "Workbench" })).findByText("Being set up by the recipe")).toBeInTheDocument();
  });

  it("shows another member the run's states only: no name and no times", async () => {
    stubUserApi({ "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { run: recordedRun("stopped", { user: "", finishedAt: "2026-11-26T10:05:00Z" }), blockedByOtherRun: true })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    await within(region).findByText("Stopped");
    expect(within(region).queryByText(/Started/)).toBeNull();
    expect(within(region).queryByText(/ended/)).toBeNull();
  });
});

/** The samples read while MLflow is not deployed, as pkg/cluster/internal/mlflow answers it to a user (UserSampleReason). */
const NOT_DEPLOYED = "MLflow is not deployed on this cluster. A cluster-admin sets it up.";
const mlflowNotDeployed = () => jsonResponse({ project: "team-a", available: false, reason: NOT_DEPLOYED, samples: [] });

describe("the MLflow sample data step while MLflow is not available", () => {
  it("is disabled with the samples read's reason and who sets MLflow up", async () => {
    stubUserApi({
      "/api/resources/projects/capabilities": capabilities,
      "/api/resources/samples/mlflow": mlflowNotDeployed,
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const samples = await within(region).findByRole("checkbox", { name: "MLflow sample data" });
    // The reason shows only once the user's role allows the step: the block, not RBAC, disables it.
    expect(await within(region).findByText(NOT_DEPLOYED)).toBeInTheDocument();
    expect(samples).toBeDisabled();
    expect(within(region).queryByText("Example data in the project's MLflow workspace.", { exact: false })).toBeNull();
  });

  it("waits, without a claim, while the samples are not read yet, and shows the read's error with Try again when it failed", async () => {
    stubUserApi({
      "/api/resources/projects/capabilities": capabilities,
      "/api/resources/samples/mlflow": () => new Promise<Response>(() => {}),
    });
    const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
    let region = await card();
    expect(await within(region).findByText("Checking whether MLflow is available.")).toBeInTheDocument();
    expect(within(region).getByRole("checkbox", { name: "MLflow sample data" })).toBeDisabled();
    expect(within(region).queryByText(/MLflow is not/)).toBeNull();
    unmount();

    stubUserApi({
      "/api/resources/projects/capabilities": capabilities,
      "/api/resources/samples/mlflow": () => jsonResponse({ error: "The API server did not answer.", errorCode: "unavailable" }, 503),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    region = await card();
    expect(await within(region).findByText(/Cannot check whether MLflow is available: The API server did not answer\./)).toBeInTheDocument();
    expect(within(region).queryByText("Checking whether MLflow is available.")).toBeNull();
    expect(within(region).getByRole("button", { name: "Try again" })).toBeInTheDocument();
    expect(within(region).getByRole("checkbox", { name: "MLflow sample data" })).toBeDisabled();
    expect(within(region).queryByText(/MLflow is not/)).toBeNull();
  });

  it("is offered while MLflow is available", async () => {
    stubUserApi({ "/api/resources/projects/capabilities": capabilities });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const samples = await within(region).findByRole("checkbox", { name: "MLflow sample data" });
    await waitFor(() => expect(samples).not.toBeDisabled());
    expect(within(region).getByText(/Example data in the project's MLflow workspace\./)).toBeInTheDocument();
  });

  it("disables Resume, with why, when every step it would run cannot be set up now", async () => {
    const failed = recordedRun("failed", {
      projectRecipe: { project: "team-a", projectUid: "u", steps: ["mlflow-samples"] },
      steps: [{ id: "mlflow-samples", title: "MLflow sample data", status: "failed", errorCode: "prerequisites", message: `${NOT_DEPLOYED} Nothing was changed.`, typicalSeconds: 60, maxSeconds: 900 }],
      stopReason: `Step 1 of 1 (MLflow sample data) failed: ${NOT_DEPLOYED} Nothing was changed.`,
    });
    stubUserApi({
      "/api/resources/projects/capabilities": capabilities,
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: failed })),
      "/api/resources/samples/mlflow": mlflowNotDeployed,
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText(`Resume cannot set up MLflow sample data now. ${NOT_DEPLOYED}`)).toBeInTheDocument();
    expect(within(region).getByRole("button", { name: "Resume" })).toHaveAttribute("aria-disabled", "true");
  });

  it("keeps Resume offered, saying which step cannot be set up, while another step it would run can", async () => {
    const failed = recordedRun("failed", {
      projectRecipe: { project: "team-a", projectUid: "u", steps: ["mlflow-samples", "workbench"] },
      steps: [{ id: "mlflow-samples", title: "MLflow sample data", status: "failed", errorCode: "prerequisites", message: `${NOT_DEPLOYED} Nothing was changed.`, typicalSeconds: 60, maxSeconds: 900 },
        { id: "workbench", title: "Workbench", status: "pending", typicalSeconds: 30, maxSeconds: 900 }],
      stopReason: `Step 1 of 2 (MLflow sample data) failed: ${NOT_DEPLOYED} Nothing was changed.`,
    });
    stubUserApi({
      "/api/resources/projects/capabilities": capabilities,
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: failed })),
      "/api/resources/samples/mlflow": mlflowNotDeployed,
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText(`Resume cannot set up MLflow sample data now. ${NOT_DEPLOYED}`)).toBeInTheDocument();
    expect(within(region).getByRole("button", { name: "Resume" })).not.toHaveAttribute("aria-disabled", "true");
  });

  it("says nothing next to Resume while the samples are not read yet, or when the MLflow step was done", async () => {
    const failed = recordedRun("failed", {
      projectRecipe: { project: "team-a", projectUid: "u", steps: ["mlflow-samples"] },
      steps: [{ id: "mlflow-samples", title: "MLflow sample data", status: "failed", typicalSeconds: 60, maxSeconds: 900 }],
    });
    stubUserApi({
      "/api/resources/projects/capabilities": capabilities,
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: failed })),
      "/api/resources/samples/mlflow": () => new Promise<Response>(() => {}),
    });
    const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
    let region = await card();
    expect(await within(region).findByRole("button", { name: "Resume" })).toBeInTheDocument();
    expect(await within(region).findByText("Checking whether MLflow is available.")).toBeInTheDocument();
    expect(within(region).queryByText(/Resume cannot set up/)).toBeNull();
    expect(within(region).getByRole("button", { name: "Resume" })).not.toHaveAttribute("aria-disabled", "true");
    unmount();

    const done = recordedRun("failed", {
      projectRecipe: { project: "team-a", projectUid: "u", steps: ["mlflow-samples", "workbench"] },
      steps: [{ id: "mlflow-samples", title: "MLflow sample data", status: "success", typicalSeconds: 60, maxSeconds: 900 },
        { id: "workbench", title: "Workbench", status: "failed", typicalSeconds: 30, maxSeconds: 900 }],
    });
    stubUserApi({
      "/api/resources/projects/capabilities": capabilities,
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: done })),
      "/api/resources/samples/mlflow": mlflowNotDeployed,
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    region = await card();
    expect(await within(region).findByText(NOT_DEPLOYED)).toBeInTheDocument();
    expect(within(region).getByRole("button", { name: "Resume" })).not.toHaveAttribute("aria-disabled", "true");
    expect(within(region).queryByText(/Resume cannot set up/)).toBeNull();
  });
});
