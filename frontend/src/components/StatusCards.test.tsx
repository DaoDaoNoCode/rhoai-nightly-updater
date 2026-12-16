import { describe, expect, it, vi } from "vitest";
import { fireEvent, screen, waitFor, within } from "@testing-library/react";
import { InstalledBuildCard } from "./StatusCards";
import { GlobalBanners } from "./GlobalBanners";
import type { LatestNightlyResponse, StatusResponse } from "../types";
import { nightlyStatus, renderWithApp, settleApps } from "../test/providers";

async function renderCard(status: StatusResponse, opts: { latest?: LatestNightlyResponse | null; blocker?: string | null; prerequisitesMet?: boolean } = {}) {
  const onUpdate = vi.fn();
  const { settled } = renderWithApp(
    <InstalledBuildCard
      status={status}
      latest={opts.latest ?? null}
      latestLoading={false}
      blocker={opts.blocker ?? null}
      prerequisitesMet={opts.prerequisitesMet ?? true}
      onUpdate={onUpdate}
      onChooseBuild={vi.fn()}
      onPreview={vi.fn()}
      onRedeploy={vi.fn()}
    />,
  );
  await settled();
  return { onUpdate };
}

const installedRow = () => screen.getByText("Installed").closest(".pf-v6-c-description-list__group") as HTMLElement;
const latestRow = () => screen.getByText(/^Latest/).closest(".pf-v6-c-description-list__group") as HTMLElement;

describe("InstalledBuildCard", () => {
  it("shows installed vs latest by tag, short digest, build date and dashboard commit, and offers Update", async () => {
    const { onUpdate } = await renderCard(nightlyStatus());
    expect(screen.getByText("Update available")).toBeInTheDocument();
    expect(within(installedRow()).getByText("rhoai-3.6")).toBeInTheDocument();
    expect(within(installedRow()).getByText("4eff06d60000")).toBeInTheDocument();
    expect(within(installedRow()).getByRole("link", { name: /dashboard commit 32a2131/ })).toHaveAttribute("href", "https://github.com/red-hat-data-services/odh-dashboard/commit/32a213123fbc434a602ba5b05e4a2022dd0d85d6");
    expect(within(latestRow()).getByText("0b3f9b4d1111")).toBeInTheDocument();
    expect(within(latestRow()).getByText(/built/)).toBeInTheDocument();
    // Wrap-safe build lines: items separated by space, never by a "·" that could start or end a line.
    expect(installedRow().textContent).not.toContain("·");
    expect(latestRow().textContent).not.toContain("·");
    fireEvent.click(screen.getByRole("button", { name: "Update to latest" }));
    expect(onUpdate).toHaveBeenCalledWith(expect.objectContaining({ digest: "sha256:" + "0b3f9b4d".padEnd(64, "1") }));
  });

  it("says Up to date and offers no primary Update when the digests match", async () => {
    const s = nightlyStatus();
    s.nightly = { ...s.nightly!, latest: s.nightly!.installed, updateAvailable: false };
    await renderCard(s);
    expect(screen.getByText("Up to date")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Update to latest/ })).not.toBeInTheDocument();
    expect(screen.getByText(/You have the newest rhoai-3.6 build/)).toBeInTheDocument();
  });

  it("explains a failed Quay check instead of guessing", async () => {
    const s = nightlyStatus();
    s.nightly = { installed: s.nightly!.installed, error: "Could not read the latest rhoai-3.6 build from Quay: timeout" };
    await renderCard(s);
    expect(screen.getByText("Not checked")).toBeInTheDocument();
    expect(screen.getByText(/Could not read the latest rhoai-3.6 build/)).toBeInTheDocument();
  });

  it("on a GA install offers to switch to the newest nightly", async () => {
    const s = nightlyStatus({
      subscription: { name: "rhods-operator", source: "redhat-operators", channel: "stable-3.x", state: "AtLatestKnown" },
      csv: { name: "rhods-operator.3.5.1", version: "3.5.1", phase: "Succeeded" },
      nightly: undefined,
    });
    await renderCard(s, { latest: { tag: "rhoai-3.6", image: "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6@sha256:" + "c".repeat(64) } });
    expect(screen.getByText("Stable release")).toBeInTheDocument();
    expect(screen.getByText("RHOAI 3.5.1")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Switch to latest nightly (rhoai-3.6)" })).toBeInTheDocument();
  });

  it("on a fresh cluster says nothing is installed and why Install is disabled", async () => {
    const s = nightlyStatus({
      subscription: { name: "", source: "", channel: "", state: "Not Installed" },
      csv: { name: "", version: "", phase: "Not Found" },
      catalogSource: { exists: false, name: "", image: "", state: "" },
      pullSecret: { exists: false, valid: false },
      nightly: undefined,
    });
    await renderCard(s, { prerequisitesMet: false });
    // One "Not installed" label (the verdict); the operator row says it in words (UX-Status-4).
    expect(screen.getAllByText("Not installed", { selector: ".pf-v6-c-label__text" }).length).toBe(1);
    expect(screen.getByText("rhods-operator: not installed")).toBeInTheDocument();
    expect(screen.getByText(/the RHOAI operator is not installed/)).toBeInTheDocument();
    const install = screen.getByRole("button", { name: /Install latest nightly/ });
    expect(install).toHaveAttribute("aria-disabled", "true");
    expect(screen.getByText("Finish the cluster setup above first.")).toBeInTheDocument();
  });

  it("keeps Update available from a Failed CSV and recommends it", async () => {
    await renderCard(nightlyStatus({ csv: { name: "rhods-operator.3.6.0", version: "3.6.0", phase: "Failed" } }));
    expect(screen.getByText("The operator is Failed")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Update to latest" })).not.toHaveAttribute("aria-disabled", "true");
  });

  it("names two Subscriptions of the package and disables Update", async () => {
    const s = nightlyStatus({
      subscription: { name: "", namespace: "redhat-ods-operator", source: "", channel: "", state: "Unknown", conflicting: ["rhoai-operator-dev", "rhods-operator"] },
      csv: { name: "rhods-operator.3.6.0", version: "3.6.0", phase: "Succeeded" },
    });
    await renderCard(s);
    expect(screen.getByText("Several Subscriptions")).toBeInTheDocument();
    expect(screen.queryByText("No Subscription")).not.toBeInTheDocument();
    expect(screen.getByText("Several Subscriptions have RHOAI's package")).toBeInTheDocument();
    expect(screen.getByText(/Subscriptions rhoai-operator-dev and rhods-operator both have RHOAI's package/)).toBeInTheDocument();
    expect(screen.getByText(/Update, Install a different build and Re-deploy delete and recreate that Subscription/)).toBeInTheDocument();
    // Neither Subscription's source counts, so the card offers the newest nightly, disabled.
    expect(screen.getByRole("button", { name: /^Switch to latest nightly/ })).toHaveAttribute("aria-disabled", "true");
  });

  it("in the gitops profile names a Subscription of another name and turns Update off", async () => {
    const s = nightlyStatus({
      subscription: { name: "", namespace: "redhat-ods-operator", source: "", channel: "", state: "Not Installed", outsideProfile: ["rhoai-operator-dev"] },
      csv: { name: "rhods-operator.3.6.0", version: "3.6.0", phase: "Succeeded" },
      nightly: undefined,
    });
    await renderCard(s, { latest: { tag: "rhoai-3.6", image: "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6@sha256:" + "c".repeat(64) } });
    expect(screen.getByText("Subscription not managed here")).toBeInTheDocument();
    expect(screen.queryByText("No Subscription")).not.toBeInTheDocument();
    expect(screen.getByText(/Subscription rhoai-operator-dev installs RHOAI; the gitops profile manages only rhods-operator/)).toBeInTheDocument();
    expect(screen.queryByText(/Update or Reinstall recreates the Subscription/)).not.toBeInTheDocument();
  });

  it("says the Subscription is missing instead of calling it a stable release", async () => {
    const s = nightlyStatus({
      subscription: { name: "", source: "", channel: "", state: "Not Installed" },
      csv: { name: "rhods-operator.3.6.0", version: "3.6.0", phase: "Succeeded" },
      nightly: undefined,
    });
    await renderCard(s, { latest: { tag: "rhoai-3.6", image: "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6@sha256:" + "c".repeat(64) } });
    expect(screen.getByText("No Subscription")).toBeInTheDocument();
    expect(screen.queryByText("Stable release")).not.toBeInTheDocument();
    expect(installedRow().textContent).toContain("RHOAI 3.6.0");
    expect(installedRow().textContent).toContain("its Subscription is missing");
    expect(installedRow().textContent).not.toMatch(/from\s*\//);
    // The real nightly CatalogSource, not "none / no channel".
    const catalogRow = screen.getByText("Catalog").closest(".pf-v6-c-description-list__group") as HTMLElement;
    expect(catalogRow.textContent).toContain("rhoai-catalog-dev");
    expect(catalogRow.textContent).not.toContain("no channel");
    expect(within(catalogRow).getByText("Catalog ready")).toBeInTheDocument();
    expect(screen.getByText("The operator has no Subscription")).toBeInTheDocument();
    expect(screen.getByText(/Update or Reinstall recreates the Subscription/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Update to latest nightly (rhoai-3.6)" })).toBeInTheDocument();
  });

  it("without a Subscription or a nightly catalog, says so", async () => {
    await renderCard(nightlyStatus({
      subscription: { name: "", source: "", channel: "", state: "Not Installed" },
      catalogSource: { exists: false, name: "", image: "", state: "" },
      nightly: undefined,
    }));
    const catalogRow = screen.getByText("Catalog").closest(".pf-v6-c-description-list__group") as HTMLElement;
    expect(catalogRow.textContent).toContain("No Subscription and no nightly catalog");
  });

  it("never says Up to date next to a Failed or installing operator", async () => {
    const failed = nightlyStatus({ csv: { name: "rhods-operator.3.6.0", version: "3.6.0", phase: "Failed" } });
    failed.nightly = { ...failed.nightly!, latest: failed.nightly!.installed, updateAvailable: false };
    await renderCard(failed);
    expect(screen.queryByText("Up to date")).not.toBeInTheDocument();
    expect(screen.getByText("Operator failed")).toBeInTheDocument();
  });

  it("shows an installing operator as installing, not Up to date", async () => {
    const s = nightlyStatus({ csv: { name: "rhods-operator.3.6.0", version: "3.6.0", phase: "Installing" } });
    s.nightly = { ...s.nightly!, latest: s.nightly!.installed, updateAvailable: false };
    await renderCard(s);
    expect(screen.queryByText("Up to date")).not.toBeInTheDocument();
    expect(screen.getAllByText("Installing").length).toBe(2); // the verdict and the operator row
  });

  it("disables Update with the reason while another operation runs", async () => {
    await renderCard(nightlyStatus(), { blocker: 'alice is running "Update to nightly". Wait for it to finish.' });
    expect(screen.getByRole("button", { name: "Update to latest" })).toHaveAttribute("aria-disabled", "true");
  });
});

describe("GlobalBanners", () => {
  it("shows who is running what, and the step, on every page", async () => {
    renderWithApp(<GlobalBanners />, {
      operation: async () => ({ inProgress: true, operation: { id: "1", type: "update", label: "Update to nightly", user: "alice", startedAt: new Date().toISOString(), step: "detect_channel", target: "quay.io/rhoai/rhoai-fbc-fragment:rhoai-3.6@sha256:" + "a".repeat(64) } }),
    }, "/components");
    await settleApps();
    expect(await screen.findByText(/alice is running "Update to nightly": step 5 of 8: Detect the channel/)).toBeInTheDocument();
    expect(screen.getByText("rhoai-3.6 · aaaaaaaaaaaa")).toBeInTheDocument();
    await settleApps();
  });

  it("names the other updater pod and the latest progress of a remote operation", async () => {
    renderWithApp(<GlobalBanners />, {
      operation: async () => ({
        inProgress: true,
        operation: { id: "1", type: "setup-s3", label: "Set up S3 storage", user: "alice", startedAt: new Date().toISOString(), remote: true, pod: "updater-7d9f-abcde", message: "Waiting for the SeaweedFS pod" },
      }),
    }, "/components");
    await settleApps();
    expect(await screen.findByText(/alice is running "Set up S3 storage" on updater pod updater-7d9f-abcde/)).toBeInTheDocument();
    expect(screen.getByText(/Latest progress: Waiting for the SeaweedFS pod\./)).toBeInTheDocument();
    expect(screen.getByText(/Another updater pod runs it/)).toBeInTheDocument();
    await settleApps();
  });

  it("explains an interrupted operation and lets the user dismiss it", async () => {
    renderWithApp(<GlobalBanners />, {
      operation: async () => ({ inProgress: false, operation: null, interrupted: { type: "update", label: "Update to nightly", user: "alice", startedAt: "2026-10-05T09:00:00Z", pod: "old-pod" } }),
    });
    await settleApps();
    expect(await screen.findByText('"Update to nightly" was interrupted')).toBeInTheDocument();
    // The explanation is one click away, so the title stays one line.
    expect(screen.queryByText(/run the same operation again/)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Warning alert details/ }));
    expect(screen.getByText(/run the same operation again/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Close/ }));
    await waitFor(() => expect(screen.queryByText('"Update to nightly" was interrupted')).not.toBeInTheDocument());
    await settleApps();
  });

  it("shows an overridden dashboard-operator with who, what and the RHOAI update warning", async () => {
    renderWithApp(<GlobalBanners />, {
      dashboard: async () => ({
        override: {
          active: true, operatorPaused: false, optedOut: true, sessionRecorded: true, mode: "pr", prNumber: 222, flavor: "rhoai", startedBy: "bob",
          startedAt: "2026-10-04T10:00:00Z", stale: true, staleReasons: ["RHOAI version changed from 3.6.0 to 3.6.1"],
        },
      }) as never,
    });
    await settleApps();
    expect(await screen.findByText("RHOAI was updated during the Dashboard Dev session")).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Warning alert details/ }));
    expect(screen.getByText(/bob deployed PR #222 \(RHOAI build\)/)).toBeInTheDocument();
    expect(screen.getByText(/RHOAI version changed from 3.6.0 to 3.6.1\./)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Open Dashboard Dev" })).toBeInTheDocument();
    await settleApps();
  });

  it("tells admins to run make upgrade when the template is outdated", async () => {
    renderWithApp(<GlobalBanners />, { version: async () => ({ version: "4503bb7d", commit: "x", buildDate: "d", templateRevision: "1", expectedTemplateRevision: "2", templateOutdated: true }) });
    await settleApps();
    expect(await screen.findByText(/this updater's deployment is out of date/)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /Info alert details/ }));
    expect(screen.getByText("make upgrade")).toBeInTheDocument();
    await settleApps();
  });

  it("explains unknown permissions with a Retry (503 is read-only)", async () => {
    renderWithApp(<GlobalBanners />, { permissions: async () => { throw Object.assign(new Error("x"), { name: "ApiError", status: 503, errorCode: "authorization_unavailable", message: "Cannot verify mutation permissions" }); } });
    await settleApps();
    expect(await screen.findByText("Your permissions could not be checked; changes are disabled")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Retry" })).toBeInTheDocument();
    await settleApps();
  });

  it("shows at most two notices and keeps the rest one click away", async () => {
    renderWithApp(<GlobalBanners />, {
      operation: async () => ({ inProgress: true, operation: { id: "1", type: "update", label: "Update to nightly", user: "alice", startedAt: new Date().toISOString() } }),
      // A cluster-admin (the deployment notice is theirs) whose sign-in cannot carry a change.
      permissions: async () => ({ canMutate: false, user: "me", role: "admin", reason: "Your sign-in expires in 3 minutes. Log out and log in again.", reasonCode: "sign_in_again" }),
      version: async () => ({ version: "4503bb7d", commit: "x", buildDate: "d", templateRevision: "1", expectedTemplateRevision: "2", templateOutdated: true }),
    }, "/components");
    await settleApps();
    expect(await screen.findByText(/alice is running "Update to nightly"/)).toBeInTheDocument();
    expect(await screen.findByText("Sign in again to make changes")).toBeInTheDocument();
    expect(screen.queryByText(/this updater's deployment is out of date/)).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "View 1 more notice" }));
    expect(screen.getByText(/this updater's deployment is out of date/)).toBeInTheDocument();
    await settleApps();
  });
});
