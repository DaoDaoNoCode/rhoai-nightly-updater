import { describe, expect, it } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";

import { UserProjectView } from "./UserProjectView";
import { projectRecipe, projectStatus, stubUserApi } from "../../test/userFixtures";
import { jsonResponse } from "../../test/apiStub";
import { contract } from "../../test/contract";
import type { CatalogModel, ModelExposures, ModelState, PlaygroundStatus, ProjectCapabilities, ProjectStorageStatus, RecipeRun, WorkbenchState, WorkbenchStatus } from "../../types";

// The rc.2 sweep of a user's project view: a control is offered only when
// its action would not be refused by state the page already read, and a
// part that has no answer yet says so instead of a reason.

const card = () => screen.findByRole("region", { name: "Run a recipe in this project" });

/** team-a's workbench read with the workbench deleted, its storage as given. */
function withoutWorkbench(storage: NonNullable<WorkbenchState["storage"]>): WorkbenchStatus {
  const wb = contract.workbenchUser("team-a");
  wb.items = (wb.items ?? []).map((i) => ({ ...i, deployed: false, ready: false, state: undefined, url: undefined, storage }));
  return wb;
}

const FOREIGN_STORAGE = "Storage nightly-workbench-storage in team-a already exists and was not created by this tool, so it is not used for the workbench. Delete or rename it in the dashboard, then set up again.";
const KEPT_IN_USE = "Storage nightly-workbench-storage is used by workbench other-wb; a new workbench could not mount it (single-node storage). Remove it from other-wb in the dashboard first.";

describe("the workbench's actions follow its setup's and its delete's own checks", () => {
  it("disables Set up workbench, with the setup's reason, when the project's storage is not this tool's", async () => {
    stubUserApi({ "/api/resources/workbench": () => jsonResponse(withoutWorkbench({ name: "nightly-workbench-storage", managedByTool: false, setupBlockedReason: FOREIGN_STORAGE })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const workbench = await screen.findByRole("region", { name: "Workbench" });
    const setUp = await within(workbench).findByRole("button", { name: "Set up workbench" });
    await waitFor(() => expect(setUp).toHaveAttribute("aria-disabled", "true"));
    expect(within(workbench).getByText(FOREIGN_STORAGE)).toBeInTheDocument();
    // No claim of what Set up creates: it would not.
    expect(within(workbench).getByText("No workbench of this tool in team-a.")).toBeInTheDocument();
    expect(within(workbench).queryByText(/20Gi of storage/)).toBeNull();
  });

  it("disables Set up workbench and Delete storage while the kept storage is mounted elsewhere, saying it once", async () => {
    stubUserApi({ "/api/resources/workbench": () => jsonResponse(withoutWorkbench({ name: "nightly-workbench-storage", managedByTool: true, usedBy: ["workbench other-wb"], setupBlockedReason: KEPT_IN_USE })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const workbench = await screen.findByRole("region", { name: "Workbench" });
    const del = await within(workbench).findByRole("button", { name: "Delete storage" });
    await waitFor(() => expect(del).toHaveAttribute("aria-disabled", "true"));
    expect(within(workbench).getByRole("button", { name: "Set up workbench" })).toHaveAttribute("aria-disabled", "true");
    expect(within(workbench).getByText(KEPT_IN_USE)).toBeInTheDocument();
    expect(within(workbench).queryByText(/remove it from that workbench in the dashboard first/)).toBeNull();
  });

  it("offers Delete storage, and Set up with the kept storage, when nothing else mounts it", async () => {
    stubUserApi({ "/api/resources/workbench": () => jsonResponse(withoutWorkbench({ name: "nightly-workbench-storage", managedByTool: true, size: "20Gi" })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const workbench = await screen.findByRole("region", { name: "Workbench" });
    const del = await within(workbench).findByRole("button", { name: "Delete storage" });
    await waitFor(() => expect(del).not.toHaveAttribute("aria-disabled", "true"));
    expect(within(workbench).getByRole("button", { name: "Set up workbench" })).not.toHaveAttribute("aria-disabled", "true");
    expect(within(workbench).getByText(/the kept storage nightly-workbench-storage with its files/)).toBeInTheDocument();
  });

  it("does not let Delete tick storage that another workbench mounts, and offers no storage choice for storage this tool did not create", async () => {
    const inUse = contract.workbenchUser("team-a");
    inUse.items = (inUse.items ?? []).map((i) => ({ ...i, storage: { ...i.storage!, usedBy: ["pod copy-files"] } }));
    const api = stubUserApi({ "/api/resources/workbench": () => jsonResponse(inUse) });
    const shown = render(<UserProjectView project="team-a" refreshKey={0} />);
    let workbench = await screen.findByRole("region", { name: "Workbench" });
    let del = within(workbench).getByRole("button", { name: "Delete" });
    await waitFor(() => expect(del).not.toHaveAttribute("aria-disabled", "true"));
    fireEvent.click(del);
    let dialog = await screen.findByRole("dialog", { name: /Delete the workbench in team-a/ });
    const box = within(dialog).getByRole("checkbox", { name: /Also delete its storage nightly-workbench-storage/ });
    expect(box).toBeDisabled();
    expect(within(dialog).getByText("Storage nightly-workbench-storage is used by pod copy-files; remove it from that pod in the dashboard first.")).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(api.bodies["POST /api/resources/workbench/stream"]).toEqual([{ action: "teardown", project: "team-a" }]));
    shown.unmount();

    const foreign = contract.workbenchUser("team-a");
    foreign.items = (foreign.items ?? []).map((i) => ({ ...i, storage: { ...i.storage!, managedByTool: false } }));
    stubUserApi({ "/api/resources/workbench": () => jsonResponse(foreign) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    workbench = await screen.findByRole("region", { name: "Workbench" });
    del = within(workbench).getByRole("button", { name: "Delete" });
    await waitFor(() => expect(del).not.toHaveAttribute("aria-disabled", "true"));
    fireEvent.click(del);
    dialog = await screen.findByRole("dialog", { name: /Delete the workbench in team-a/ });
    expect(within(dialog).queryByRole("checkbox")).toBeNull();
    expect(within(dialog).getByText("Workbench nightly-workbench in team-a; its storage nightly-workbench-storage, which this tool did not create, stays")).toBeInTheDocument();
  });
});

describe("the recipe's workbench step", () => {
  it("is disabled with the setup's own reason when the workbench part cannot be set up", async () => {
    stubUserApi({ "/api/resources/workbench": () => jsonResponse(withoutWorkbench({ name: "nightly-workbench-storage", managedByTool: false, setupBlockedReason: FOREIGN_STORAGE })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const step = await within(region).findByRole("checkbox", { name: "Workbench" });
    expect(await within(region).findByText(FOREIGN_STORAGE)).toBeInTheDocument();
    expect(step).toBeDisabled();
  });

  it("is disabled with the plan's problem when there is no plan", async () => {
    const wb = contract.workbenchUser("team-a");
    wb.items = [];
    wb.plan = undefined;
    wb.planProblem = "No workbench image is offered in the dashboard.";
    stubUserApi({ "/api/resources/workbench": () => jsonResponse(wb) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText("No workbench image is offered in the dashboard.")).toBeInTheDocument();
    expect(within(region).getByRole("checkbox", { name: "Workbench" })).toBeDisabled();
  });

  it("says a workbench this tool did not create is not changed, rather than set up", async () => {
    const wb = contract.workbenchUser("team-a");
    wb.items = (wb.items ?? []).map((i) => ({ ...i, managedByTool: false }));
    stubUserApi({ "/api/resources/workbench": () => jsonResponse(wb) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText("Project team-a has a workbench nightly-workbench that this tool did not create; the recipe does not change it.")).toBeInTheDocument();
    expect(within(region).getByRole("checkbox", { name: "Workbench" })).toBeDisabled();
  });

  it("waits without a claim while the workbench is read, and shows the read's error with Try again when it fails", async () => {
    let answer: () => Promise<Response> | Response = () => new Promise<Response>(() => {});
    stubUserApi({ "/api/resources/workbench": () => answer() });
    const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
    let region = await card();
    expect(await within(region).findByText("Checking the workbench.")).toBeInTheDocument();
    expect(within(region).getByRole("checkbox", { name: "Workbench" })).toBeDisabled();
    unmount();

    let calls = 0;
    answer = () => {
      calls++;
      return calls === 1 ? jsonResponse({ error: "The API server did not answer.", errorCode: "unavailable" }, 503) : jsonResponse(withoutWorkbench({ name: "nightly-workbench-storage", managedByTool: true }));
    };
    render(<UserProjectView project="team-a" refreshKey={0} />);
    region = await card();
    expect(await within(region).findByText(/Cannot check the workbench: The API server did not answer\./)).toBeInTheDocument();
    fireEvent.click(within(region).getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(within(region).queryByText(/Cannot check the workbench/)).toBeNull());
    expect(calls).toBeGreaterThan(1);
  });
});

const CATALOG: CatalogModel[] = [
  { name: "smollm2-135m-instruct", displayName: "SmolLM2 135M Instruct (CPU)", uri: "hf://x", cpu: "2", memoryRequest: "4Gi", memory: "5Gi", type: "chat", useCase: "Chat (smoke test)", description: "", args: "", downloadSize: "270 MB" },
  { name: "qwen35-0-8b", displayName: "Qwen3.5 0.8B (CPU)", uri: "hf://y", cpu: "4", memoryRequest: "6Gi", memory: "8Gi", type: "chat", useCase: "Chat", description: "", args: "", downloadSize: "1.0 GB", default: true },
];

const INTERNAL: ModelExposures = {
  project: "team-a", model: "qwen35-0-8b", default: "internal", authReady: false, capacity: "fits",
  options: [{ key: "internal", exposure: "internal", title: "Only inside the cluster", description: "No outside address.", available: true }],
};

/** team-a with one model of the catalog, qwen35-0-8b, in the shape given. */
function withQwen(qwen: Partial<ModelState>) {
  const st = projectStatus("team-a");
  const base = st.models!.find((m) => m.name === "qwen35-0-8b")!;
  return { ...st, modelCatalog: CATALOG, models: [{ ...base, ...qwen }] };
}

const qwenRow = async () => {
  const models = await screen.findByRole("region", { name: "Models" });
  return { models, row: (await within(models).findByText("Qwen3.5 0.8B (CPU)")).closest("tr") as HTMLElement };
};

describe("a user's models", () => {
  it("disables Delete of a model published to Models as a Service, saying who unpublishes it", async () => {
    stubUserApi({ "/api/resources/status": () => jsonResponse(withQwen({ maasPublished: true, exposure: "maas" })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const { models, row } = await qwenRow();
    const del = within(row).getByRole("button", { name: "Delete" });
    await waitFor(() => expect(del).toHaveAttribute("aria-disabled", "true"));
    expect(within(models).getByText("qwen35-0-8b in team-a is published to Models as a Service. A cluster-admin unpublishes it first.")).toBeInTheDocument();
  });

  it("names the token objects a delete removes only when this tool made them", async () => {
    for (const [qwen, change] of [
      [{ exposure: "internal", tokenAuthOff: true }, "Model qwen35-0-8b in team-a"],
      [{ tokenSecret: "qwen35-0-8b-sa-token", tokenServiceAccount: "qwen35-0-8b-sa" }, "Model qwen35-0-8b in team-a, with its token Secret qwen35-0-8b-sa-token and ServiceAccount qwen35-0-8b-sa"],
      [{}, "Model qwen35-0-8b in team-a, with any token objects it owns"],
    ] as [Partial<ModelState>, string][]) {
      stubUserApi({ "/api/resources/status": () => jsonResponse(withQwen(qwen)) });
      const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
      const { row } = await qwenRow();
      const del = within(row).getByRole("button", { name: "Delete" });
      await waitFor(() => expect(del).not.toHaveAttribute("aria-disabled", "true"));
      fireEvent.click(del);
      const dialog = await screen.findByRole("dialog", { name: /Delete Qwen3.5 0.8B \(CPU\) in team-a/ });
      expect(within(dialog).getByText(change)).toBeInTheDocument();
      expect(within(dialog).queryByText(/if it has them/)).toBeNull();
      unmount();
    }
  });

  it("does not offer to deploy here, in the empty text, while Deploy a model is not offered", async () => {
    stubUserApi({ "/api/resources/status": () => jsonResponse({ ...projectStatus("team-a"), models: [], inferenceServices: [], modelCatalog: [] }) });
    const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
    let models = await screen.findByRole("region", { name: "Models" });
    expect(await within(models).findByText("No models in team-a. Add one in the RHOAI dashboard, or ask a cluster-admin to set one up here.")).toBeInTheDocument();
    unmount();

    stubUserApi({ "/api/resources/status": () => jsonResponse({ ...projectStatus("team-a"), models: [], inferenceServices: [], modelCatalog: CATALOG }) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    models = await screen.findByRole("region", { name: "Models" });
    expect(await within(models).findByText("No models in team-a. Deploy a small CPU model of this tool's catalog here, or add one in the RHOAI dashboard.")).toBeInTheDocument();
  });

  it("opens Deploy on a model the setup accepts, and disables it for one the setup here refuses, with why", async () => {
    stubUserApi({
      "/api/resources/status": () => jsonResponse(withQwen({ exposure: "default-gateway" })),
      "/api/resources/models/exposures": () => jsonResponse(INTERNAL),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const models = await screen.findByRole("region", { name: "Models" });
    const deploy = await within(models).findByRole("button", { name: "Deploy a model" });
    await waitFor(() => expect(deploy).not.toHaveAttribute("aria-disabled", "true"));
    fireEvent.click(deploy);
    const dialog = await screen.findByRole("dialog", { name: "Deploy a model in team-a" });
    // The catalog's default (qwen) is refused here: it opens on the first model the setup accepts, ready to deploy.
    expect(within(dialog).getByRole("combobox", { name: "Model" })).toHaveValue("smollm2-135m-instruct");
    await waitFor(() => expect(within(dialog).getByRole("button", { name: "Deploy" })).toBeEnabled());
    // Choosing the refused model disables Deploy, with why.
    fireEvent.change(within(dialog).getByRole("combobox", { name: "Model" }), { target: { value: "qwen35-0-8b" } });
    expect(await within(dialog).findByText("qwen35-0-8b in team-a is reached through a gateway, which a cluster-admin manages.")).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Deploy" })).toBeDisabled();
  });

  it("does not offer the recipe's model step a model in the project that the step would refuse", async () => {
    stubUserApi({ "/api/resources/status": () => jsonResponse(withQwen({ managedByTool: false })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const step = await within(region).findByRole("checkbox", { name: "Model" });
    await waitFor(() => expect(step).not.toBeDisabled());
    fireEvent.click(step);
    const select = await within(region).findByRole("combobox");
    const qwen = within(select).getByRole("option", { name: /Qwen3.5 0.8B \(CPU\)/ }) as HTMLOptionElement;
    expect(qwen.disabled).toBe(true);
    expect(qwen.textContent).toBe("Qwen3.5 0.8B (CPU) (Project team-a already has a model named qwen35-0-8b that this tool did not create; it is left unchanged.)");
    // It does not default to it.
    expect(select).toHaveValue("smollm2-135m-instruct");
  });
});

/** team-a without a playground, with its ready chat model, as given. */
function noPlayground(overrides: Partial<PlaygroundStatus> = {}): PlaygroundStatus {
  return { ...contract.playground("team-a"), items: [], ...overrides };
}

const OPERATOR_NOT_READY = "The playground's operator is not ready.";

describe("the playground's Set up and the recipe's playground step", () => {
  it("are disabled while the playground's operator is not ready, with why", async () => {
    stubUserApi({ "/api/resources/playground": () => jsonResponse(noPlayground({ operatorReady: "False" })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const part = await screen.findByRole("region", { name: "Playground" });
    const setUp = await within(part).findByRole("button", { name: "Set up playground" });
    await waitFor(() => expect(setUp).toHaveAttribute("aria-disabled", "true"));
    expect(within(part).getByText(OPERATOR_NOT_READY)).toBeInTheDocument();
    const region = await card();
    expect(within(region).getByText(OPERATOR_NOT_READY)).toBeInTheDocument();
    expect(within(region).getByRole("checkbox", { name: "Playground" })).toBeDisabled();
  });

  it("are disabled while Gen AI studio is not running", async () => {
    stubUserApi({ "/api/resources/playground": () => jsonResponse(noPlayground({ genAiUi: "unavailable" })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const part = await screen.findByRole("region", { name: "Playground" });
    await waitFor(() => expect(within(part).getByRole("button", { name: "Set up playground" })).toHaveAttribute("aria-disabled", "true"));
    expect(within(await card()).getByText("The dashboard's Gen AI studio is not running yet. Wait until it is.")).toBeInTheDocument();
  });

  it("are offered while the operator's readiness is unknown (no claim)", async () => {
    stubUserApi({ "/api/resources/playground": () => jsonResponse(noPlayground({ operatorReady: undefined, genAiUi: undefined })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const part = await screen.findByRole("region", { name: "Playground" });
    await waitFor(() => expect(within(part).getByRole("button", { name: "Set up playground" })).not.toHaveAttribute("aria-disabled", "true"));
    const region = await card();
    await waitFor(() => expect(within(region).getByRole("checkbox", { name: "Playground" })).not.toBeDisabled());
  });

  it("claim nothing about the models when they could not be read: the read's problem, with Try again", async () => {
    stubUserApi({ "/api/resources/playground": () => jsonResponse(noPlayground({ models: [], modelsProblem: "The dashboard's gen-ai API did not answer." })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const part = await screen.findByRole("region", { name: "Playground" });
    expect(await within(part).findByText("Cannot read the models the playground can use")).toBeInTheDocument();
    expect(within(part).queryByText(/It needs a ready chat model/)).toBeNull();
    expect(within(part).queryByRole("button", { name: "Set up playground" })).toBeNull();
    const region = await card();
    expect(within(region).getByText(/Cannot check which models the playground can use: The dashboard's gen-ai API did not answer\./)).toBeInTheDocument();
    expect(within(region).queryByText("Needs a chat model the playground can reach.")).toBeNull();
    expect(within(region).getByRole("button", { name: "Try again" })).toBeInTheDocument();
  });

  it("the recipe's step shows the playground read's error with Try again, not Checking", async () => {
    stubUserApi({ "/api/resources/playground": () => jsonResponse({ error: "The API server did not answer.", errorCode: "unavailable" }, 503) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText(/Cannot check which models the playground can use: The API server did not answer\./)).toBeInTheDocument();
    expect(within(region).queryByText("Checking which models the playground can use.")).toBeNull();
    expect(within(region).getByRole("checkbox", { name: "Playground" })).toBeDisabled();
  });

  it("the recipe's step says a playground this tool did not set up is not changed, rather than set up", async () => {
    const pg = contract.playground("team-a");
    pg.items = (pg.items ?? []).map((i) => ({ ...i, managedByTool: false }));
    stubUserApi({ "/api/resources/playground": () => jsonResponse(pg) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText("Project team-a already has a playground that this tool did not set up; the recipe does not change it.")).toBeInTheDocument();
    expect(within(region).getByRole("checkbox", { name: "Playground" })).toBeDisabled();
  });
});

/** team-a's S3 storage read, as given. */
function storageOf(overrides: Partial<ProjectStorageStatus>): ProjectStorageStatus {
  return { ...contract.projectStorageUser("team-a"), ...overrides };
}

/** Capabilities with the storage's Repair refused (an editor). */
function editorCaps(): ProjectCapabilities {
  const caps = contract.capabilitiesUser("team-a");
  caps.actions["project-s3.repair"] = { ...caps.actions["project-s3.repair"], allowed: false, reason: "Ask an admin of project team-a.", code: "missing_permissions" };
  return caps;
}

describe("the recipe's S3 storage and pipeline server steps", () => {
  it("are disabled, with why, while the storage is being deleted, not this tool's, starting or in need of a repair", async () => {
    for (const [storage, why, caps] of [
      [{ terminating: true, ready: false, readyForPipelineServer: false }, "The S3 storage of team-a is being deleted. The recipe can set it up once it is gone.", undefined],
      [{ managedByTool: false, readyForPipelineServer: false }, "Project team-a has S3 storage objects this tool did not record; the recipe does not change them.", undefined],
      [{ ready: false, readyForPipelineServer: false }, "The S3 storage of team-a is still starting.", undefined],
      [{ ready: false, readyForPipelineServer: false, missing: ["Service nightly-s3"] }, "The S3 storage of team-a needs a repair: run Repair under S3 storage below.", undefined],
      [{ ready: false, readyForPipelineServer: false, missing: ["Service nightly-s3"] }, "The S3 storage of team-a needs a repair, which an admin of team-a runs.", editorCaps()],
    ] as [Partial<ProjectStorageStatus>, string, ProjectCapabilities | undefined][]) {
      stubUserApi({
        "/api/resources/project-s3": () => jsonResponse(storageOf(storage)),
        ...(caps ? { "/api/resources/projects/capabilities": () => jsonResponse(caps) } : {}),
      });
      const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
      const region = await card();
      expect(await within(region).findByText(why)).toBeInTheDocument();
      unmount();
    }
  });

  it("the S3 storage step shows the read's error with Try again", async () => {
    stubUserApi({ "/api/resources/project-s3": () => jsonResponse({ error: "The API server did not answer.", errorCode: "unavailable" }, 503) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText(/Cannot check the project's S3 storage: The API server did not answer\./)).toBeInTheDocument();
    expect(within(region).getByRole("checkbox", { name: "Project S3 storage" })).toBeDisabled();
  });

  it("the pipeline server step says a pipeline server on the shared storage, or someone else's, is not changed, rather than set up", async () => {
    const st = projectStatus("team-a");
    for (const [server, why] of [
      [{ managedByTool: true, projectStorage: false }, "The pipeline server in team-a uses the cluster's shared S3 storage and stays on it; a cluster-admin manages it."],
      [{ managedByTool: false }, "Project team-a already has a pipeline server (dspa) that this tool did not set up; the recipe does not change it."],
    ] as [Record<string, unknown>, string][]) {
      stubUserApi({ "/api/resources/status": () => jsonResponse({ ...st, pipelineServers: [{ ...st.pipelineServers![0], ...server }] }) });
      const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
      const region = await card();
      expect(await within(region).findByText(why)).toBeInTheDocument();
      expect(within(region).getByRole("checkbox", { name: "Pipeline server (on the project's S3 storage)" })).toBeDisabled();
      unmount();
    }
  });
});

describe("the Pipelines part before a pipeline server", () => {
  it("does not promise a pipeline server on storage this tool did not create, or on storage being deleted", async () => {
    const st = { ...projectStatus("team-a"), pipelineServers: [] };
    stubUserApi({ "/api/resources/status": () => jsonResponse(st), "/api/resources/project-s3": () => jsonResponse(storageOf({ managedByTool: false, readyForPipelineServer: false })) });
    const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
    let pipelines = await screen.findByRole("region", { name: "Pipelines" });
    expect(await within(pipelines).findByText("No pipeline server in team-a. Its S3 storage objects were not created by this tool, so no pipeline server is set up on them here. Add one in the RHOAI dashboard, or ask a cluster-admin to set one up here.")).toBeInTheDocument();
    unmount();

    stubUserApi({ "/api/resources/status": () => jsonResponse(st), "/api/resources/project-s3": () => jsonResponse(storageOf({ terminating: true, readyForPipelineServer: false })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    pipelines = await screen.findByRole("region", { name: "Pipelines" });
    expect(await within(pipelines).findByText(/^No pipeline server in team-a\. The project's S3 storage is being deleted; once it is set up again and ready, its pipeline server can be set up here\./)).toBeInTheDocument();
  });
});

const NOT_READY = "MLflow is not ready.";

/** A run of team-a by the user, ended as given, with these steps. */
function run(state: RecipeRun["state"], steps: RecipeRun["steps"]): RecipeRun {
  return {
    id: "0123456789abcdef", operationId: "fedcba9876543210", bootId: "b", user: "dev-user", startedAt: "2026-11-26T10:00:00Z", state,
    recipe: {} as RecipeRun["recipe"], projectRecipe: { project: "team-a", projectUid: "u", steps: steps.map((s) => s.id) }, steps,
  };
}

describe("Clean up and Resume of a recorded run", () => {
  it("disables Clean up while MLflow cannot take the removal of its sample data, which Clean up starts with", async () => {
    const done = run("failed", [
      { id: "workbench", title: "Workbench", status: "success", typicalSeconds: 30, maxSeconds: 900 },
      { id: "mlflow-samples", title: "MLflow sample data", status: "success", typicalSeconds: 60, maxSeconds: 900 },
    ]);
    stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: done, cleanup: ["workbench", "mlflow-samples"] })),
      "/api/resources/samples/mlflow": () => jsonResponse({ project: "team-a", available: false, reason: NOT_READY, samples: [] }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText("Clean up cannot remove MLflow sample data now. MLflow is not ready. Clean up starts with it, so it would remove nothing.")).toBeInTheDocument();
    expect(within(region).getByRole("button", { name: "Clean up" })).toHaveAttribute("aria-disabled", "true");
  });

  it("offers Clean up while MLflow is available, or when the run added no sample data", async () => {
    const done = run("failed", [{ id: "workbench", title: "Workbench", status: "success", typicalSeconds: 30, maxSeconds: 900 }]);
    stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: done, cleanup: ["workbench"] })),
      "/api/resources/samples/mlflow": () => jsonResponse({ project: "team-a", available: false, reason: NOT_READY, samples: [] }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    const cleanup = await within(region).findByRole("button", { name: "Clean up" });
    await waitFor(() => expect(within(region).getByText(NOT_READY)).toBeInTheDocument());
    expect(cleanup).not.toHaveAttribute("aria-disabled", "true");
    expect(within(region).queryByText(/Clean up cannot remove/)).toBeNull();
  });

  it("disables Resume, with why, when the user may no longer run a step of the run, a done one too", async () => {
    const caps = contract.capabilitiesUser("team-a");
    caps.actions["project-s3.setup"] = { ...caps.actions["project-s3.setup"], allowed: false, reason: "Ask an admin of project team-a to give you the admin role there.", code: "missing_permissions" };
    const stopped = run("stopped", [
      { id: "project-s3", title: "Project S3 storage", status: "success", typicalSeconds: 60, maxSeconds: 600 },
      { id: "workbench", title: "Workbench", status: "pending", typicalSeconds: 30, maxSeconds: 900 },
    ]);
    stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: stopped, cleanup: ["project-s3"] })),
      "/api/resources/projects/capabilities": () => jsonResponse(caps),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText("Resume cannot run now: every step of the run is checked again, and some are refused. Project S3 storage: Ask an admin of project team-a to give you the admin role there.")).toBeInTheDocument();
    expect(within(region).getByRole("button", { name: "Resume" })).toHaveAttribute("aria-disabled", "true");
  });

  it("keeps Resume offered while what the user may do is still being checked", async () => {
    const stopped = run("stopped", [{ id: "workbench", title: "Workbench", status: "pending", typicalSeconds: 30, maxSeconds: 900 }]);
    stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: stopped })),
      "/api/resources/projects/capabilities": () => new Promise<Response>(() => {}),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByRole("button", { name: "Resume" })).not.toHaveAttribute("aria-disabled", "true");
    expect(within(region).queryByText(/Resume cannot run now/)).toBeNull();
  });

  it("tells another member who can finish their run, without naming them", async () => {
    stubUserApi({ "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { run: { ...run("stopped", []), user: "" }, blockedByOtherRun: true })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText("Whoever started it (a member of this project) or a cluster-admin can resume it or clean it up. Then you can start a new run here.")).toBeInTheDocument();
    expect(within(region).queryByText(/Ask them/)).toBeNull();
  });
});

describe("Clean up while MLflow is not deployed", () => {
  it("is offered, and its preview says the sample data cannot be reached and is skipped", async () => {
    const done = run("failed", [
      { id: "workbench", title: "Workbench", status: "success", typicalSeconds: 30, maxSeconds: 900 },
      { id: "mlflow-samples", title: "MLflow sample data", status: "success", typicalSeconds: 60, maxSeconds: 900 },
    ]);
    stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: done, cleanup: ["workbench", "mlflow-samples"] })),
      "/api/resources/samples/mlflow": () => jsonResponse({ project: "team-a", available: false, notDeployed: true, reason: "MLflow is not deployed on this cluster. A cluster-admin sets it up.", samples: [] }),
      "POST /api/recipes/project/cleanup": () => jsonResponse({ remove: ["workbench"], unchanged: { "mlflow-samples": "cannot be reached while MLflow is not deployed; skipped" } }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    await waitFor(() => expect(within(region).getByText("MLflow is not deployed on this cluster. A cluster-admin sets it up.")).toBeInTheDocument());
    const cleanup = within(region).getByRole("button", { name: "Clean up" });
    expect(cleanup).not.toHaveAttribute("aria-disabled", "true");
    expect(within(region).queryByText(/Clean up cannot remove/)).toBeNull();
    fireEvent.click(cleanup);
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Left unchanged: MLflow sample data (cannot be reached while MLflow is not deployed; skipped).")).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Clean up" })).not.toBeDisabled();
  });
});

describe("Clean up of a run whose only parts are skipped", () => {
  it("says nothing can be removed now and what Clean up does, keeps it enabled, and confirms that nothing is removed", async () => {
    const done = run("succeeded", [{ id: "mlflow-samples", title: "MLflow sample data", status: "success", typicalSeconds: 60, maxSeconds: 900 }]);
    const api = stubUserApi({
      "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: done, cleanup: ["mlflow-samples"] })),
      "/api/resources/samples/mlflow": () => jsonResponse({ project: "team-a", available: false, notDeployed: true, reason: "MLflow is not deployed on this cluster. A cluster-admin sets it up.", samples: [] }),
      "POST /api/recipes/project/cleanup": (_url: string, init?: RequestInit) => typeof init?.body === "string" && (JSON.parse(init.body) as { preview?: boolean }).preview === true
        ? jsonResponse({ remove: [], unchanged: { "mlflow-samples": "cannot be reached while MLflow is not deployed; skipped" } })
        : jsonResponse({ runId: "1123456789abcdef" }, 202),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    await waitFor(() => expect(within(region).getByText("MLflow is not deployed on this cluster. A cluster-admin sets it up.")).toBeInTheDocument());
    fireEvent.click(within(region).getByRole("button", { name: "Clean up" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Nothing can be removed from team-a right now: each part below is gone or cannot be reached. Clean up checks them again when it runs: if one can be removed by then, it stops and asks you to review Clean up again; otherwise it skips them and finishes, so it is no longer offered for this run.")).toBeInTheDocument();
    expect(within(dialog).queryByText("This removes from team-a:")).toBeNull();
    expect(within(dialog).getByText("Left unchanged: MLflow sample data (cannot be reached while MLflow is not deployed; skipped).")).toBeInTheDocument();
    const confirm = within(dialog).getByRole("button", { name: "Clean up" });
    expect(confirm).not.toBeDisabled();
    fireEvent.click(confirm);
    await waitFor(() => expect(api.bodies["POST /api/recipes/project/cleanup"]).toEqual([
      { project: "team-a", runId: "0123456789abcdef", preview: true },
      // An empty confirmRemove: the server refuses if anything became removable since.
      { project: "team-a", runId: "0123456789abcdef", confirmRemove: [] },
    ]));
  });
});

describe("a clean-up that skipped a part", () => {
  it("shows the skipped step as neither done nor failed, and the run's own outcome", async () => {
    const cleanup: RecipeRun = {
      ...run("succeeded", [
        { id: "mlflow-samples", title: "MLflow sample data", status: "skipped", message: "MLflow is not deployed on this cluster, so this run's sample data cannot be reached and was not checked. Nothing was removed here.", typicalSeconds: 60, maxSeconds: 900 },
        { id: "workbench", title: "Workbench", status: "success", typicalSeconds: 30, maxSeconds: 900 },
      ]),
      projectRecipe: { project: "team-a", projectUid: "u", steps: ["mlflow-samples", "workbench"], cleanup: true },
      stopReason: "Removed Workbench in team-a; skipped MLflow sample data, which this clean-up did not remove (its step says why).",
    };
    stubUserApi({ "/api/recipes/project/run": () => jsonResponse(projectRecipe("team-a", { canControl: true, run: cleanup })) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const region = await card();
    expect(await within(region).findByText(cleanup.stopReason!)).toBeInTheDocument();
    const skipped = document.getElementById("project-recipe-run-mlflow-samples");
    expect(skipped).not.toHaveClass("pf-m-success");
    expect(within(skipped!).getByText(": Skipped")).toBeInTheDocument();
    const removed = document.getElementById("project-recipe-run-workbench");
    expect(removed).toHaveClass("pf-m-success");
    expect(within(removed!).getByText(": Done")).toBeInTheDocument();
  });
});

describe("the MLflow sample data part", () => {
  it("says the samples read's reason as it is, without adding who sets MLflow up to a reason that is not about setting it up", async () => {
    stubUserApi({ "/api/resources/samples/mlflow": () => jsonResponse({ project: "team-a", available: false, reason: NOT_READY, samples: [] }) });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const part = await screen.findByRole("region", { name: "MLflow sample data" });
    expect(await within(part).findByText(NOT_READY)).toBeInTheDocument();
    expect(within(part).queryByText(/A cluster-admin sets this up/)).toBeNull();
  });
});
