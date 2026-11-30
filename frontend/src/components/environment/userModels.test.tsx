import { describe, expect, it } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";

import { UserProjectView } from "./UserProjectView";
import { CLUSTER_ADMIN_MODELS } from "./DeployProjectModel";
import { projectStatus, stubUserApi } from "../../test/userFixtures";
import { jsonResponse } from "../../test/apiStub";
import { contract } from "../../test/contract";
import { sseEvent, sseResponse } from "../../test/utils";
import type { CatalogModel, ModelExposures, PlaygroundStatus, ProjectCapabilities } from "../../types";

// A user's models in one of their projects (non-admin design B6): Deploy a
// model reached only inside the cluster, without token authentication;
// Delete of the tool's model. Through the inference gateway or with token
// authentication a model is a cluster-admin's (the Models tab).

const CATALOG: CatalogModel[] = [
  { name: "smollm2-135m-instruct", displayName: "SmolLM2 135M Instruct (CPU)", uri: "hf://x", cpu: "2", memoryRequest: "4Gi", memory: "5Gi", type: "chat", useCase: "Chat (smoke test)", description: "", args: "", downloadSize: "270 MB" },
  { name: "qwen35-0-8b", displayName: "Qwen3.5 0.8B (CPU)", uri: "hf://y", cpu: "4", memoryRequest: "6Gi", memory: "8Gi", type: "chat", useCase: "Chat", description: "", args: "", downloadSize: "1.0 GB", default: true },
];

function exposures(capacity: "fits" | "may-not-fit" = "fits"): ModelExposures {
  return {
    project: "team-a", model: "qwen35-0-8b", default: "internal", authReady: false, capacity,
    options: [
      { key: "internal", exposure: "internal", title: "Only inside the cluster", description: "No outside address.", available: true, warning: "Calls to the in-cluster address are not authenticated." },
    ],
  };
}

function stub(capacity: "fits" | "may-not-fit" = "fits") {
  return stubUserApi({
    "/api/resources/status": () => jsonResponse({ ...projectStatus("team-a"), modelCatalog: CATALOG }),
    "/api/resources/models/exposures": () => jsonResponse(exposures(capacity)),
  });
}

async function openDeploy() {
  const models = await screen.findByRole("region", { name: "Models" });
  const deploy = await within(models).findByRole("button", { name: "Deploy a model" });
  await waitFor(() => expect(deploy).not.toHaveAttribute("aria-disabled", "true"));
  fireEvent.click(deploy);
  return screen.findByRole("dialog", { name: "Deploy a model in team-a" });
}

describe("a user's models", () => {
  it("deploys inside the cluster without token authentication, and says who deploys the rest", async () => {
    const api = stub();
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const dialog = await openDeploy();
    expect(await within(dialog).findByText("Calls to the in-cluster address are not authenticated.")).toBeInTheDocument();
    expect(within(dialog).getByText(CLUSTER_ADMIN_MODELS)).toBeInTheDocument();
    expect(within(dialog).queryByRole("radio")).not.toBeInTheDocument();
    expect(within(dialog).queryByRole("checkbox", { name: "Require token authentication" })).not.toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Deploy" }));
    await waitFor(() => expect(api.bodies["POST /api/resources/models/project/stream"]).toEqual([{ action: "setup", project: "team-a", model: "qwen35-0-8b", exposure: "internal" }]));
  });

  it("warns when the cluster may not have room for the model", async () => {
    stub("may-not-fit");
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const dialog = await openDeploy();
    expect(await within(dialog).findByText("The cluster may not have room for it")).toBeInTheDocument();
  });

  it("deletes the tool's model after a confirmation", async () => {
    const api = stub();
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const models = await screen.findByRole("region", { name: "Models" });
    const del = await within(models).findByRole("button", { name: "Delete" });
    await waitFor(() => expect(del).not.toHaveAttribute("aria-disabled", "true"));
    fireEvent.click(del);
    const dialog = await screen.findByRole("dialog", { name: /Delete Qwen3.5 0.8B \(CPU\) in team-a/ });
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(api.bodies["POST /api/resources/models/project/stream"]).toEqual([{ action: "teardown", project: "team-a", model: "qwen35-0-8b" }]));
  });

  it("sets up again, in place, a retired model this page can set up; another one is a cluster-admin's", async () => {
    const retired: CatalogModel[] = [
      { name: "qwen25-05b-instruct", displayName: "Qwen2.5 0.5B Instruct (CPU)", uri: "hf://q", cpu: "4", memoryRequest: "6Gi", memory: "8Gi", type: "chat", useCase: "Chat", description: "", args: "", downloadSize: "1.0 GB", retired: true },
      { name: "qwen3-1-7b", displayName: "Qwen3 1.7B (CPU, tool calling)", uri: "hf://r", cpu: "4", memoryRequest: "12Gi", memory: "14Gi", type: "chat", useCase: "Chat", description: "", args: "", downloadSize: "4.1 GB", retired: true },
    ];
    const base = projectStatus("team-a");
    const mine = { deployed: true, ready: true, managedByTool: true, namespace: "team-a", message: "Running" };
    const api = stubUserApi({
      "/api/resources/status": () => jsonResponse({ ...base, modelCatalog: [...CATALOG, ...retired], models: [
        { ...mine, name: "qwen25-05b-instruct", displayName: "Qwen2.5 0.5B Instruct (CPU)", exposure: "internal", tokenAuthOff: true, internalUrl: "http://qwen25.team-a.svc:8000" },
        { ...mine, name: "qwen3-1-7b", displayName: "Qwen3 1.7B (CPU, tool calling)", exposure: "default-gateway", url: "https://inference.example.com/team-a/qwen3-1-7b" },
      ] }),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const models = await screen.findByRole("region", { name: "Models" });
    const rows = await within(models).findAllByRole("row");
    const qwen25 = rows.find((r) => r.textContent?.includes("Qwen2.5"))!;
    const qwen3 = rows.find((r) => r.textContent?.includes("Qwen3 1.7B"))!;
    expect(qwen25).toHaveTextContent("Retired from the catalog");
    expect(within(qwen3).queryByRole("button", { name: "Set up again" })).toBeNull();
    expect(qwen3).toHaveTextContent("A cluster-admin sets it up again on the Models tab.");
    const again = within(qwen25).getByRole("button", { name: "Set up again" });
    await waitFor(() => expect(again).not.toHaveAttribute("aria-disabled", "true"));
    fireEvent.click(again);
    const dialog = await screen.findByRole("dialog", { name: /Set up Qwen2.5 0.5B Instruct \(CPU\) again in team-a/ });
    expect(dialog).toHaveTextContent("set up again in place, with the options of its retired catalog entry (it restarts)");
    fireEvent.click(within(dialog).getByRole("button", { name: "Set up again" }));
    await waitFor(() => expect(api.bodies["POST /api/resources/models/project/stream"]).toEqual([{ action: "setup", project: "team-a", model: "qwen25-05b-instruct", exposure: "internal" }]));
  });

  it("reads the Playground part again when the action ends, so it offers the model just deployed", async () => {
    const stream = sseResponse();
    let deployed = false;
    const playground = (): PlaygroundStatus => ({
      project: "team-a", operatorReady: "True", genAiUi: "available", items: [],
      models: deployed ? [{ name: "qwen35-0-8b", source: "namespace", status: "Running", ready: true, chat: true }] : [],
    });
    const api = stubUserApi({
      "/api/resources/status": () => jsonResponse({ ...projectStatus("team-a"), modelCatalog: CATALOG }),
      "/api/resources/models/exposures": () => jsonResponse(exposures()),
      "/api/resources/playground": () => jsonResponse(playground()),
      "POST /api/resources/models/project/stream": () => stream.response,
    });
    const playgroundReads = () => api.calls.filter((c) => c.startsWith("GET /api/resources/playground")).length;
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const part = await screen.findByRole("region", { name: "Playground" });
    expect(await within(part).findByText("No playground in team-a. It needs a ready chat model in the project; add one in the RHOAI dashboard.")).toBeInTheDocument();
    const dialog = await openDeploy();
    fireEvent.click(within(dialog).getByRole("button", { name: "Deploy" }));
    await waitFor(() => expect(api.bodies["POST /api/resources/models/project/stream"]).toHaveLength(1));
    const before = playgroundReads();
    deployed = true;
    stream.push(sseEvent("model-ready", "success", "The model is ready."));
    stream.push(sseEvent("operation_complete", "success", "Deployed the model."));
    stream.close();
    await waitFor(() => expect(playgroundReads()).toBeGreaterThan(before));
    expect(await within(part).findByRole("button", { name: "Set up playground" })).toBeInTheDocument();
  });

  // The capabilities answer per model (B6 follow-up): a Role that grants one model only.
  const QWEN_DENIED = "Deploy a model in team-a needs permissions your OpenShift account does not have there: patch llminferenceservices.serving.kserve.io qwen35-0-8b. Ask an admin of project team-a to give you the edit role there.";
  const QWEN_DELETE_DENIED = "Delete a model in team-a needs permissions your OpenShift account does not have there: delete llminferenceservices.serving.kserve.io qwen35-0-8b. Ask an admin of project team-a to give you the edit role there.";
  function perModelCaps(): ProjectCapabilities {
    const caps = contract.capabilitiesUser("team-a");
    const refused = (reason: string) => ({ allowed: false, missing: [reason], reason, code: "missing_permissions" });
    caps.actions["models.setup"] = { ...caps.actions["models.setup"], allowed: false, reason: "Deploy a model in team-a needs permissions.", code: "missing_permissions",
      targets: { "smollm2-135m-instruct": { allowed: true, missing: [] }, "qwen35-0-8b": refused(QWEN_DENIED) } };
    caps.actions["models.teardown"] = { ...caps.actions["models.teardown"], allowed: false, reason: "Delete a model in team-a needs permissions.", code: "missing_permissions",
      targets: { "smollm2-135m-instruct": { allowed: true, missing: [] }, "qwen35-0-8b": refused(QWEN_DELETE_DENIED) } };
    return caps;
  }

  it("offers Deploy a model while any model is allowed, and the dialog follows the model chosen", async () => {
    stubUserApi({
      "/api/resources/status": () => jsonResponse({ ...projectStatus("team-a"), modelCatalog: CATALOG }),
      "/api/resources/models/exposures": () => jsonResponse(exposures()),
      "/api/resources/projects/capabilities": () => jsonResponse(perModelCaps()),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const dialog = await openDeploy();
    // The default (qwen) is refused and smollm2 allowed: it opens on smollm2, ready to deploy.
    expect(within(dialog).getByRole("combobox", { name: "Model" })).toHaveValue("smollm2-135m-instruct");
    await waitFor(() => expect(within(dialog).getByRole("button", { name: "Deploy" })).toBeEnabled());
    // Choosing the refused model disables Deploy, with the gate's reason.
    fireEvent.change(within(dialog).getByRole("combobox", { name: "Model" }), { target: { value: "qwen35-0-8b" } });
    await waitFor(() => expect(within(dialog).getByRole("button", { name: "Deploy" })).toBeDisabled());
    expect(await within(dialog).findByText(QWEN_DENIED)).toBeInTheDocument();
    fireEvent.change(within(dialog).getByRole("combobox", { name: "Model" }), { target: { value: "smollm2-135m-instruct" } });
    await waitFor(() => expect(within(dialog).getByRole("button", { name: "Deploy" })).toBeEnabled());
    expect(within(dialog).queryByText(QWEN_DENIED)).not.toBeInTheDocument();
  });

  it("opens on the catalog's default when it is allowed, or when no model is", async () => {
    for (const allowed of [["qwen35-0-8b", "smollm2-135m-instruct"], []]) {
      const caps = perModelCaps();
      caps.actions["models.setup"] = { ...caps.actions["models.setup"], allowed: allowed.length > 0,
        targets: Object.fromEntries(CATALOG.map((m) => [m.name, allowed.includes(m.name) ? { allowed: true, missing: [] } : { allowed: false, missing: ["x"], reason: QWEN_DENIED, code: "missing_permissions" }])) };
      stubUserApi({
        "/api/resources/status": () => jsonResponse({ ...projectStatus("team-a"), modelCatalog: CATALOG }),
        "/api/resources/models/exposures": () => jsonResponse(exposures()),
        "/api/resources/projects/capabilities": () => jsonResponse(caps),
      });
      const { unmount } = render(<UserProjectView project="team-a" refreshKey={0} />);
      const models = await screen.findByRole("region", { name: "Models" });
      const deploy = await within(models).findByRole("button", { name: "Deploy a model" });
      if (allowed.length === 0) {
        // Nothing allowed: Deploy a model stays off, as the action's answer says.
        await waitFor(() => expect(deploy).toHaveAttribute("aria-disabled", "true"));
        unmount();
        continue;
      }
      const dialog = await openDeploy();
      expect(within(dialog).getByRole("combobox", { name: "Model" })).toHaveValue("qwen35-0-8b");
      unmount();
    }
  });

  it("enables each model's Delete by its own answer", async () => {
    const status = projectStatus("team-a");
    const qwen = status.models![0];
    stubUserApi({
      "/api/resources/status": () => jsonResponse({ ...status, modelCatalog: CATALOG, models: [qwen, { ...qwen, name: "smollm2-135m-instruct", displayName: "SmolLM2 135M Instruct (CPU)" }] }),
      "/api/resources/projects/capabilities": () => jsonResponse(perModelCaps()),
    });
    render(<UserProjectView project="team-a" refreshKey={0} />);
    const models = await screen.findByRole("region", { name: "Models" });
    const row = async (name: string) => (await within(models).findByText(name)).closest("tr") as HTMLElement;
    const smol = within(await row("SmolLM2 135M Instruct (CPU)")).getByRole("button", { name: "Delete" });
    const qwenDelete = within(await row("Qwen3.5 0.8B (CPU)")).getByRole("button", { name: "Delete" });
    await waitFor(() => expect(smol).not.toHaveAttribute("aria-disabled", "true"));
    expect(qwenDelete).toHaveAttribute("aria-disabled", "true");
  });
});
