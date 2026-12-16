import { describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { UpdateConfirmModal, UpdatePanel } from "./components/UpdatePanel";
import { InstalledBuildCard } from "./components/StatusCards";
import { pipelineStepsFor } from "./components/UpdatePipeline";
import { ReinstallPanel } from "./components/ReinstallPanel";
import { STEP_SETS, withSubscriptionName } from "./operationSteps";
import { StatusPage } from "./pages/StatusPage";
import { UserStatusPage } from "./pages/UserStatusPage";
import { USER_PERMISSIONS, nightlyStatus, renderPage, renderWithApp, settleApps } from "./test/providers";
import { stubApi } from "./test/apiStub";
import { stubUserApi, summary } from "./test/userFixtures";

// Two or more Subscriptions of RHOAI's package (subscription.conflicting):
// every operation that deletes and recreates RHOAI's Subscription is off.
const conflicting = nightlyStatus({
  subscription: { name: "", namespace: "redhat-ods-operator", source: "", channel: "", state: "Unknown", conflicting: ["rhoai-operator-dev", "rhods-operator"] },
  csv: { name: "rhods-operator.3.6.0", version: "3.6.0", phase: "Succeeded" },
});

describe("Several Subscriptions of RHOAI's package", () => {
  it("turns off Re-deploy and Install a different build on the Status page", async () => {
    stubApi({ "/api/latest-nightly": { latest: conflicting.nightly?.latest }, "/api/nightly-tags": { tags: [] } });
    renderPage(<StatusPage />, "/", { status: async () => conflicting });
    await settleApps();
    const recovery = await screen.findByRole("list", { name: "Recovery actions" });
    await waitFor(() => expect(within(recovery).getByRole("button", { name: "Re-deploy operator" })).toHaveAttribute("aria-disabled", "true"));
    expect(within(recovery).getByRole("button", { name: "Choose a build" })).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByText("Several Subscriptions")).toBeInTheDocument();
    await settleApps();
  });

  it("says so on a user's Status page instead of Not installed", async () => {
    stubUserApi({ "/api/summary": summary({
      rhoai: { installed: true, version: "", channel: "", phase: "", severalSubscriptions: true },
      nightly: { installedBuild: null, latestBuild: null, newerAvailable: false, problem: "subscription_unknown" },
    }) });
    renderPage(<UserStatusPage />, "/", { permissions: async () => USER_PERMISSIONS });
    await settleApps();
    expect(await screen.findByText("Several Subscriptions")).toBeInTheDocument();
    expect(screen.queryByText("Not installed")).not.toBeInTheDocument();
    expect(screen.getByText("Several Subscriptions have RHOAI's package, so which build is installed is not known.")).toBeInTheDocument();
    expect(screen.queryByText("RHOAI on this cluster was not installed from a nightly build.")).not.toBeInTheDocument();
    await settleApps();
  });

  it("turns off Update to a specific build and its dry run", async () => {
    // An image is entered, so only the conflict keeps the buttons off.
    await renderWithApp(<UpdatePanel status={conflicting} latest={null} onRequestUpdate={vi.fn()} />).settled();
    fireEvent.change(screen.getByRole("textbox", { name: /image/i }), { target: { value: "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6" } });
    expect(screen.getByRole("button", { name: /^(Update|Install) (to )?this build$/ })).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByRole("button", { name: "Dry run" })).toHaveAttribute("aria-disabled", "true");
  });

  it("turns off Install in an open Install a different build panel", async () => {
    await renderWithApp(<ReinstallPanel status={conflicting} nightlyTags={[]} tagsLoading={false} prerequisitesMet runOperator={vi.fn(() => true)} />).settled();
    fireEvent.click(screen.getAllByRole("radio")[0]);
    expect(screen.getByRole("button", { name: /^Install$/ })).toHaveAttribute("aria-disabled", "true");
  });

  it("turns them off in the gitops profile for a Subscription of another name", async () => {
    const outside = nightlyStatus({
      subscription: { name: "", namespace: "redhat-ods-operator", source: "", channel: "", state: "Not Installed", outsideProfile: ["rhoai-operator-dev"] },
      csv: { name: "rhods-operator.3.6.0", version: "3.6.0", phase: "Succeeded" },
    });
    await renderWithApp(<UpdatePanel status={outside} latest={null} onRequestUpdate={vi.fn()} />).settled();
    fireEvent.change(screen.getByRole("textbox", { name: /image/i }), { target: { value: "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6" } });
    expect(screen.getByRole("button", { name: "Dry run" })).toHaveAttribute("aria-disabled", "true");
  });
});

describe("The confirmation steps name RHOAI's Subscription", () => {
  it("uses the name the status found", () => {
    const labels = withSubscriptionName(STEP_SETS.refresh, "rhoai-operator-dev").map((s) => s.label);
    expect(labels).toContain("Remove Subscription rhoai-operator-dev");
    expect(labels).toContain("Recreate Subscription rhoai-operator-dev");
    expect(withSubscriptionName(STEP_SETS.update, "rhoai-operator-dev").map((s) => s.label)).toContain("Create Subscription rhoai-operator-dev");
    expect(withSubscriptionName(STEP_SETS.refresh, "")).toBe(STEP_SETS.refresh);
  });
});

describe("Dialogs and links opened before a conflict", () => {
  it("turns off the Update confirmation's primary button", async () => {
    renderWithApp(<UpdateConfirmModal target={{ image: "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6" }} status={conflicting} onConfirm={vi.fn()} onClose={vi.fn()} />);
    await settleApps();
    const dialog = await screen.findByRole("dialog");
    const primary = within(dialog).getAllByRole("button").filter((b) => b.className.includes("pf-m-primary"));
    expect(primary).toHaveLength(1);
    expect(primary[0]).toHaveAttribute("aria-disabled", "true");
    await settleApps();
  });

  it("offers no Re-deploy link in the Failed alert", async () => {
    const failed = nightlyStatus({ ...conflicting, csv: { name: "rhods-operator.3.6.0", version: "3.6.0", phase: "Failed" } });
    await renderWithApp(<InstalledBuildCard status={failed} latest={null} latestLoading={false} prerequisitesMet onUpdate={vi.fn()} onChooseBuild={vi.fn()} onPreview={vi.fn()} onRedeploy={vi.fn()} blocker={null} />).settled();
    expect(screen.getByText("The operator is Failed")).toBeInTheDocument();
    expect(screen.queryByText("Re-deploy the same version")).not.toBeInTheDocument();
  });

  it("names the Subscription in the progress view's steps", () => {
    expect(pipelineStepsFor("refresh", [], false, "rhoai-operator-dev").map((s) => s.label)).toContain("Remove Subscription rhoai-operator-dev");
  });
});
