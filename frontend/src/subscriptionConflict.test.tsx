import { describe, expect, it } from "vitest";
import { screen, waitFor, within } from "@testing-library/react";
import { StatusPage } from "./pages/StatusPage";
import { UserStatusPage } from "./pages/UserStatusPage";
import { USER_PERMISSIONS, nightlyStatus, renderPage, settleApps } from "./test/providers";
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
    stubUserApi({ "/api/summary": summary({ rhoai: { installed: true, version: "", channel: "", phase: "", severalSubscriptions: true } }) });
    renderPage(<UserStatusPage />, "/", { permissions: async () => USER_PERMISSIONS });
    await settleApps();
    expect(await screen.findByText("Several Subscriptions")).toBeInTheDocument();
    expect(screen.queryByText("Not installed")).not.toBeInTheDocument();
    await settleApps();
  });
});
