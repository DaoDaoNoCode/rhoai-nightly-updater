import { describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import type { CatalogModel, InferenceGatewayState, ModelState, ResourcesStatus } from "../../types";
import { IDLE, modelsState } from "./featureState";
import { UseModel } from "./UseModel";
import { agoWords } from "./ModelPart";
import { exposureWords } from "./ExposureChooser";
import { gatewayListRelease, modelsConfirm } from "./modelsConfirm";

const gw: InferenceGatewayState = {
  deployed: true, ready: true, managedByTool: true, namespace: "openshift-ingress", name: "openshift-ai-inference", message: "Running",
  allowedProjects: ["openshift-ingress", "dev"], addedProjects: ["dev"], usedBy: ["dev/qwen35-0-8b"],
};
const qwen: CatalogModel = { name: "qwen35-0-8b", displayName: "Qwen3.5 0.8B (CPU)", uri: "hf://Qwen/Qwen3.5-0.8B:7ae5576", cpu: "4", memoryRequest: "6Gi", memory: "8Gi",
  type: "chat", useCase: "Chat", description: "A small chat model.", args: "--max-model-len 4096", downloadSize: "1.0 GB", default: true };
const model = (over: Partial<ModelState> = {}): ModelState => ({
  deployed: true, ready: true, managedByTool: true, namespace: "dev", name: "qwen35-0-8b", message: "Running",
  displayName: "Qwen3.5 0.8B (CPU)", url: "https://inference.apps.example.com/dev/qwen35-0-8b", ...over,
});
const status = (gateway: InferenceGatewayState, items: ModelState[] = [model()]): ResourcesStatus =>
  ({ pipelineServers: [], inferenceGateway: gateway, models: { catalog: [qwen], items } }) as unknown as ResourcesStatus;

describe("Models review fixes", () => {
  it("deleting a project's last model on the gateway says the project goes off its list", () => {
    const st = status(gw);
    expect(gatewayListRelease(st, "dev", ["qwen35-0-8b"])).toBe(true);
    const spec = modelsConfirm({ kind: "teardown-model", project: "dev", model: "qwen35-0-8b" }, st)!;
    render(<>{spec.changes.map((c, i) => <div key={i}>{c}</div>)}</>);
    expect(screen.getByText(/is taken off the gateway's projects; routes made by hand there stop attaching\./)).toBeInTheDocument();
    // Another model there keeps it; a project the tool did not add is never taken off.
    expect(gatewayListRelease(status({ ...gw, usedBy: ["dev/qwen35-0-8b", "dev/granite"] }), "dev", ["qwen35-0-8b"])).toBe(false);
    expect(gatewayListRelease(status({ ...gw, addedProjects: [] }), "dev", ["qwen35-0-8b"])).toBe(false);
  });

  it("deleting a model set up through MaaS only says it is unpublished first", () => {
    const st = status(gw, [model({ exposure: "maas", maasPublished: true, maasOnlySetup: true })]);
    const spec = modelsConfirm({ kind: "teardown-model", project: "dev", model: "qwen35-0-8b", unpublish: true }, st)!;
    render(<>{spec.summary}{spec.changes.map((c, i) => <div key={i}>{c}</div>)}</>);
    expect(screen.getByText(/Unpublishes it from Models as a Service first \(its subscription entry and model reference go\)\./)).toBeInTheDocument();
    expect(screen.getByText(/which is reached through MaaS only, so it is unpublished first/)).toBeInTheDocument();
  });

  it("deleting a retired model warns that Set up cannot bring it back", () => {
    const retired: CatalogModel = { ...qwen, name: "qwen3-1-7b", displayName: "Qwen3 1.7B (CPU, tool calling)", default: false, retired: true };
    const st = { pipelineServers: [], inferenceGateway: gw, models: { catalog: [qwen, retired], items: [model({ name: "qwen3-1-7b", displayName: retired.displayName })] } } as unknown as ResourcesStatus;
    const spec = modelsConfirm({ kind: "teardown-model", project: "dev", model: "qwen3-1-7b" }, st)!;
    render(<>{spec.summary}</>);
    expect(screen.queryByText(/Set up brings it back/)).not.toBeInTheDocument();
    expect(screen.getByText(/was retired from this tool's catalog, so Set up cannot bring it back once it is deleted/)).toBeInTheDocument();
  });

  it("deleting a current model says Set up brings it back", () => {
    const spec = modelsConfirm({ kind: "teardown-model", project: "dev", model: "qwen35-0-8b" }, status(gw))!;
    render(<>{spec.summary}</>);
    expect(screen.getByText(/Set up brings it back \(it is downloaded again\)\./)).toBeInTheDocument();
  });

  it("deleting any other model says nothing about MaaS", () => {
    const spec = modelsConfirm({ kind: "teardown-model", project: "dev", model: "qwen35-0-8b" }, status(gw))!;
    render(<>{spec.summary}{spec.changes.map((c, i) => <div key={i}>{c}</div>)}</>);
    expect(screen.queryByText(/Models as a Service/)).not.toBeInTheDocument();
    expect(screen.queryByText(/unpublished first/)).not.toBeInTheDocument();
  });

  it("a model set up through MaaS only has no direct address to get back", () => {
    const m = model({ exposure: "maas", maasPublished: true, maasOnlySetup: true, servedName: "qwen35-0-8b" });
    render(<MemoryRouter><UseModel model={m} catalog={qwen} project="dev" onMaaS={() => {}} readOnly={false} baseReason={null} onSetUpAgain={() => {}} /></MemoryRouter>);
    expect(screen.getByText(/it has no direct address\./)).toBeInTheDocument();
    expect(screen.getByText(/leaves it with no outside route, as before it was published/)).toBeInTheDocument();
    expect(screen.queryByText(/To call its direct address again/)).not.toBeInTheDocument();
    expect(screen.queryByText(/answers 404 until it is unpublished/)).not.toBeInTheDocument();
  });

  it("how a published model is reached matches what Use it says", () => {
    expect(exposureWords({ exposure: "maas", maasOnlySetup: true })).toBe("Through MaaS only");
    expect(exposureWords({ exposure: "maas" })).toBe("Through MaaS while published (Unpublish on the MaaS tab routes it as before)");
  });

  it("a model reached only inside the cluster has its own next steps", () => {
    const m = model({ exposure: "internal", internalUrl: "https://qwen35-0-8b-kserve-workload-svc.dev.svc.cluster.local", servedName: "qwen35-0-8b" });
    render(<MemoryRouter><UseModel model={m} catalog={qwen} project="dev" onMaaS={() => {}} readOnly={false} baseReason={null} onSetUpAgain={() => {}} /></MemoryRouter>);
    expect(screen.getByText(/Run the command above from a pod on the cluster \(for example a workbench in dev\)/)).toBeInTheDocument();
    expect(screen.getByText(/No token is needed\./)).toBeInTheDocument();
    expect(screen.getByText("To reach it from outside the cluster, delete it and set it up again through a gateway.")).toBeInTheDocument();
    expect(screen.queryByText(/with the token as the API key/)).not.toBeInTheDocument();
  });

  it("a check's time reads as how long ago", () => {
    const now = Date.parse("2026-11-18T18:10:00Z");
    expect(agoWords("2026-11-18T18:08:00Z", now)).toBe("2 minutes ago");
    expect(agoWords("2026-11-18T18:09:50Z", now)).toBe("just now");
    expect(agoWords("2026-11-18T15:10:00Z", now)).toBe("3 hours ago");
  });

  it("a model that answers without a token needs attention", () => {
    const st = status(gw, [model({ callCheck: { result: "unauthenticated", ok: false, message: "Answers without a token.", at: "2026-11-18T18:00:00Z" } })]);
    expect(modelsState(st, "dev", [], IDLE, "qwen35-0-8b").status).toBe("needs-attention");
  });
});
