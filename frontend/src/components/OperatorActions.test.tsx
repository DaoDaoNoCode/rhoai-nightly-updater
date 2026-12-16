import React from "react";
import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { DashboardSessionAlert, useOperatorActions, type OperatorRequest } from "./OperatorActions";
import { overrideAlerts } from "./DashboardSessionPanel";
import { ReinstallPanel, isValidCustomImage } from "./ReinstallPanel";
import { UpdateConfirmModal } from "./UpdatePanel";
import { nightlyStatus, renderWithApp, settleApps } from "../test/providers";
import { jsonBody, jsonResponse, sseEvent } from "../test/utils";

const IMAGE = "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6@sha256:" + "b".repeat(64);

/** fetch stub: answers each operator stream POST with the next scripted response and records the bodies. */
function stubStreams(responses: Array<() => Response>) {
  const bodies: Array<Record<string, unknown> | null> = [];
  const urls: string[] = [];
  vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
    if (url === "/api/pageview") return jsonResponse({});
    urls.push(url);
    bodies.push(init?.body ? jsonBody(init) : null);
    const next = responses.shift();
    if (!next) throw new Error("unexpected request " + url);
    return next();
  }));
  return { bodies, urls };
}

const sse = (...events: string[]) => () => new Response(events.join(""), { status: 200, headers: { "Content-Type": "text/event-stream" } });

const Harness: React.FC<{ request: OperatorRequest }> = ({ request }) => {
  const { runOperator, followUps } = useOperatorActions();
  return (
    <>
      <button onClick={() => runOperator(request)}>go</button>
      {followUps}
    </>
  );
};

describe("dashboard_dev_active", () => {
  it("offers to revert Dashboard Dev and continue, and resends with revertDashboardDev", async () => {
    const refusal = "A Dashboard Dev session is active (Deployment redhat-ods-applications/dashboard-operator is opted out of Platform management). Update would leave the dashboard on its Dashboard Dev builds while RHOAI moves on, so it was not started and nothing was changed.";
    const { bodies, urls } = stubStreams([
      sse(sseEvent("validate_prerequisites", "failed", refusal, { errorCode: "dashboard_dev_active" }), sseEvent("operation_complete", "failed", refusal, { errorCode: "dashboard_dev_active" })),
      sse(sseEvent("operation_complete", "success", "RHOAI nightly update complete")),
    ]);
    renderWithApp(<Harness request={{ kind: "update", image: IMAGE }} />);
    fireEvent.click(screen.getByText("go"));

    await settleApps();
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Revert Dashboard Dev before the update?")).toBeInTheDocument();
    expect(within(dialog).getByText(/nothing was changed/)).toBeInTheDocument();
    expect(bodies[0]).toEqual({ image: IMAGE });

    fireEvent.click(within(dialog).getByRole("button", { name: "Revert Dashboard Dev and continue" }));
    await waitFor(() => expect(bodies).toHaveLength(2));
    expect(urls[1]).toBe("/api/update/stream");
    expect(bodies[1]).toEqual({ image: IMAGE, revertDashboardDev: true });
    await settleApps();
  });

  it("Cancel sends nothing more", async () => {
    const { bodies } = stubStreams([sse(sseEvent("operation_complete", "failed", "active", { errorCode: "dashboard_dev_active" }))]);
    renderWithApp(<Harness request={{ kind: "refresh" }} />);
    fireEvent.click(screen.getByText("go"));
    await settleApps();
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Revert Dashboard Dev before the re-deploy?")).toBeInTheDocument();
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(bodies).toEqual([null]);
    await settleApps();
  });

  it("does not ask again when the revert itself failed", async () => {
    stubStreams([sse(sseEvent("operation_complete", "failed", "Could not end the Dashboard Dev session", { errorCode: "dashboard_dev_active" }))]);
    const AlreadyReverting: React.FC = () => {
      const { runOperator, followUps } = useOperatorActions();
      return <><button onClick={() => runOperator({ kind: "update", image: IMAGE }, { revertDashboardDev: true })}>go</button>{followUps}</>;
    };
    renderWithApp(<AlreadyReverting />);
    fireEvent.click(screen.getByText("go"));
    // The run's end is announced in the same render that would open the question.
    await settleApps();
    await waitFor(() => expect(screen.getByTestId("live-region-assertive")).toHaveTextContent("Could not end the Dashboard Dev session"));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    await settleApps();
  });

  it("the Update dialog asks proactively when a session is known to be active", async () => {
    const onConfirm = vi.fn();
    renderWithApp(
      <UpdateConfirmModal target={{ image: IMAGE, tag: "rhoai-3.6", digest: "sha256:" + "b".repeat(64) }} status={nightlyStatus()} onConfirm={onConfirm} onClose={vi.fn()} />,
      { dashboard: async () => ({ override: { active: true, operatorPaused: true, sessionRecorded: true, mode: "pr", prNumber: 7, startedBy: "bob", stale: false } }) as never },
    );
    await settleApps();
    const button = await screen.findByRole("button", { name: "Revert Dashboard Dev and update" });
    expect(screen.getByText(/PR #7 by bob/)).toBeInTheDocument();
    fireEvent.click(button);
    expect(onConfirm).toHaveBeenCalledWith({ revertDashboardDev: true });
    await settleApps();
  });
});

describe("Update confirmation", () => {
  it("names the target build and lists the backend's real steps with one primary button", async () => {
    renderWithApp(<UpdateConfirmModal target={{ image: IMAGE, tag: "rhoai-3.6", digest: "sha256:" + "b".repeat(64), buildDate: "2026-10-05T21:47:53Z" }} status={nightlyStatus()} onConfirm={vi.fn()} onClose={vi.fn()} />);
    await settleApps();
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("bbbbbbbbbbbb")).toBeInTheDocument();
    // The steps are collapsed under "What happens (8 steps)", drawn like the progress view.
    fireEvent.click(within(dialog).getByRole("button", { name: "What happens (8 steps)" }));
    const steps = within(dialog).getAllByRole("listitem").map((li) => li.querySelector(".pf-v6-c-progress-stepper__step-title")?.textContent);
    expect(steps).toEqual([
      "Check prerequisites", "Save snapshot", "Replace the nightly catalog", "Wait for the catalog", "Detect the channel",
      "Remove the old operator version", "Create Subscription rhods-operator", "Wait for the operator install",
    ]);
    expect(within(dialog).getAllByRole("button").filter((b) => b.className.includes("pf-m-primary"))).toHaveLength(1);
    await settleApps();
  });

  it("says Update is the usual fix when the CSV is Failed", async () => {
    renderWithApp(<UpdateConfirmModal target={{ image: IMAGE }} status={nightlyStatus({ csv: { name: "rhods-operator.3.6.0", version: "3.6.0", phase: "Failed" } })} onConfirm={vi.fn()} onClose={vi.fn()} />);
    await settleApps();
    expect(await screen.findByText("The installed operator is Failed.")).toBeInTheDocument();
    await waitFor(() => expect(screen.getByRole("button", { name: "Update" })).not.toHaveAttribute("aria-disabled", "true"));
    await settleApps();
  });
});

describe("cluster_busy", () => {
  it("tells the user their request did not run and who is running what", async () => {
    stubStreams([() => jsonResponse({ error: "alice is running \"Update to nightly\". Wait for it to finish.", errorCode: "cluster_busy", operation: { id: "x", type: "update", label: "Update to nightly", user: "alice", startedAt: new Date().toISOString() } }, 409)]);
    renderWithApp(<Harness request={{ kind: "update", image: IMAGE }} />);
    fireEvent.click(screen.getByText("go"));
    await settleApps();
    expect(await screen.findByText("Cluster busy: your request did not run")).toBeInTheDocument();
    expect(screen.getAllByText(/alice is running "Update to nightly"/).length).toBeGreaterThan(0);
    await settleApps();
  });
});

describe("Reinstall downgrades", () => {
  const status = nightlyStatus();
  const renderPanel = async () => {
    const runOperator = vi.fn(() => true);
    await renderWithApp(<ReinstallPanel status={status} nightlyTags={[]} tagsLoading={false} prerequisitesMet runOperator={runOperator} />).settled();
    return runOperator;
  };

  it("preselects no target and marks GA 3.5.1 as a downgrade from 3.6.0", async () => {
    await renderPanel();
    for (const radio of screen.getAllByRole("radio")) expect(radio).not.toBeChecked();
    expect(screen.getByText("Downgrade")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /^Install$/ })).toHaveAttribute("aria-disabled", "true");
  });

  it("requires the typed confirmation and an explicit downgrade acknowledgement before sending allowDowngrade", async () => {
    const runOperator = await renderPanel();
    await waitFor(() => expect(screen.getByRole("button", { name: /^Install$/ })).toHaveAttribute("aria-disabled", "true"));
    fireEvent.click(screen.getByLabelText(/Latest stable \(GA\)/));
    await waitFor(() => expect(screen.getByRole("button", { name: /^Install$/ })).not.toHaveAttribute("aria-disabled", "true"));
    fireEvent.click(screen.getByRole("button", { name: /^Install$/ }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("Install RHOAI 3.5.1 (downgrade from 3.6.0)?")).toBeInTheDocument();
    const confirm = within(dialog).getByRole("button", { name: "Install older version" });
    fireEvent.change(within(dialog).getByLabelText(/Type "install" to confirm/), { target: { value: "install" } });
    expect(confirm).toBeDisabled();
    fireEvent.click(within(dialog).getByLabelText(/I understand and want to install the older version/));
    expect(confirm).not.toBeDisabled();
    fireEvent.click(confirm);
    expect(runOperator).toHaveBeenCalledWith(
      expect.objectContaining({ kind: "reinstall", targetType: "stable" }),
      { allowDowngrade: true },
    );
  });

  it("asks for confirmation when the backend finds a downgrade the page could not see", async () => {
    const message = "The target rhods-operator.3.6.0-ea.1 is older than the installed rhods-operator.3.6.0. Nothing was changed. Confirm the downgrade to continue.";
    const { bodies } = stubStreams([
      sse(sseEvent("operation_complete", "failed", message, { errorCode: "downgrade_requires_confirmation" })),
      sse(sseEvent("operation_complete", "success", "Reinstall to nightly complete")),
    ]);
    renderWithApp(<Harness request={{ kind: "reinstall", targetType: "custom", image: IMAGE, detail: IMAGE }} />);
    fireEvent.click(screen.getByText("go"));
    await settleApps();
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText(message)).toBeInTheDocument();
    const confirm = within(dialog).getByRole("button", { name: "Install the older version" });
    expect(confirm).toBeDisabled();
    fireEvent.click(within(dialog).getByRole("checkbox"));
    fireEvent.click(confirm);
    await waitFor(() => expect(bodies).toHaveLength(2));
    expect(bodies[0]).toEqual({ targetType: "custom", image: IMAGE });
    expect(bodies[1]).toEqual({ targetType: "custom", image: IMAGE, allowDowngrade: true });
    await settleApps();
  });

  it("accepts only RHOAI FBC builds for custom images (backend allowlist)", () => {
    expect(isValidCustomImage("quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.5")).toBe(true);
    expect(isValidCustomImage(IMAGE)).toBe(true);
    expect(isValidCustomImage("quay.io/rhoai/rhoai-fbc-fragment")).toBe(false);
    expect(isValidCustomImage("quay.io/attacker/rhoai-fbc-fragment:x")).toBe(false);
  });
});

describe("Dashboard Dev session wording on RHOAI 3.7 (PlatformModule)", () => {
  const pmOverride = {
    active: true, operatorPaused: false, optedOut: true, detached: true, sessionRecorded: true, stale: false,
    operatorName: "dashboard-operator", operatorNamespace: "redhat-ods-applications", platformModule: "dashboard",
  };
  it("names the PlatformModule and that Revert asks it to reconcile once, not the Platform", () => {
    render(<DashboardSessionAlert override={pmOverride}>The update ends that session first.</DashboardSessionAlert>);
    const text = document.body.textContent ?? "";
    expect(text).toContain("management by PlatformModule dashboard");
    expect(text).toContain("asks PlatformModule dashboard to reconcile once");
    expect(text).not.toContain("oc annotate");
    expect(text).not.toContain("Platform management");
    expect(text).not.toContain("to the Platform");
  });
  it("an opt-out outside the tool names the PlatformModule too", () => {
    render(<DashboardSessionAlert override={{ ...pmOverride, sessionRecorded: false }}>The update ends that session first.</DashboardSessionAlert>);
    const text = document.body.textContent ?? "";
    expect(text).toContain("opted out of management by PlatformModule dashboard outside this tool");
    expect(text).not.toContain("Platform management");
  });
  it("keeps the Platform wording on RHOAI 3.6", () => {
    render(<DashboardSessionAlert override={{ ...pmOverride, platformModule: undefined }}>The update ends that session first.</DashboardSessionAlert>);
    expect(document.body.textContent).toContain("returns the dashboard operator to the Platform");
  });
  it("the session panel's alerts name the PlatformModule", () => {
    const alerts = overrideAlerts({ ...pmOverride, sessionRecorded: false, sessionError: "bad annotation" });
    const bodies = alerts.map((a) => a.body).join(" ");
    expect(bodies).toContain("asks PlatformModule dashboard to reconcile once");
    expect(bodies).not.toContain("oc annotate");
    expect(bodies).not.toContain("to the Platform");
  });
});
