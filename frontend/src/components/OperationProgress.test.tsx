import React from "react";
import { describe, expect, it, vi } from "vitest";
import { fireEvent, screen, within } from "@testing-library/react";
import { OperationProgress } from "./OperationProgress";
import { useOperatorActions } from "./OperatorActions";
import { useOperation } from "../state/AppState";
import { renderWithApp, settleApps } from "../test/providers";
import { jsonResponse, sseEvent } from "../test/utils";
import type { CompletedOperation, OperationStatusResponse, ServerOperation } from "../types";

const bobUpdate: ServerOperation = {
  id: "op-bob", type: "update", label: "Update to nightly", user: "bob",
  target: "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6@sha256:" + "b".repeat(64),
  startedAt: "2026-10-05T10:00:00Z", step: "verify_installplan", stepStatus: "running", message: "Waiting for the CSV",
};

const Poll: React.FC = () => {
  const op = useOperation();
  return <button onClick={op.refreshServerOperation}>poll</button>;
};

/** A teammate's update is followed from the server, then the server reports it gone. */
async function watchBobFinish(lastCompleted?: CompletedOperation) {
  let answer: OperationStatusResponse = { inProgress: true, operation: bobUpdate };
  const { settled } = renderWithApp(<><OperationProgress /><Poll /></>, { operation: async () => answer });
  await settled();
  expect(screen.getByText(/Started by bob/)).toBeInTheDocument();
  answer = { inProgress: false, operation: null, lastCompleted };
  fireEvent.click(screen.getByText("poll"));
  // The poll's answer, and the status read the ended run starts (AppState's run effect).
  await settled();
}

describe("OperationProgress for an operation another user ran", () => {
  it("does not claim success when the server sends no result (older backend)", async () => {
    await watchBobFinish(undefined);
    expect(screen.getByText("Update finished (outcome unknown, see the activity log)")).toBeInTheDocument();
    expect(screen.queryByText("Update complete")).not.toBeInTheDocument();
  });

  it("shows the failure and the server's message", async () => {
    await watchBobFinish({ id: "op-bob", type: "update", label: "Update to nightly", user: "bob", startedAt: bobUpdate.startedAt, success: false, message: "The new CSV failed; the previous operator was restored." });
    expect(screen.getByText("The new CSV failed; the previous operator was restored.")).toBeInTheDocument();
    expect(screen.getByText("Update failed")).toBeInTheDocument();
    expect(screen.queryByText("Update complete")).not.toBeInTheDocument();
  });

  it("shows success when the server reports it", async () => {
    await watchBobFinish({ id: "op-bob", type: "update", label: "Update to nightly", user: "bob", startedAt: bobUpdate.startedAt, success: true, message: "Updated" });
    expect(screen.getByText("Update complete")).toBeInTheDocument();
  });
});

/** Starts an Update from this tab (its run, so OperationProgress shows its outcome). */
const RunUpdate: React.FC = () => {
  const { runOperator, followUps } = useOperatorActions();
  return (
    <>
      <button onClick={() => runOperator({ kind: "update", image: "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.4@sha256:" + "a".repeat(64) })}>go</button>
      {followUps}
    </>
  );
};

describe("OperationProgress for an Update that did not start", () => {
  // The Update on the ROSA Classic cluster of 2026-11-27 (kubelet message shortened).
  const lead = "The cluster's nodes could not log in to quay.io/rhoai: Quay rejected the login of robot rhoai+testops_rhoai_readonly_bot in the nodes' pull secret (openshift-config/pull-secret).";
  const rest = "The updater's own saved token works, so the nodes' copy is out of date or wrong: update the quay.io/rhoai entry with the command under Pull secret in the cluster setup (Status page), then click Check that the nodes can pull. " +
    "Replacement catalog validation failed: the catalog image quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.4@sha256:abc cannot be pulled (ErrImagePull: [pull image err: unable to retrieve auth token: invalid username/password: unauthorized: Could not find robot with username: rhoai+testops_rhoai_readonly_bot and supplied password.]). " +
    "This cluster is run by Red Hat (ROSA Classic or OpenShift Dedicated): its nodes pull with the cluster pull secret, openshift-config/pull-secret, not with additional-pull-secret. Nothing was changed.";

  it("shows the first sentence of a catalog pull failure and the rest under Show more", async () => {
    const message = `${lead} ${rest}`;
    const events = [sseEvent("validate_prerequisites", "failed", message, { errorCode: "catalog_image_pull" }), sseEvent("operation_complete", "failed", message, { errorCode: "catalog_image_pull" })];
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (url === "/api/pageview") return jsonResponse({});
      return new Response(events.join(""), { status: 200, headers: { "Content-Type": "text/event-stream" } });
    }));
    renderWithApp(<><RunUpdate /><OperationProgress /></>);
    fireEvent.click(screen.getByText("go"));
    await settleApps();

    const title = await screen.findByText("Update did not start; nothing was changed");
    const alert = within(title.closest(".pf-v6-c-alert") as HTMLElement);
    expect(alert.getByText(lead, { exact: false })).toBeVisible();
    expect(alert.getByText(/check the pull secret under Cluster setup/)).toBeVisible();
    expect(alert.getByText(rest)).not.toBeVisible();
    fireEvent.click(alert.getByRole("button", { name: "Show more" }));
    expect(alert.getByText(rest)).toBeVisible();
  });
});

describe("OperationProgress for an Update whose catalog pull fails after the prerequisites", () => {
  const lead = "The cluster's nodes could not log in to quay.io/rhoai: Quay rejected robot rhoai+testops_rhoai_readonly_bot for the nodes' pull.";
  const rest = "Check the quay.io/rhoai entry in the nodes' pull secret, openshift-config/pull-secret: click Check that the nodes can pull, and if it fails, update the entry with the command under Pull secret in the cluster setup (Status page). " +
    "The catalog image quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.4@sha256:abc cannot be pulled (ErrImagePull: unauthorized). Nothing was changed.";

  it("the failed step's line shows the first sentence; its alert has the rest under Show more", async () => {
    const message = `${lead} ${rest}`;
    const events = [
      sseEvent("validate_prerequisites", "success", "Prerequisites validated"),
      sseEvent("save_snapshot", "success", "Snapshot saved"),
      sseEvent("apply_catalog_source", "success", "CatalogSource applied"),
      sseEvent("wait_catalog_ready", "failed", message, { errorCode: "catalog_image_pull" }),
      sseEvent("operation_complete", "failed", message, { errorCode: "catalog_image_pull" }),
    ];
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (url === "/api/pageview") return jsonResponse({});
      return new Response(events.join(""), { status: 200, headers: { "Content-Type": "text/event-stream" } });
    }));
    renderWithApp(<><RunUpdate /><OperationProgress /></>);
    fireEvent.click(screen.getByText("go"));
    await settleApps();

    const title = await screen.findByText("Wait for the catalog failed");
    const alert = within(title.closest(".pf-v6-c-alert") as HTMLElement);
    expect(alert.getByText(lead, { exact: false })).toBeVisible();
    expect(alert.getByText(rest)).not.toBeVisible();
    fireEvent.click(alert.getByRole("button", { name: "Show more" }));
    expect(alert.getByText(rest)).toBeVisible();
    // One alert for the failure: the stream's failed operation_complete repeats it.
    expect(screen.queryByText("operation_complete failed")).not.toBeInTheDocument();
    expect(screen.getAllByText(/failed$/).filter((el) => el.closest(".pf-v6-c-alert"))).toHaveLength(1);
    // The step's own line: the summary only, never the whole message.
    const step = document.getElementById("wait_catalog_ready") as HTMLElement;
    expect(step).toHaveTextContent(lead);
    expect(step).not.toHaveTextContent("cannot be pulled");
  });
});

