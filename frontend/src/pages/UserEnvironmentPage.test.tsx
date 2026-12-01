import React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { useLocation } from "react-router-dom";
import { UserEnvironmentPage } from "./UserEnvironmentPage";
import { USER_PERMISSIONS, renderPage, settleApps } from "../test/providers";
import { jsonResponse } from "../test/apiStub";
import { ADMIN_ONLY_GETS, mlflowSamples, projectStatus, stubUserApi } from "../test/userFixtures";
import { contract } from "../test/contract";
import type { UserOperationStatus } from "../types";
import { PART_HEADING } from "../components/environment/partHeadings";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const Where: React.FC = () => {
  const { search, hash } = useLocation();
  return <><span data-testid="where">{search}</span><span data-testid="hash">{hash}</span></>;
};

const render = (route = "/test-resources") => renderPage(<><UserEnvironmentPage /><Where /></>, route, { permissions: async () => USER_PERMISSIONS });
const part = (title: string) => screen.getByRole("region", { name: title });

describe("Environment for a user who is not a cluster-admin", () => {
  it("shows the first of their projects, with the cluster-admin note and only the project actions", async () => {
    const api = stubUserApi();
    render();
    await settleApps();
    expect(await screen.findByRole("combobox", { name: "Project" })).toHaveValue("dev-project");
    expect(screen.getByText("A cluster-admin sets up the shared parts", { exact: false })).toBeInTheDocument();
    // The note's detail is one click away (an expandable alert under the project picker).
    fireEvent.click(screen.getByRole("button", { name: "Show what a cluster-admin sets up" }));
    expect(screen.getByText(/S3 storage, the inference gateway, Models as a Service and the operators/)).toBeInTheDocument();

    // Pipelines: the server and the sample pipeline.
    await within(part("Pipelines")).findByText("Ready");
    expect(within(part("Pipelines")).getByRole("link", { name: "Open pipelines in dev-project" })).toHaveAttribute("href", expect.stringContaining("/pipelines/definitions/dev-project"));
    // The sample pipeline's how-to sits in the Pipelines card, collapsed.
    fireEvent.click(within(part("Pipelines")).getByRole("button", { name: /How to run a sample pipeline/ }));
    expect(await screen.findByRole("region", { name: "Run a sample pipeline" })).toBeInTheDocument();
    expect(await screen.findByRole("link", { name: "Download sample-artifact-check.yaml" })).toBeInTheDocument();
    // Models, playground, MLflow sample data.
    // The models and InferenceServices of the generated contract fixture (pkg/api TestFrontendContract).
    expect(within(part("Models")).getByRole("grid", { name: "Models in dev-project" })).toHaveTextContent("Qwen3.5 0.8B (CPU)");
    const isvcs = within(part("Models")).getByRole("grid", { name: "InferenceServices in dev-project" });
    expect(isvcs).toHaveTextContent("iris");
    expect(isvcs).toHaveTextContent("Loading");
    expect(await within(part("Playground")).findByText("Gen AI playground")).toBeInTheDocument();
    const samples = await within(part("MLflow sample data")).findByRole("grid", { name: "MLflow sample data in dev-project" });
    expect(within(samples).getByText("Added")).toBeInTheDocument();
    expect(within(samples).getByText("Not added")).toBeInTheDocument();
    expect(within(samples).getByRole("link", { name: "Open in MLflow" })).toBeInTheDocument();

    // Only the project actions (B3, B6): the workbench's, the playground's,
    // the samples' and the models' (Delete of the tool's model, Deploy);
    // no pipeline server or Clean up control.
    expect(screen.queryAllByRole("button").map((b) => b.textContent ?? "")).toEqual(expect.not.arrayContaining([
      expect.stringMatching(/^(Add all|Remove all|Clean up|Publish|Set up pipeline|Set up model)/),
    ]));
    expect(within(part("Pipelines")).queryAllByRole("button").map((b) => b.textContent ?? "")).toEqual(expect.not.arrayContaining([
      expect.stringMatching(/^(Set up|Delete|Remove|Add)/),
    ]));
    expect(within(part("Models")).queryAllByRole("button").map((b) => b.textContent ?? "")).toEqual(expect.not.arrayContaining([
      expect.stringMatching(/^(Set up|Remove|Add|Publish)/),
    ]));
    // Every read is the project's, with the user's token; none only cluster-admins may make.
    expect(api.calls).toEqual(expect.arrayContaining([
      "GET /api/resources/status?project=dev-project",
      "GET /api/resources/playground?project=dev-project",
      "GET /api/resources/samples/mlflow?project=dev-project",
    ]));
    expect(api.calls.map((c) => c.replace(/^GET /, "")).filter((c) => ADMIN_ONLY_GETS.some((re) => re.test(c)))).toEqual([]);
    await settleApps();
  });

  describe("landing on the heading the address names", () => {
    // Each scroll: the element and how (smooth for the landing, at once while the card is kept at the top).
    let scrolled: [Element, ScrollBehavior | undefined][] = [];
    beforeEach(() => {
      scrolled = [];
      Element.prototype.scrollIntoView = function (this: Element, arg?: boolean | ScrollIntoViewOptions) { scrolled.push([this, typeof arg === "object" ? arg.behavior : undefined]); };
    });
    afterEach(() => {
      delete (Element.prototype as Partial<Element>).scrollIntoView;
    });
    // A change to the page outside React, as a late answer makes one.
    const changePage = () => act(async () => {
      const node = document.createElement("div");
      document.body.append(node);
      node.remove();
    });

    it.each([[PART_HEADING.models, "Models"], [PART_HEADING.recipe, "Run a recipe in this project"]])("lands on #%s: its card scrolled to the top and the heading focused, once", async (id, title) => {
      stubUserApi();
      render(`/test-resources?project=dev-project#${id}`);
      await settleApps();
      const heading = await screen.findByRole("heading", { name: title, level: 2 });
      await waitFor(() => expect(heading).toHaveFocus());
      expect(heading).toHaveAttribute("id", id);
      expect(scrolled[0]).toEqual([heading.closest("section"), "smooth"]);
      // Once the focus leaves the heading, the page's later changes leave the reader where they are.
      act(() => heading.blur());
      const kept = scrolled.length;
      await changePage();
      await settleApps();
      expect(scrolled).toHaveLength(kept);
      expect(scrolled.filter(([, how]) => how === "smooth")).toHaveLength(1);
      expect(heading).not.toHaveFocus();
    });

    it("lands as soon as the heading shows, while another part's read is still pending", async () => {
      const answers: (() => void)[] = [];
      stubUserApi({
        "/api/resources/samples/mlflow": () => new Promise<Response>((resolve) => { answers.push(() => resolve(jsonResponse(mlflowSamples()))); }),
      });
      render(`/test-resources?project=dev-project#${PART_HEADING.models}`);
      await settleApps();
      const heading = await screen.findByRole("heading", { name: "Models", level: 2 });
      await waitFor(() => expect(heading).toHaveFocus());
      const card = heading.closest("section");
      expect(scrolled[0]).toEqual([card, "smooth"]);
      // The MLflow sample data is still being read.
      expect(within(part("MLflow sample data")).getByText("Loading the MLflow sample data")).toBeInTheDocument();
      expect(answers.length).toBeGreaterThan(0);

      // Its answer changes the page: the card stays at the top, at once.
      const before = scrolled.length;
      await act(async () => { answers.forEach((answer) => answer()); });
      expect(await within(part("MLflow sample data")).findByRole("grid", { name: "MLflow sample data in dev-project" })).toBeInTheDocument();
      await settleApps();
      expect(scrolled.length).toBeGreaterThan(before);
      expect(scrolled.slice(1)).toEqual(scrolled.slice(1).map(() => [card, "auto"]));
      expect(heading).toHaveFocus();

      // Once the reader scrolls, later changes leave them where they are.
      fireEvent.wheel(document.body);
      const kept = scrolled.length;
      await changePage();
      expect(scrolled).toHaveLength(kept);
      expect(heading).toHaveFocus();
    });

    it("does not move the focus once the reader has taken over before the heading showed", async () => {
      let answerProjects: (() => void) | undefined;
      stubUserApi({
        "/api/resources/projects": () => new Promise<Response>((resolve) => { answerProjects = () => resolve(jsonResponse({ projects: ["dev-project", "llm-eval"] })); }),
      });
      render(`/test-resources?project=dev-project#${PART_HEADING.models}`);
      await settleApps();
      expect(screen.queryByRole("heading", { name: "Models", level: 2 })).not.toBeInTheDocument();
      // The reader tabs on while their projects load.
      fireEvent.keyDown(document.body, { key: "Tab" });
      await act(async () => { answerProjects?.(); });
      const heading = await screen.findByRole("heading", { name: "Models", level: 2 });
      await settleApps();
      expect(heading).not.toHaveFocus();
      expect(scrolled).toEqual([]);
    });

    it("keeps the #heading of an address that names no project, and lands once", async () => {
      stubUserApi();
      render(`/test-resources#${PART_HEADING.models}`);
      await settleApps();
      await waitFor(() => expect(screen.getByTestId("where")).toHaveTextContent(/^\?project=dev-project$/));
      expect(screen.getByTestId("hash")).toHaveTextContent(`#${PART_HEADING.models}`);
      const heading = await screen.findByRole("heading", { name: "Models", level: 2 });
      await waitFor(() => expect(heading).toHaveFocus());
      await settleApps();
      // The project written into the address continues the same navigation: one landing.
      expect(scrolled.filter(([, how]) => how === "smooth")).toEqual([[heading.closest("section"), "smooth"]]);
    });
  });

  it("switches to another project and reads it", async () => {
    const api = stubUserApi();
    render();
    await settleApps();
    const box = await screen.findByRole("combobox", { name: "Project" });
    fireEvent.click(box);
    fireEvent.click(await screen.findByRole("option", { name: "llm-eval" }));
    await waitFor(() => expect(screen.getByTestId("where")).toHaveTextContent("project=llm-eval"));
    await waitFor(() => expect(api.calls).toContain("GET /api/resources/status?project=llm-eval"));
    expect(await within(part("Models")).findByRole("grid", { name: "Models in llm-eval" })).toBeInTheDocument();
    await settleApps();
  });

  it("opens the project in the address", async () => {
    stubUserApi();
    render("/test-resources?project=llm-eval");
    await settleApps();
    expect(await screen.findByRole("combobox", { name: "Project" })).toHaveValue("llm-eval");
    await settleApps();
  });

  it("says when the project in the address is not one of theirs", async () => {
    stubUserApi();
    render("/test-resources?project=someone-elses");
    await settleApps();
    expect(await screen.findByText("someone-elses is not one of your projects", { exact: false })).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Project" })).toHaveValue("dev-project");
    await settleApps();
  });

  it("without projects, says how to get one", async () => {
    const api = stubUserApi({ "/api/resources/projects": { projects: null } });
    render();
    await settleApps();
    expect(await screen.findByRole("heading", { name: "You have no data science projects" })).toBeInTheDocument();
    expect(screen.getByText(/Create one in the RHOAI dashboard/)).toBeInTheDocument();
    expect(api.calls.filter((c) => c.includes("/api/resources/status"))).toEqual([]);
    await settleApps();
  });

  it("says a cluster-admin sets up what the project does not have", async () => {
    stubUserApi({
      "/api/resources/status": { ...projectStatus(), pipelineServers: [], models: [], inferenceServices: [] },
      "/api/resources/playground": { items: [] },
      "/api/resources/samples/mlflow": { project: "dev-project", available: false, reason: "MLflow is not deployed on this cluster. A cluster-admin sets it up.", samples: [] },
    });
    render();
    await settleApps();
    expect(await within(await screen.findByRole("region", { name: "Pipelines" })).findByText("No pipeline server in dev-project. Set up makes one on the project's own S3 storage, with the dashboard connection nightly-s3-connection.")).toBeInTheDocument();
    // The contract's status has no catalog, so no Deploy a model: the text does not offer one (rc.2 C12).
    expect(within(part("Models")).getByText("No models in dev-project. Add one in the RHOAI dashboard, or ask a cluster-admin to set one up here.")).toBeInTheDocument();
    expect(await within(part("Playground")).findByText("No playground in dev-project. It needs a ready chat model in the project; add one in the RHOAI dashboard.")).toBeInTheDocument();
    expect(await within(part("MLflow sample data")).findByText("MLflow is not deployed on this cluster. A cluster-admin sets it up.")).toBeInTheDocument();
    await settleApps();
  });

  it("a part the backend could not read says why: not yours to see, not installed, or the error", async () => {
    let statusReads = 0;
    stubUserApi({
      "/api/resources/status": () => { statusReads++; return jsonResponse(contract.projectStatusProblems("dev-project")); },
      "/api/resources/playground": contract.playgroundProblem("dev-project"),
    });
    render();
    await settleApps();
    const pipelines = await screen.findByRole("region", { name: "Pipelines" });
    expect(await within(pipelines).findByText("You cannot see this")).toBeInTheDocument();
    expect(within(pipelines).queryByText(/No pipeline server/)).not.toBeInTheDocument();
    const models = part("Models");
    expect(within(models).getByText(/Model serving is not installed on this cluster/)).toBeInTheDocument();
    expect(within(models).getByText("Cannot read the InferenceServices")).toBeInTheDocument();
    expect(within(models).queryByText(/No models in/)).not.toBeInTheDocument();
    expect(await within(part("Playground")).findByText("You cannot see this")).toBeInTheDocument();
    expect(within(part("Playground")).queryByText(/No playground in/)).not.toBeInTheDocument();
    const before = statusReads;
    fireEvent.click(within(models).getByRole("button", { name: "Try again" }));
    await waitFor(() => expect(statusReads).toBe(before + 1));
    await settleApps();
  });

  it("a part the user may not see says so, not Access denied", async () => {
    stubUserApi({ "/api/resources/playground": () => jsonResponse({ error: "projects \"dev-project\" is forbidden", errorCode: "forbidden_for_user" }, 403) });
    render();
    await settleApps();
    expect(await within(await screen.findByRole("region", { name: "Playground" })).findByText("You cannot see this")).toBeInTheDocument();
    expect(within(part("Playground")).getByText(/Your OpenShift account has no access to it/)).toBeInTheDocument();
    expect(screen.queryByText(/Access denied/)).not.toBeInTheDocument();
    expect(screen.queryByText(/make upgrade/)).not.toBeInTheDocument();
    expect(within(part("Playground")).queryByRole("button", { name: "Try again" })).not.toBeInTheDocument();
    await settleApps();
  });

  it("an admin_only answer shows the cluster-admin note", async () => {
    stubUserApi({ "/api/resources/samples/mlflow": () => jsonResponse({ error: "Only cluster-admins", errorCode: "admin_only" }, 403) });
    render();
    await settleApps();
    expect(await within(await screen.findByRole("region", { name: "MLflow sample data" })).findByText("Only cluster-admins can see this")).toBeInTheDocument();
    expect(screen.queryByText(/Access denied/)).not.toBeInTheDocument();
    await settleApps();
  });

  it("another failure offers Try again and reads again", async () => {
    let fail = true;
    const api = stubUserApi({ "/api/resources/playground": () => (fail ? jsonResponse({ error: "The cluster API did not answer", errorCode: "cluster_unavailable" }, 503) : jsonResponse({ items: [{ deployed: true, ready: true, namespace: "dev-project" }] })) });
    render();
    await settleApps();
    const playground = await screen.findByRole("region", { name: "Playground" });
    expect(await within(playground).findByText("Cannot read the playground")).toBeInTheDocument();
    fail = false;
    fireEvent.click(within(playground).getByRole("button", { name: "Try again" }));
    expect(await within(part("Playground")).findByText("Gen AI playground")).toBeInTheDocument();
    expect(api.calls.filter((c) => c.includes("/api/resources/playground"))).toHaveLength(2);
    await settleApps();
  });

  it("a project list the user may not read says so, without Diagnostics", async () => {
    stubUserApi({ "/api/resources/projects": () => jsonResponse({ error: "no", errorCode: "forbidden_for_user" }, 403) });
    render();
    await settleApps();
    expect(await screen.findByRole("heading", { name: "You cannot see this" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Open Diagnostics" })).not.toBeInTheDocument();
    await settleApps();
  });

  // The banners' View progress opens this page on the action's project: it
  // reads the parts at the pace of its own runs while the action runs, and
  // everything again once it ends. The MLflow sample data never settles on
  // its own, so its reads show the pace.
  it("reads the project's parts quickly while an action it did not start runs there, and everything again once it ends", async () => {
    // A fake clock from the start, so the app's operation poll and the parts' reads run when the test says.
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const api = stubUserApi();
    let answer: UserOperationStatus = { running: false, operations: [{ scope: "project", label: "Deploy a model", startedAt: "2026-11-20T14:05:00Z", project: "dev-project" }] };
    renderPage(<UserEnvironmentPage />, "/test-resources?project=dev-project", { permissions: async () => USER_PERMISSIONS, operation: async () => answer });
    await settleApps();
    await within(part("MLflow sample data")).findByRole("grid", { name: "MLflow sample data in dev-project" });
    const readsOf = (path: string) => api.calls.filter((c) => c === `GET ${path}?project=dev-project`).length;
    const reads = () => readsOf("/api/resources/samples/mlflow");
    // Everything the page reads for the project: the parts, the recipe card and the capabilities.
    const everything = ["/api/resources/status", "/api/resources/playground", "/api/resources/workbench", "/api/resources/project-s3", "/api/recipes/project/run", "/api/resources/projects/capabilities"];
    const first = reads();
    expect(first).toBeGreaterThan(0);
    await act(async () => { await vi.advanceTimersByTimeAsync(6_000); });
    const running = reads();
    expect(running).toBeGreaterThan(first);
    // It ends: the next operation poll no longer lists it, and everything is read again once.
    answer = { running: false, operations: [] };
    const before = everything.map(readsOf);
    await act(async () => { await vi.advanceTimersByTimeAsync(3_000); });
    expect(reads()).toBe(running + 1);
    everything.forEach((path, i) => expect([path, readsOf(path)]).toEqual([path, before[i] + 1]));
    // Then the idle pace (45 s).
    await act(async () => { await vi.advanceTimersByTimeAsync(30_000); });
    expect(reads()).toBe(running + 1);
    await settleApps();
  });

  // The page's header shows the banners. Without a project in the address, the page shows the first one and writes it there (replacing the
  // entry), so the banner of an action in that project offers no link to the page already showing it.
  it("writes the project it shows into the address, so the banner of an action there has no View progress", async () => {
    stubUserApi();
    const answer: UserOperationStatus = { running: false, operations: [
      { scope: "project", label: "Deploy a model", startedAt: "2026-11-20T14:05:00Z", project: "dev-project", own: true, id: "op-own" },
      { scope: "project", label: "Set up the playground", startedAt: "2026-11-20T14:05:00Z", project: "llm-eval" },
    ] };
    renderPage(<><UserEnvironmentPage /><Where /></>, "/test-resources", { permissions: async () => USER_PERMISSIONS, operation: async () => answer });
    await settleApps();
    expect(await screen.findByRole("combobox", { name: "Project" })).toHaveValue("dev-project");
    await waitFor(() => expect(screen.getByTestId("where")).toHaveTextContent("?project=dev-project"));
    const alertOf = (text: RegExp) => screen.getByText(text).closest(".pf-v6-c-alert") as HTMLElement;
    expect(within(alertOf(/^Your action \(Deploy a model\) in project dev-project/)).queryByRole("button", { name: "View progress" })).not.toBeInTheDocument();
    expect(within(alertOf(/^An action \(Set up the playground\)/)).getByRole("button", { name: "View progress" })).toBeInTheDocument();
    await settleApps();
  });
});
