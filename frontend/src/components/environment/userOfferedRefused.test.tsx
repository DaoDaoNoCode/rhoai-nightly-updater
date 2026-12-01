import { describe, expect, it } from "vitest";
import { fireEvent, render, screen, waitFor, within } from "@testing-library/react";

import { UserProjectView } from "./UserProjectView";
import { stubUserApi } from "../../test/userFixtures";
import { jsonResponse } from "../../test/apiStub";
import { contract } from "../../test/contract";
import type { WorkbenchState, WorkbenchStatus } from "../../types";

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
