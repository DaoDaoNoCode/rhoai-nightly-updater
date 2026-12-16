import { describe, expect, it, vi } from "vitest";
import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { DashboardDevPage } from "./DashboardDevPage";
import { overrideAlerts } from "../components/DashboardSessionPanel";
import { stubApi, jsonResponse } from "../test/apiStub";
import { renderWithApp, settleApps } from "../test/providers";
import { deferred } from "../test/utils";
import type { DashboardBuildsResponse, DashboardDevImage, DashboardOverride, DashboardState } from "../types";

function image(container: string, over: Partial<DashboardDevImage> = {}): DashboardDevImage {
  return {
    deployment: container, container, envVar: "X", repository: `opendatahub/${container}`,
    currentImage: `registry.redhat.io/rhoai/${container}@sha256:${"1".repeat(64)}`,
    defaultImage: `registry.redhat.io/rhoai/${container}@sha256:${"1".repeat(64)}`,
    ready: true, matchesTarget: true, running: "release", ...over,
  };
}

function clean(over: Partial<DashboardState> = {}): DashboardState {
  return {
    operatorAvailable: true, operatorPaused: false, isDevMode: false, allDevImagesReady: true, devImagesMatchTarget: true,
    defaultImagesRestored: true, currentImage: "registry.redhat.io/rhoai/odh-dashboard-rhel9@sha256:1", deploymentMode: "Standalone",
    isCustomPR: false, managed: true, podStatus: "Running", podReady: true, containersReady: 3, containersTotal: 3,
    rolloutPending: false, canAssistRollout: false, dashboardURL: "https://dash.example",
    devImages: [image("rhods-dashboard"), image("notebooks-ui")],
    override: { active: false, operatorPaused: false, operatorName: "dashboard-module-manager", operatorNamespace: "custom-apps", sessionRecorded: false, stale: false, releaseVersion: "3.6.0" },
    defaultFlavor: "rhoai", availableFlavors: ["rhoai", "odh"], rolloutStuck: false,
    ...over,
  };
}

const session: DashboardOverride = {
  active: true, operatorPaused: false, optedOut: true, detached: true, operatorBuild: "installed", platform: "default", operatorName: "dashboard-module-manager", operatorNamespace: "custom-apps", sessionRecorded: true, mode: "pr", prNumber: 222, flavor: "rhoai",
  startedAt: "2026-10-03T14:05:00Z", startedBy: "alice", updatedAt: "2026-10-03T14:05:00Z", updatedBy: "alice",
  releaseVersionAtStart: "3.6.0", releaseVersion: "3.6.1", stale: true, staleReasons: ["RHOAI version changed from 3.6.0 to 3.6.1"],
  warnings: ["RHOAI was updated from 3.6.0 to 3.6.1 while dashboard-module-manager is opted out of Platform management. Revert to default to apply it."],
  components: [{ deployment: "rhods-dashboard", container: "rhods-dashboard", source: "pr", tag: "odh-pr-222" }, { deployment: "notebooks-ui", container: "notebooks-ui", source: "baseline" }],
};

function active(over: Partial<DashboardState> = {}): DashboardState {
  return clean({
    managed: false, isDevMode: true, devMode: "pr", isCustomPR: true, prNumber: 222, flavor: "rhoai",
    devImages: [image("rhods-dashboard", { running: "pr", runningPR: 222, flavor: "rhoai", currentImage: `quay.io/opendatahub/odh-dashboard:odh-pr-222@sha256:${"2".repeat(64)}` }), image("notebooks-ui")],
    override: session,
    ...over,
  });
}

function renderPage(canMutate = true) {
  return renderWithApp(<DashboardDevPage />, { permissions: async () => ({ canMutate, user: "me" }) }, "/dashboard-dev");
}

describe("Dashboard Dev session panel", () => {
  it("shows who, since when, the build, every warning and a Revert that confirms what changes", async () => {
    const api = stubApi({
      "/api/dashboard/state": active(),
      "POST /api/dashboard/revert": { success: true, message: "Reverted", logs: [] },
      "/api/resources/status": { minio: { deployed: false, ready: false }, mlflow: { deployed: false, ready: false }, pipelineServers: [] },
    });
    renderPage();
    await settleApps();
    expect(await screen.findByText("Dashboard Dev session active: PR #222")).toBeInTheDocument();
    expect(screen.getByText("alice")).toBeInTheDocument();
    expect(screen.getAllByText("RHOAI build (Konflux)").length).toBeGreaterThan(0);
    expect(screen.getByText("RHOAI was updated during the session")).toBeInTheDocument();
    expect(screen.getByText("RHOAI version changed from 3.6.0 to 3.6.1")).toBeInTheDocument();
    expect(screen.getByText("1 of 2 run the PR build; 1 run the release image")).toBeInTheDocument();
    expect(screen.getByText("3.6.0 at start, now 3.6.1")).toBeInTheDocument();

    fireEvent.click(screen.getAllByRole("button", { name: "Revert to default" })[0]);
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("custom-apps/dashboard-module-manager")).toBeInTheDocument();
    expect(within(dialog).getByText(/ending alice's session/)).toBeInTheDocument();
    expect(within(dialog).getByText("rhoai-nightly-updater/reconcile-requested")).toBeInTheDocument();
    expect(within(dialog).queryByText(/scaled back up/)).not.toBeInTheDocument();
    expect(api.calls.some((c) => c.startsWith("POST /api/dashboard/revert"))).toBe(false);
    fireEvent.click(within(dialog).getByRole("button", { name: "Revert to default" }));
    expect(await screen.findByText("Reverted")).toBeInTheDocument();
    expect(api.calls.filter((c) => c === "POST /api/dashboard/revert")).toHaveLength(1);
    await settleApps();
  });

  it("a 404 with an overridden operator still offers Revert", async () => {
    stubApi({
      "/api/dashboard/state": () => jsonResponse({
        error: "failed to get dashboard state: deployment not found", errorCode: "dashboard_not_deployed",
        override: { ...session, stale: false, warnings: [] },
      }, 404),
    });
    renderPage();
    await settleApps();
    expect(await screen.findByText("The RHOAI dashboard is not deployed")).toBeInTheDocument();
    expect(screen.queryByText(/deletion is blocked/)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Revert to default" })).toBeInTheDocument();
    await settleApps();
  });

  it.each([
    [403, "forbidden", "Access denied"],
    [503, "network", "The updater cannot reach the cluster API"],
    [502, "unauthorized", "The cluster rejected the updater's credentials"],
  ])("HTTP %i %s is an error, not 'not deployed'", async (status, errorCode, title) => {
    stubApi({ "/api/dashboard/state": () => jsonResponse({ error: "boom", errorCode }, status) });
    renderPage();
    await settleApps();
    expect(await screen.findByText(new RegExp(`^${title.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}`))).toBeInTheDocument();
    expect(screen.queryByText(/is not deployed/)).not.toBeInTheDocument();
  });

  it("overrideAlerts titles each backend warning by its flag", () => {
    const alerts = overrideAlerts({ ...session, sessionRecorded: false, warnings: ["stale text", "external text"] });
    expect(alerts.map((a) => [a.title, a.body, a.variant])).toEqual([
      ["RHOAI was updated during the session", "stale text", "warning"],
      ["dashboard-module-manager was opted out outside Dashboard Dev", "external text", "warning"],
    ]);
    const paused = overrideAlerts({ ...session, stale: false, operatorPaused: true, warnings: ["pause text"] });
    expect(paused.map((a) => [a.title, a.body])).toEqual([["dashboard-module-manager is at 0 replicas", "pause text"]]);
    const migrating = overrideAlerts({ ...session, stale: false, operatorPaused: true, warnings: ["pause text"] }).length;
    expect(migrating).toBe(1);
  });
});

describe("Dashboard Dev deploy confirmations and flavor", () => {
  it("Deploy latest main asks first and says what changes", async () => {
    const api = stubApi({ "/api/dashboard/state": clean(), "POST /api/dashboard/deploy-main": { success: true, message: "Deploying main", logs: [] } });
    renderPage();
    await settleApps();
    fireEvent.click(await screen.findByRole("radio", { name: "The latest main build" }));
    fireEvent.click(screen.getByRole("button", { name: "Deploy latest main" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/is opted out of Platform management/)).toBeInTheDocument();
    expect(within(dialog).getByText(/Its image variables for all 2 dashboard containers are set/)).toBeInTheDocument();
    expect(within(dialog).getByText(/keeps the installed operator image/)).toBeInTheDocument();
    expect(within(dialog).queryByText(/scaled to 0/)).not.toBeInTheDocument();
    expect(api.calls.some((c) => c.startsWith("POST"))).toBe(false);
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    // PatternFly 6.7 keeps a closing modal in the DOM for its close animation.
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(api.calls.some((c) => c.startsWith("POST /api/dashboard"))).toBe(false);
    await settleApps();
  });

  it("deploys a PR with the chosen ODH flavor and names the session it replaces", async () => {
    const api = stubApi({ "/api/dashboard/state": active(), "POST /api/dashboard/deploy-pr": { success: true, message: "Deploying PR #333", logs: [] } });
    renderPage();
    await settleApps();
    fireEvent.click(await screen.findByRole("radio", { name: /ODH build/ }));
    fireEvent.change(screen.getByRole("textbox", { name: "Pull request number" }), { target: { value: "333" } });
    fireEvent.click(screen.getByRole("button", { name: "Deploy PR" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("pr-333")).toBeInTheDocument();
    expect(within(dialog).getByText(/This replaces alice's session/)).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Deploy PR #333" }));
    await screen.findByText("Deploying PR #333");
    expect(api.bodies["POST /api/dashboard/deploy-pr"]).toEqual([{ pr: 333, flavor: "odh" }]);
    await settleApps();
  });

  it("Deploy PR stays available and checks the number on click; the deployed build is information, not a warning", async () => {
    const api = stubApi({ "/api/dashboard/state": active() });
    renderPage();
    await settleApps();
    const deploy = await screen.findByRole("button", { name: "Deploy PR" });
    expect(deploy).not.toHaveAttribute("aria-disabled");
    fireEvent.click(deploy);
    const field = screen.getByRole("textbox", { name: "Pull request number" });
    expect(field).toHaveAttribute("aria-invalid", "true");
    expect(field).toHaveAttribute("aria-describedby", "dashboard-pr-help");
    expect(document.getElementById("dashboard-pr-help")).toHaveTextContent("Enter a pull request number.");
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(api.calls.some((c) => c.startsWith("POST"))).toBe(false);
    const label = screen.getByText(/^Deployed: /).closest(".pf-v6-c-label")!;
    expect(label.className).toContain("pf-m-blue");
    await settleApps();
  });

  it("the default flavor is RHOAI and is sent explicitly", async () => {
    const api = stubApi({ "/api/dashboard/state": clean(), "POST /api/dashboard/deploy-main": { success: true, message: "ok", logs: [] } });
    renderPage();
    await settleApps();
    expect(await screen.findByRole("radio", { name: /RHOAI build/ })).toBeChecked();
    fireEvent.click(await screen.findByRole("radio", { name: "The latest main build" }));
    fireEvent.click(screen.getByRole("button", { name: "Deploy latest main" }));
    fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Deploy latest main" }));
    await screen.findByText("ok");
    expect(api.bodies["POST /api/dashboard/deploy-main"]).toEqual([{ flavor: "rhoai" }]);
    await settleApps();
  });

  it("the operator build defaults to the installed operator; the same build's operator is sent on request", async () => {
    const api = stubApi({ "/api/dashboard/state": clean(), "POST /api/dashboard/deploy-pr": { success: true, message: "ok", logs: [] } });
    renderPage();
    await settleApps();
    expect(await screen.findByRole("radio", { name: /Installed operator/ })).toBeChecked();
    fireEvent.click(screen.getByRole("radio", { name: /Operator of the same build/ }));
    expect(screen.getByText(/the installed release's CRDs and RBAC; the tool never changes either/)).toBeInTheDocument();
    fireEvent.change(screen.getByRole("textbox", { name: "Pull request number" }), { target: { value: "444" } });
    fireEvent.click(screen.getByRole("button", { name: "Deploy PR" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/runs the/)).toBeInTheDocument();
    expect(within(dialog).getByText("the operator of the same build")).toBeInTheDocument();
    expect(within(dialog).getByText("That image runs with the installed operator's cluster permissions")).toBeInTheDocument();
    expect(within(dialog).getByText(/the pull request's author decides what code runs with them/)).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Deploy PR #444" }));
    await screen.findByText("ok");
    expect(api.bodies["POST /api/dashboard/deploy-pr"]).toEqual([{ pr: 444, flavor: "rhoai", operatorBuild: "build" }]);
    await settleApps();
  });

  it("a stuck rollout shows the server's reason and the container's waiting reason", async () => {
    stubApi({
      "/api/dashboard/state": active({
        rolloutStuck: true, allDevImagesReady: false,
        stuckReason: 'notebooks-ui/notebooks-ui: ReplicaSet "notebooks-ui-6c9f" has timed out progressing. (ImagePullBackOff)',
        devImages: [image("rhods-dashboard"), image("notebooks-ui", { ready: false, waitingReason: "ImagePullBackOff", waitingMessage: "Back-off pulling image", podName: "notebooks-ui-6c9f-x" })],
      }),
    });
    renderPage();
    await settleApps();
    expect(await screen.findByText("The dashboard rollout is stuck")).toBeInTheDocument();
    expect(screen.getByText(/has timed out progressing/)).toBeInTheDocument();
    expect(screen.getByText("ImagePullBackOff")).toBeInTheDocument();
    expect(screen.getByText("Pod: notebooks-ui-6c9f-x")).toBeInTheDocument();
    await settleApps();
  });

  it("Assist rollout asks first and targets rhods-dashboard; nothing to do is info", async () => {
    const api = stubApi({
      "/api/dashboard/state": clean({ rolloutPending: true, schedulingFailureReason: "Unschedulable", canAssistRollout: true }),
      "POST /api/assist-rollout": () => jsonResponse({ success: false, message: "Nothing to do: the pod is scheduled now.", logs: [], errorCode: "nothing_to_do" }, 422),
    });
    renderPage();
    await settleApps();
    fireEvent.click(await screen.findByRole("button", { name: "Assist rollout" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("custom-apps/rhods-dashboard")).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Assist rollout" }));
    expect(await screen.findByText("Nothing to do")).toBeInTheDocument();
    expect(api.bodies["POST /api/assist-rollout"]).toEqual([{ namespace: "custom-apps", deployment: "rhods-dashboard" }]);
    await settleApps();
  });

  it("Assist rollout is available while the page waits for the rollout it rescues", async () => {
    let state = clean();
    stubApi({ "/api/dashboard/state": () => jsonResponse(state), "POST /api/dashboard/deploy-main": () => {
      state = active({ devMode: "main", rolloutPending: true, allDevImagesReady: false, schedulingFailureReason: "0/3 nodes are available: 3 Insufficient cpu.", canAssistRollout: true });
      return jsonResponse({ success: true, message: "Deploying main", logs: [] });
    } });
    renderPage();
    await settleApps();
    fireEvent.click(await screen.findByRole("radio", { name: "The latest main build" }));
    fireEvent.click(screen.getByRole("button", { name: "Deploy latest main" }));
    fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Deploy latest main" }));
    expect(await screen.findByText(/Waiting for the dashboard pods to roll out/)).toBeInTheDocument();
    const assist = await screen.findByRole("button", { name: "Assist rollout" });
    expect(assist).not.toHaveAttribute("aria-disabled");
    // Deploying again still waits for this rollout.
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(screen.getByRole("button", { name: "Deploy latest main" })).toHaveAttribute("aria-disabled", "true");
    await settleApps();
  });

  it("stops waiting as soon as a container reports a terminal waiting reason", async () => {
    let state = clean();
    stubApi({ "/api/dashboard/state": () => jsonResponse(state), "POST /api/dashboard/deploy-main": () => {
      state = active({ devMode: "main", allDevImagesReady: false, rolloutStuck: false,
        devImages: [image("rhods-dashboard"), image("notebooks-ui", { ready: false, waitingReason: "ImagePullBackOff", waitingMessage: "Back-off pulling image" })] });
      return jsonResponse({ success: true, message: "Deploying main", logs: [] });
    } });
    renderPage();
    await settleApps();
    fireEvent.click(await screen.findByRole("radio", { name: "The latest main build" }));
    fireEvent.click(screen.getByRole("button", { name: "Deploy latest main" }));
    fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: "Deploy latest main" }));
    expect(await screen.findByText("A dashboard container cannot start")).toBeInTheDocument();
    expect(screen.queryByText(/Waiting for the dashboard pods to roll out/)).not.toBeInTheDocument();
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(screen.getByRole("button", { name: "Deploy latest main" })).not.toHaveAttribute("aria-disabled");
    await settleApps();
  });

  it("a teammate's running operation disables deploys with the reason", async () => {
    stubApi({
      "/api/dashboard/state": clean(),
    });
    renderWithApp(<DashboardDevPage />, {
      permissions: async () => ({ canMutate: true, user: "me" }),
      operation: async () => ({ inProgress: true, operation: { id: "op1", type: "update", label: "Update to nightly", user: "alice", startedAt: new Date().toISOString() } }),
    }, "/dashboard-dev");
    await settleApps();
    fireEvent.click(await screen.findByRole("radio", { name: "The latest main build" }));
    const main = screen.getByRole("button", { name: "Deploy latest main" });
    await waitFor(() => expect(main).toHaveAttribute("aria-disabled", "true"));
    fireEvent.mouseEnter(main);
    expect(await screen.findByRole("tooltip")).toHaveTextContent(/alice is running "Update to nightly"/);
    await settleApps();
  });

  it("refreshes the app-wide Dashboard Dev override after a change", async () => {
    stubApi({ "/api/dashboard/state": clean(), "POST /api/dashboard/deploy-main": { success: true, message: "Deploying main", logs: [] } });
    const dashboard = vi.fn(async () => clean());
    renderWithApp(<DashboardDevPage />, { permissions: async () => ({ canMutate: true, user: "me", role: "admin" }), dashboard }, "/dashboard-dev");
    await settleApps();
    fireEvent.click(await screen.findByRole("radio", { name: "The latest main build" }));
    fireEvent.click(screen.getByRole("button", { name: "Deploy latest main" }));
    // While this page polls the state, the app takes its answers and does not read it too.
    await settleApps();
    expect(dashboard).not.toHaveBeenCalled();
    const dialog = await screen.findByRole("dialog");
    // The deploy answers at once: apply it, and the read it starts, inside act.
    await act(async () => { fireEvent.click(within(dialog).getByRole("button", { name: "Deploy latest main" })); });
    await settleApps();
    // After a change it asks at once, without waiting for the page's next poll.
    expect(dashboard).toHaveBeenCalledTimes(1);
  });

  it("read-only users cannot open the deploy dialogs", async () => {
    stubApi({ "/api/dashboard/state": clean() });
    renderPage(false);
    await settleApps();
    fireEvent.click(await screen.findByRole("radio", { name: "The latest main build" }));
    const main = screen.getByRole("button", { name: "Deploy latest main" });
    expect(main).toHaveAttribute("aria-disabled", "true");
    fireEvent.click(main);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    await settleApps();
  });
});

describe("Dashboard Dev build commits (GET /api/dashboard/builds)", () => {
  const REPO = "opendatahub-io/odh-dashboard";
  const HOST_SHA = "1111111111111111111111111111111111111111";
  const GENAI_SHA = "2222222222222222222222222222222222222222";
  const NEWER_SHA = "3333333333333333333333333333333333333333";
  const hoursAgo = (h: number) => new Date(Date.now() - h * 3600_000).toISOString();
  const pinned = (repo: string, tag: string, seed: string) => `quay.io/opendatahub/${repo}:${tag}@sha256:${seed.repeat(64)}`;

  /** A main session: the host runs its commit tag, gen-ai too. */
  function mainSession(): DashboardState {
    return clean({
      managed: false, isDevMode: true, devMode: "main", flavor: "rhoai",
      devImages: [
        image("rhods-dashboard", { running: "main", flavor: "rhoai", targetTag: "odh-stable", currentImage: pinned("odh-dashboard", HOST_SHA, "1") }),
        image("gen-ai-ui", { running: "main", flavor: "rhoai", targetTag: "odh-stable", currentImage: pinned("odh-mod-arch-gen-ai", GENAI_SHA, "2") }),
        image("notebooks-ui"),
      ],
      override: { ...session, mode: "main", prNumber: undefined, stale: false, staleReasons: undefined, warnings: undefined, components: undefined },
    });
  }

  function mainBuilds(): DashboardBuildsResponse {
    return {
      builds: [
        {
          deployment: "rhods-dashboard", container: "rhods-dashboard", image: pinned("odh-dashboard", HOST_SHA, "1"), running: "main", flavor: "rhoai",
          commit: HOST_SHA, repo: REPO, commitURL: `https://github.com/${REPO}/commit/${HOST_SHA}`, buildDate: hoursAgo(2), commitDate: hoursAgo(3),
          divergence: { base: "main", baseHead: HOST_SHA, status: "identical", behind: 0, ahead: 0, compareURL: `https://github.com/${REPO}/compare/${HOST_SHA}...main`, checkedAt: hoursAgo(0) },
        },
        {
          deployment: "gen-ai-ui", container: "gen-ai-ui", image: pinned("odh-mod-arch-gen-ai", GENAI_SHA, "2"), running: "main", flavor: "rhoai",
          commit: GENAI_SHA, repo: REPO, commitURL: `https://github.com/${REPO}/commit/${GENAI_SHA}`, buildDate: hoursAgo(9),
          divergence: { base: "main", baseHead: HOST_SHA, status: "behind", behind: 3, ahead: 0, compareURL: `https://github.com/${REPO}/compare/${GENAI_SHA}...main`, checkedAt: hoursAgo(0) },
          newer: { image: pinned("odh-mod-arch-gen-ai", NEWER_SHA, "3"), tag: "odh-stable", commit: NEWER_SHA, commitURL: `https://github.com/${REPO}/commit/${NEWER_SHA}`, buildDate: hoursAgo(1) },
        },
      ],
    };
  }

  it("shows each container's commit, its distance from main and the newer build", async () => {
    stubApi({ "/api/dashboard/state": mainSession(), "/api/dashboard/builds": mainBuilds() });
    renderPage();
    await settleApps();
    const host = await screen.findByRole("link", { name: "1111111" });
    expect(host).toHaveAttribute("href", `https://github.com/${REPO}/commit/${HOST_SHA}`);
    expect(host).toHaveAttribute("rel", "noopener noreferrer");
    expect(screen.getByText("Up to date with main")).toBeInTheDocument();
    expect(screen.getByText("built 2h ago")).toBeInTheDocument();
    expect(screen.getByText("committed 3h ago")).toBeInTheDocument();
    expect(screen.getByText("3 commits behind main")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /Compare/ })).toHaveAttribute("href", `https://github.com/${REPO}/compare/${GENAI_SHA}...main`);
    expect(screen.getByText(/Newer build available:/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "3333333" })).toBeInTheDocument();
    // The 40-hex tag text is not shown anywhere.
    expect(screen.queryByText(HOST_SHA)).not.toBeInTheDocument();
    // The notice above the containers card; the existing Deploy latest main picks the build up.
    expect(screen.getByText("A newer RHOAI main build exists for 1 container.")).toBeInTheDocument();
    // Its action deploys latest main again, after the confirmation.
    fireEvent.click(screen.getByRole("button", { name: "Deploy latest main again" }));
    expect(await screen.findByRole("dialog", { name: "Deploy the latest main build?" })).toBeInTheDocument();
    await settleApps();
  });

  it("uses the PR wording for a PR session", async () => {
    const state = active({
      devImages: [
        image("rhods-dashboard", { running: "pr", runningPR: 222, flavor: "rhoai", currentImage: pinned("odh-dashboard", "odh-pr-222", "1") }),
        image("gen-ai-ui", { running: "pr", runningPR: 222, flavor: "rhoai", currentImage: pinned("odh-mod-arch-gen-ai", "odh-pr-222", "2") }),
      ],
    });
    const builds: DashboardBuildsResponse = {
      builds: [
        { deployment: "rhods-dashboard", container: "rhods-dashboard", image: pinned("odh-dashboard", "odh-pr-222", "1"), running: "pr", pr: 222, flavor: "rhoai", commit: HOST_SHA, repo: REPO, commitURL: `https://github.com/${REPO}/commit/${HOST_SHA}`,
          divergence: { base: "pr-222", baseHead: HOST_SHA, status: "identical", behind: 0, ahead: 0, prState: "merged", prTitle: "Fix" } },
        { deployment: "gen-ai-ui", container: "gen-ai-ui", image: pinned("odh-mod-arch-gen-ai", "odh-pr-222", "2"), running: "pr", pr: 222, flavor: "rhoai", commit: GENAI_SHA, repo: REPO, commitURL: `https://github.com/${REPO}/commit/${GENAI_SHA}`,
          divergence: { base: "pr-222", baseHead: NEWER_SHA, status: "behind", behind: 2, ahead: 0, prState: "open", compareURL: `https://github.com/${REPO}/compare/${GENAI_SHA}...${NEWER_SHA}` },
          newer: { image: pinned("odh-mod-arch-gen-ai", "odh-pr-222", "3"), tag: "odh-pr-222", commit: NEWER_SHA } },
      ],
    };
    stubApi({ "/api/dashboard/state": state, "/api/dashboard/builds": builds });
    renderPage();
    await settleApps();
    expect(await screen.findByText("Latest commit of PR #222")).toBeInTheDocument();
    expect(screen.getByText("PR #222 merged")).toBeInTheDocument();
    expect(screen.getByText("PR #222 has 2 newer commits")).toBeInTheDocument();
    expect(screen.getByText("PR #222 has a newer build for 1 container.")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "Deploy PR #222 again" }));
    const dialog = await screen.findByRole("dialog", { name: "Deploy PR #222?" });
    expect(within(dialog).getByText(/RHOAI build \(Konflux\)/)).toBeInTheDocument();
    await settleApps();
  });

  it("Deploy again deploys the recorded session, not a container's fallback flavor or the form's draft, and Cancel keeps the draft", async () => {
    // The session: PR #222, RHOAI, the operator of the same build. One container fell back to the ODH tag.
    const state = active({
      override: { ...session, operatorBuild: "build" },
      devImages: [
        image("rhods-dashboard", { running: "pr", runningPR: 222, flavor: "rhoai", currentImage: pinned("odh-dashboard", "odh-pr-222", "1") }),
        image("gen-ai-ui", { running: "pr", runningPR: 222, flavor: "odh", currentImage: pinned("odh-mod-arch-gen-ai", "pr-222", "2") }),
      ],
    });
    const builds: DashboardBuildsResponse = {
      builds: [
        { deployment: "rhods-dashboard", container: "rhods-dashboard", image: pinned("odh-dashboard", "odh-pr-222", "1"), running: "pr", pr: 222, flavor: "rhoai", commit: HOST_SHA, repo: REPO, commitURL: `https://github.com/${REPO}/commit/${HOST_SHA}`,
          newer: { image: pinned("odh-dashboard", "odh-pr-222", "4"), tag: "odh-pr-222", commit: NEWER_SHA } },
        { deployment: "gen-ai-ui", container: "gen-ai-ui", image: pinned("odh-mod-arch-gen-ai", "pr-222", "2"), running: "pr", pr: 222, flavor: "odh", commit: GENAI_SHA, repo: REPO, commitURL: `https://github.com/${REPO}/commit/${GENAI_SHA}`,
          newer: { image: pinned("odh-mod-arch-gen-ai", "pr-222", "3"), tag: "pr-222", commit: NEWER_SHA } },
      ],
    };
    const api = stubApi({ "/api/dashboard/state": state, "/api/dashboard/builds": builds, "POST /api/dashboard/deploy-pr": { success: true, message: "Deploying PR #222", logs: [] } });
    renderPage();
    await settleApps();
    // One notice for the session's PR, whatever flavor each container fell back to.
    expect(await screen.findByText("PR #222 has a newer build for 2 containers.")).toBeInTheDocument();
    expect(screen.getAllByRole("button", { name: "Deploy PR #222 again" })).toHaveLength(1);
    // A draft in the form: another PR, the ODH flavor, the installed operator.
    fireEvent.change(screen.getByRole("textbox", { name: "Pull request number" }), { target: { value: "999" } });
    fireEvent.click(screen.getByRole("radio", { name: /ODH build/ }));
    fireEvent.click(screen.getByRole("button", { name: "Deploy PR #222 again" }));
    let dialog = await screen.findByRole("dialog", { name: /Deploy PR #222\?$/ });
    expect(within(dialog).getByText("RHOAI build (Konflux)")).toBeInTheDocument();
    expect(within(dialog).getByText("the operator of the same build")).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    // Cancel keeps the draft.
    expect(screen.getByRole("textbox", { name: "Pull request number" })).toHaveValue("999");
    expect(screen.getByRole("radio", { name: /ODH build/ })).toBeChecked();
    expect(screen.getByRole("radio", { name: /Installed operator/ })).toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "Deploy PR #222 again" }));
    dialog = await screen.findByRole("dialog", { name: /Deploy PR #222\?$/ });
    fireEvent.click(within(dialog).getByRole("button", { name: "Deploy PR #222" }));
    await waitFor(() => expect(api.bodies["POST /api/dashboard/deploy-pr"]).toEqual([{ pr: 222, flavor: "rhoai", operatorBuild: "build" }]));
    await settleApps();
  });

  it("a GitHub rate limit leaves the distance unknown with the retry time", async () => {
    const builds = mainBuilds();
    for (const b of builds.builds) {
      b.divergence = { base: "main", status: "unknown", behind: 0, ahead: 0, reason: "rate_limited", message: "GitHub's API rate limit is reached; it resets at 2026-10-29T20:00:00Z." };
      delete b.newer;
    }
    stubApi({ "/api/dashboard/state": mainSession(), "/api/dashboard/builds": { ...builds, rateLimited: true, retryAfterSeconds: 1500 } });
    renderPage();
    await settleApps();
    expect(await screen.findAllByText("Distance from main unknown")).toHaveLength(2);
    expect(screen.getByText(/GitHub's rate limit is reached/)).toHaveTextContent("25 min");
    expect(screen.queryByText(/newer/i)).not.toBeInTheDocument();
    await settleApps();
  });

  it("shows Checking until the builds arrive", async () => {
    const pending = deferred<Response>();
    stubApi({ "/api/dashboard/state": mainSession(), "/api/dashboard/builds": () => pending.promise });
    renderPage();
    await settleApps();
    expect(await screen.findAllByText("Checking")).toHaveLength(2);
    pending.resolve(jsonResponse(mainBuilds()));
    expect(await screen.findByText("Up to date with main")).toBeInTheDocument();
    expect(screen.queryByText("Checking")).not.toBeInTheDocument();
    await settleApps();
  });

  it("an older backend without the route (404) leaves the card as it was, with no error", async () => {
    const api = stubApi({ "/api/dashboard/state": active(), "/api/dashboard/builds": () => jsonResponse({ error: "404 page not found", errorCode: "not_found" }, 404) });
    renderPage();
    await settleApps();
    expect(await screen.findByText("odh-pr-222")).toBeInTheDocument();
    await waitFor(() => expect(api.calls.filter((c) => c === "GET /api/dashboard/builds")).toHaveLength(1));
    expect(screen.queryByText("Checking")).not.toBeInTheDocument();
    expect(screen.queryByText(/Build details could not be loaded/)).not.toBeInTheDocument();
    expect(screen.queryByText(/Distance from/)).not.toBeInTheDocument();
    await settleApps();
  });

  it("the page's Refresh asks for the builds again, even when the images did not change", async () => {
    const api = stubApi({ "/api/dashboard/state": mainSession(), "/api/dashboard/builds": mainBuilds() });
    renderPage();
    await settleApps();
    await screen.findByText("Up to date with main");
    await waitFor(() => expect(api.calls.filter((c) => c === "GET /api/dashboard/builds")).toHaveLength(1));
    fireEvent.click(screen.getByRole("button", { name: "Refresh dashboard dev" }));
    await waitFor(() => expect(api.calls.filter((c) => c === "GET /api/dashboard/builds")).toHaveLength(2));
    await settleApps();
  });

  it("details of an image a container no longer runs are not shown next to the new one", async () => {
    // The builds describe the previous images (a deploy switched the
    // containers since): no commit, distance or newer-build notice for them.
    const stale = mainBuilds();
    stale.builds[0].image = pinned("odh-dashboard", "0000000000000000000000000000000000000000", "9");
    stale.builds[1].image = pinned("odh-mod-arch-gen-ai", "0000000000000000000000000000000000000000", "8");
    stubApi({ "/api/dashboard/state": mainSession(), "/api/dashboard/builds": stale });
    renderPage();
    await settleApps();
    await screen.findByRole("button", { name: "Revert to default" });
    await screen.findByText("1111111");
    expect(screen.queryByText("Up to date with main")).not.toBeInTheDocument();
    expect(screen.queryByText("3 commits behind main")).not.toBeInTheDocument();
    expect(screen.queryByText(/Newer build available/)).not.toBeInTheDocument();
    expect(screen.queryByText(/A newer RHOAI main build exists/)).not.toBeInTheDocument();
    await settleApps();
  });

  it("does not ask for builds while every container runs the release image", async () => {
    const api = stubApi({ "/api/dashboard/state": clean() });
    renderPage();
    await settleApps();
    await screen.findByRole("button", { name: "Deploy PR" });
    expect(api.calls.some((c) => c.includes("/api/dashboard/builds"))).toBe(false);
    await settleApps();
  });
});

describe("Dashboard Dev deploy refused by the server's state (rc.2 D1)", () => {
  it("disables Deploy with the server's reason while Revert to default stays available", async () => {
    const why = "RHOAI version changed from 3.6.0 to 3.6.1 since the session started. Click Revert to default to apply the new release, then deploy again.";
    stubApi({ "/api/dashboard/state": active({ override: { ...session, deployBlockedReason: why } }) });
    renderPage();
    await settleApps();
    const deploy = await screen.findByRole("button", { name: "Deploy PR" });
    expect(deploy).toHaveAttribute("aria-disabled", "true");
    expect(document.getElementById("dashboard-deploy-blocked")).toHaveTextContent(why);
    expect(screen.getByRole("button", { name: "Revert to default" })).not.toHaveAttribute("aria-disabled");
    await settleApps();
  });
});

describe("Dashboard Dev on RHOAI 3.7, where a PlatformModule deploys the operator", () => {
  it("the Revert dialog says it removes the opt-out and asks the PlatformModule to reconcile once", async () => {
    stubApi({ "/api/dashboard/state": active({ override: { ...session, platformModule: "dashboard" } }) });
    renderPage();
    await settleApps();
    fireEvent.click((await screen.findAllByRole("button", { name: "Revert to default" }))[0]);
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/The opt-out is removed from/)).toBeInTheDocument();
    expect(within(dialog).getByText(/asked to reconcile once/)).toBeInTheDocument();
    expect(within(dialog).getByText(/PlatformModule .*dashboard.* puts the release image/)).toBeInTheDocument();
    expect(within(dialog).getAllByText("dashboard").length).toBeGreaterThan(0);
    expect(within(dialog).queryByText("oc annotate platformmodules.config.opendatahub.io")).not.toBeInTheDocument();
    expect(within(dialog).queryByText(/then click Revert to default again/)).not.toBeInTheDocument();
    expect(within(dialog).queryByText(/The Platform puts/)).not.toBeInTheDocument();
    await settleApps();
  });

  it("on RHOAI 3.6 the Revert dialog still asks the Platform", async () => {
    stubApi({ "/api/dashboard/state": active() });
    renderPage();
    await settleApps();
    fireEvent.click((await screen.findAllByRole("button", { name: "Revert to default" }))[0]);
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(/asked to reconcile once/)).toBeInTheDocument();
    expect(within(dialog).queryByText("oc annotate platformmodules.config.opendatahub.io")).not.toBeInTheDocument();
    await settleApps();
  });
});
